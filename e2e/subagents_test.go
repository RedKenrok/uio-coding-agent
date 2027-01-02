package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// delegationRecorder is a fake provider server for delegation tests. Its root conversation asks for a command (normally a nested uio call that starts a child), children get their own scripted behavior, and every request body is recorded.
type delegationRecorder struct {
	server       *httptest.Server
	mutex        sync.Mutex
	requests     [][]byte
	command      string
	childCommand string
	// childText replaces a child's final answer, "child done", when set.
	childText string
	// childDelay holds back each child answer, so a child can outlast a short command timeout.
	childDelay   time.Duration
	block        atomic.Bool
	childStarted chan struct{}
	once         sync.Once
}

// delegateRecorder starts a delegationRecorder whose root conversation runs the given shell command, usually a nested uio invocation that starts a child. The server stops when the test ends.
func delegateRecorder(t *testing.T, command string) *delegationRecorder {
	fakeProvider := &delegationRecorder{command: command, childStarted: make(chan struct{})}
	fakeProvider.server = httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		content, err := io.ReadAll(request.Body)
		if err != nil {
			return
		}
		var payload struct {
			Model string            `json:"model"`
			Input []json.RawMessage `json:"input"`
		}
		if err = json.Unmarshal(content, &payload); err != nil {
			t.Error(err)
			return
		}
		fakeProvider.mutex.Lock()
		fakeProvider.requests = append(fakeProvider.requests, append([]byte(nil), content...))
		parentCommand, childCommand, childText, childDelay := fakeProvider.command, fakeProvider.childCommand, fakeProvider.childText, fakeProvider.childDelay
		fakeProvider.mutex.Unlock()
		child := strings.HasPrefix(payload.Model, "child")
		var last struct {
			Type string `json:"type"`
		}
		if len(payload.Input) > 0 {
			if err := json.Unmarshal(payload.Input[len(payload.Input)-1], &last); err != nil {
				t.Fatal(err)
			}
		}
		first := last.Type != "function_call_output"
		if child {
			fakeProvider.once.Do(func() { close(fakeProvider.childStarted) })
		}
		if child && childDelay > 0 {
			time.Sleep(childDelay)
		}
		if child && fakeProvider.block.Load() {
			<-request.Context().Done()
			return
		}
		command := parentCommand
		text := "parent done"
		if child {
			command = childCommand
			text = "child done"
			if childText != "" {
				text = childText
			}
		}
		items := []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": text}}}}
		if first && command != "" {
			arguments, _ := textutil.EncodeJSON(map[string]any{"commands": []string{command}, "timeout_seconds": nil})
			items = []any{map[string]any{"type": "function_call", "call_id": "delegate", "name": "bash", "arguments": string(arguments)}}
		}
		event, _ := textutil.EncodeJSON(map[string]any{"type": "response.completed", "response": map[string]any{"id": "fixture", "status": "completed", "output": items, "usage": map[string]any{"input_tokens": 100, "output_tokens": 10, "input_tokens_details": map[string]int{"cached_tokens": 60}}}})
		if _, err := responseWriter.Write(append(append([]byte("data: "), event...), []byte("\n\n")...)); err != nil {
			t.Fatal(err)
		}
	}))
	t.Cleanup(fakeProvider.server.Close)
	return fakeProvider
}

// configure writes settings that point the fixture at this server, with a parent and child model and the extra settings text.
func (delegationRecorder *delegationRecorder) configure(fixture *testFixture, extra string) {
	directory := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio")
	if err := os.MkdirAll(directory, 0700); err != nil {
		fixture.t.Fatal(err)
	}
	content := fmt.Sprintf("model = \"recorder/parent\"\neffort = \"low\"\n[subagents]\nmodel = \"recorder/child\"\neffort = \"high\"\n[providers.recorder]\nprotocol = \"openai-responses\"\nbase_url = %q\napi_key_env = \"UIO_RECORDER_KEY\"\n[models.\"recorder/parent\"]\ncontext_window = 1000000\nmax_output_tokens = 1000\ntokenizer = \"o200k\"\nefforts = [\"low\",\"high\"]\n[models.\"recorder/child\"]\ncontext_window = 1000000\nmax_output_tokens = 1000\ntokenizer = \"o200k\"\nefforts = [\"low\",\"high\"]\n%s", delegationRecorder.server.URL, extra)
	if err := os.WriteFile(filepath.Join(directory, "config.toml"), []byte(content), 0600); err != nil {
		fixture.t.Fatal(err)
	}
}

// toolOutput returns the output of the first stored tool result, which is where a command run by the model wrote its text.
func toolOutput(fixture *testFixture) string {
	fixture.t.Helper()
	rows, err := fixture.database().Query(`SELECT payload_json FROM events WHERE kind='tool_result' ORDER BY id`)
	if err != nil {
		fixture.t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = rows.Close() }()
	var result strings.Builder
	for rows.Next() {
		var path string
		if err = rows.Scan(&path); err != nil {
			fixture.t.Fatal(err)
		}
		result.WriteString(path)
	}
	return result.String()
}

// assertTreeFinished fails the test if any lease remains, any run is unfinished, any tool process is still active or the database has foreign-key damage, so a test proves that a conversation tree shut down cleanly.
func assertTreeFinished(fixture *testFixture) {
	fixture.t.Helper()
	database := fixture.database()
	for _, query := range []string{`SELECT count(*) FROM leases`, `SELECT count(*) FROM runs WHERE finished_at_ms IS NULL`, `SELECT count(*) FROM tool_processes WHERE state IN ('authorized','unverifiable')`} {
		var count int
		if err := database.QueryRow(query).Scan(&count); err != nil || count != 0 {
			fixture.t.Fatal(query, count, err)
		}
	}
	rows, err := database.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		fixture.t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		fixture.t.Fatal("foreign-key damage")
	}
}

// TestSubagentsParallelFollowupsScopedNamesAndOutput protects delegation. Children run in parallel and do not inherit the parent's private context, a follow-up reaches the named child, names are scoped to their parent, and a fork is not shown as a child tree.
func TestSubagentsParallelFollowupsScopedNamesAndOutput(t *testing.T) {
	fixture := setup(t)
	command := fmt.Sprintf("%q --name lexer 'investigate lexer' & a=$!; %q --name parser 'investigate parser' & b=$!; wait $a; wait $b; %q --name lexer 'follow up'; %q list; %q history", binary, binary, binary, binary, binary)
	fakeProvider := delegateRecorder(t, command)
	fakeProvider.configure(fixture, "")
	output, _ := fixture.runReal(0, "--trust", "private primary context")
	if output != "parent done\n" {
		t.Fatal(output)
	}
	parent := fixture.status().ID
	database := fixture.database()
	var attachments, children, runs, settled int
	if err := database.QueryRow(`SELECT count(*) FROM shell_attachments`).Scan(&attachments); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRow(`SELECT count(*) FROM conversations WHERE origin='subagent' AND parent_id=?`, parent).Scan(&children); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRow(`SELECT count(*) FROM runs WHERE role='subagent'`).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRow(`SELECT count(*) FROM (SELECT sum(a.input_tokens) AS input,sum(a.output_tokens) AS output,sum(a.cache_read_tokens) AS cached FROM runs r JOIN provider_requests p ON p.run_id=r.id JOIN provider_attempts a ON a.request_id=p.id WHERE r.role='subagent' AND r.finished_at_ms IS NOT NULL GROUP BY r.id) WHERE input=100 AND output=10 AND cached=60`).Scan(&settled); err != nil {
		t.Fatal(err)
	}
	if attachments != 1 || children != 2 || runs != 3 || settled != 3 {
		t.Fatal(attachments, children, runs, settled, toolOutput(fixture))
	}
	if !strings.Contains(toolOutput(fixture), "child done") || !strings.Contains(toolOutput(fixture), "subagent ") {
		t.Fatal(toolOutput(fixture))
	}
	rows, err := database.Query(`SELECT provider||'/'||model,effort FROM runs WHERE role='subagent'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var model, effort string
		if err := rows.Scan(&model, &effort); err != nil {
			t.Fatal(err)
		}
		if model != "recorder/child" || effort != "high" {
			t.Fatal(model, effort)
		}
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	_ = rows.Close()
	fakeProvider.mutex.Lock()
	var lexerRequests [][]byte
	for _, content := range fakeProvider.requests {
		if bytes.Contains(content, []byte(`"model":"child"`)) && (bytes.Contains(content, []byte("private primary context")) || bytes.Contains(content, []byte("You may delegate"))) {
			t.Fatal("child inherited parent context", string(content))
		}
		if bytes.Contains(content, []byte(`"model":"child"`)) && bytes.Contains(content, []byte("investigate lexer")) {
			lexerRequests = append(lexerRequests, content)
		}
	}
	fakeProvider.mutex.Unlock()
	if len(lexerRequests) != 2 {
		t.Fatal("missing child follow-up", len(lexerRequests))
	}
	assertPrefix(t, lexerRequests[0], lexerRequests[1])
	assertTreeFinished(fixture)
	fixture.runReal(0, "--new", "second root")
	if err := database.QueryRow(`SELECT count(*) FROM conversations WHERE origin='subagent' AND name='lexer'`).Scan(&children); err != nil {
		t.Fatal(err)
	}
	if children != 2 {
		t.Fatal("names not scoped to parent", children)
	}
	assertTreeFinished(fixture)
	fixture.run(0, "fork", "forked")
	history, _ := fixture.run(0, "history")
	if strings.Contains(history, "subagent ") {
		t.Fatal("fork ancestry was labeled as a child tree", history)
	}
}

// subagentOutput returns the output of the only stored tool result of a subagent run.
func subagentOutput(fixture *testFixture) string {
	fixture.t.Helper()
	var output string
	if err := fixture.database().QueryRow(`SELECT json_extract(e.payload_json,'$.result.model_output') FROM events e JOIN runs r ON r.id=e.run_id WHERE e.kind='tool_result' AND r.role='subagent'`).Scan(&output); err != nil {
		fixture.t.Fatal(err)
	}
	return output
}

// TestSubagentInspectsOnlyItself protects what a subagent may run. It reads its own conversation and limits, and every other command is refused. Verified ancestry decides, so removing the routing hints does not help; only help, which acts on nothing, then shows the human overview without opening storage.
func TestSubagentInspectsOnlyItself(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --name child 'child task'", binary))
	var script strings.Builder
	script.WriteString(`printf 'role=%s\n' "${UIO_ROLE-unset}"; `)
	allowed := []string{"help", "help status", "status --json", "status --files --json", "status --requests --json", "history --json", "history --events --json", "history --runs --json", "search child --json", "search uio --commands --json", "agent usage", "agent usage --json"}
	refused := []string{"last", "help json", "help diff", "status --refresh", "agent checks --dry-run", "agent diff", "clear", "settings set effort low", "settings --json", "'grandchild'", "--name sibling 'task'", "list", "list --active", "usage", "models", "doctor", "--version", "diff", "undo --dry-run", "redo --dry-run"}
	run := func(label string, commands []string) {
		for index, arguments := range commands {
			fmt.Fprintf(&script, "%q %s; printf '%s-normal%d=%%s\n' $?; ", binary, arguments, label, index)
			if !strings.Contains(arguments, "help") && arguments != "--version" {
				fmt.Fprintf(&script, "env -u UIO_PARENT -u UIO_TOOLS %q %s; printf '%s-stripped%d=%%s\n' $?; ", binary, arguments, label, index)
			}
		}
	}
	run("allowed", allowed)
	run("refused", refused)
	// The parent's conversation is outside the scope. Its reference is only known to the subagent through this file.
	fmt.Fprintf(&script, `%q status -c "$(cat parent-id)"; printf 'parent=%%s\n' $?; %q history --runs "$(cat parent-id)"; printf 'runs=%%s\n' $?; `, binary, binary)
	fakeProvider.childCommand = script.String()
	fakeProvider.configure(fixture, "[tools]\noutput_tokens = 60000\n")
	fixture.runReal(0, "--trust", "--tools=off", "parent secret-plan")
	parent := fixture.status().ID
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "parent-id"), []byte(parent), 0600); err != nil {
		t.Fatal(err)
	}
	fixture.runReal(0, "--trust", "--tools=on", "parent task")
	output := subagentOutput(fixture)
	needles := []string{"role=unset", "parent=2", "runs=2", `"run_id"`, `"steps_remaining"`, "Billed tokens:", "inspect your own conversation"}
	for label, commands := range map[string][]string{"allowed": allowed, "refused": refused} {
		code := map[string]int{"allowed": 0, "refused": 5}[label]
		for index, arguments := range commands {
			needles = append(needles, fmt.Sprintf("%s-normal%d=%d\n", label, index, code))
			if !strings.Contains(arguments, "help") && arguments != "--version" {
				needles = append(needles, fmt.Sprintf("%s-stripped%d=%d\n", label, index, code))
			}
		}
	}
	for _, needle := range needles {
		if !strings.Contains(output, needle) {
			t.Fatal(needle, output)
		}
	}
	for _, private := range []string{"secret-plan", "Children:", "child_limit", "Prompting:"} {
		if strings.Contains(output, private) {
			t.Fatal(private, output)
		}
	}
	if !strings.Contains(output, "error: delegating is not available to subagents. ") {
		t.Fatal("no delegation refusal", output)
	}
	var count int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM runs WHERE role='subagent'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatal("grandchild admitted", count)
	}
	assertTreeFinished(fixture)
}

// TestSubagentRecoversMetadataAndNewRootBudget protects child reuse and budgets. Every root run starts a fresh budget, and a named child is reused inside its parent conversation, while the same name under a new parent conversation creates a new child.
func TestSubagentRecoversMetadataAndNewRootBudget(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, fmt.Sprintf("env -u UIO_PARENT -u UIO_TOOLS %q --name worker 'child task'", binary))
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "first root")
	fixture.runReal(0, "--new", "second parent")
	fixture.runReal(0, "-c", fixture.status().ID, "follow-up root")
	var roots, children int
	if err := fixture.database().QueryRow(`SELECT count(DISTINCT root_run_id) FROM runs WHERE role='subagent'`).Scan(&roots); err != nil {
		t.Fatal(err)
	}
	if err := fixture.database().QueryRow(`SELECT count(*) FROM conversations WHERE origin='subagent'`).Scan(&children); err != nil {
		t.Fatal(err)
	}
	// Each root run uses a fresh budget, while the named child is reused within the first parent conversation.
	if roots != 3 || children != 2 {
		t.Fatal(roots, children)
	}
	assertTreeFinished(fixture)
}

// TestSubagentRootModelFlagsSetStartingChoice protects the root flags for the subagent model and effort. They set the choice of a new child, and a child that asks for its own model and effort gets those instead.
func TestSubagentRootModelFlagsSetStartingChoice(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --name first 'child task'; %q --name second --model recorder/parent --effort high 'own choice'", binary, binary))
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "--subagent-model", "recorder/child", "--subagent-effort", "low", "parent task")
	rows, err := fixture.database().Query(`SELECT provider||'/'||model,effort FROM runs WHERE role='subagent' ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var model, effort string
		if err = rows.Scan(&model, &effort); err != nil {
			t.Fatal(err)
		}
		got = append(got, model+" "+effort)
	}
	if strings.Join(got, "|") != "recorder/child low|recorder/parent high" {
		t.Fatal(got, toolOutput(fixture))
	}
	assertTreeFinished(fixture)
}

// TestSubagentSharedBudgetExhaustion protects the shared token budget of a root. The first child gets the whole pool of 2000 tokens. A second child cannot raise its budget with --max-tokens, gets only the 1950 tokens left after the 50 the first billed, and a prompt larger than that ends with exit code 4.
func TestSubagentSharedBudgetExhaustion(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --name a 'child a'; printf 'a=%%s\\n' $?; %q --name b --max-tokens 999999 %q; printf 'b=%%s\\n' $?", binary, binary, strings.Repeat("large child prompt ", 300)))
	// One child place gives each child what the pool has left, so a fits beside the pool.
	fakeProvider.configure(fixture, "[limits]\nmax_output_tokens=1000\n")
	// The recorder's settings already hold a [subagents] table, and TOML allows a table only once, so the limits go into it.
	path := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio", "config.toml")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte(strings.Replace(string(content), "[subagents]\n", "[subagents]\nmax_tokens = 2000\nmax_count = 1\n", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	fixture.runReal(0, "--trust", "parent task")
	// The child cannot raise its budget to fit a request larger than the root's shared allowance.
	output := toolOutput(fixture)
	if !strings.Contains(output, "a=0") || !strings.Contains(output, "b=4") {
		t.Fatal(output)
	}
	// b's cap is the pool minus the 50 tokens a billed.
	rows, err := fixture.database().Query(`SELECT token_limit FROM runs WHERE role='subagent' ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var limits []int64
	for rows.Next() {
		var limit int64
		if err = rows.Scan(&limit); err != nil {
			t.Fatal(err)
		}
		limits = append(limits, limit)
	}
	if len(limits) != 2 || limits[0] != 2000 || limits[1] != 1950 {
		t.Fatal(limits)
	}
	assertTreeFinished(fixture)
}

// TestSubagentConcurrencyPoolAndBusyName protects the child limits. Four paused children fill the concurrency pool, a fifth child is refused with exit code 4, and reusing the name of a running child is refused as busy with exit code 3.
func TestSubagentConcurrencyPoolAndBusyName(t *testing.T) {
	fixture := setup(t)
	gate := filepath.Join(fixture.workingDirectory, "release")
	command := fmt.Sprintf("for name in a b c d; do UIO_TEST_PAUSE=after_admission UIO_TEST_READY=%q-$name %q --name $name 'paused' & done; for name in a b c d; do while [ ! -f %q-$name ]; do sleep .01; done; done; %q list --active --json; %q --name fifth 'refused'; printf 'fifth=%%s\\n' $?; %q --name a 'busy'; printf 'busy=%%s\\n' $?; for name in a b c d; do touch %q-$name.release; done; wait", gate, binary, gate, binary, binary, binary, gate)
	fakeProvider := delegateRecorder(t, command)
	// The children pause through UIO_TEST_PAUSE, a variable that a uio started from the shell sandbox does not take from its caller.
	fakeProvider.configure(fixture, "[sandbox]\nenabled = false\n")
	fixture.runReal(0, "--trust", "parent task")
	output := latestToolOutput(fixture)
	if strings.Count(output, `"owner":"live"`) != 4 || strings.Contains(output, `"root_run_id":null`) || !strings.Contains(output, "fifth=4") || !strings.Contains(output, "busy=3") {
		t.Fatal(output)
	}
	assertTreeFinished(fixture)
}

// TestSubagentTreeCancellationAndRootHardKill stops a root with each signal while a child runs. The whole tree must stop, and the next invocation must recover.
func TestSubagentTreeCancellationAndRootHardKill(t *testing.T) {
	for _, signal := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGKILL} {
		t.Run(signal.String(), func(t *testing.T) {
			fixture := setup(t)
			fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --name worker 'blocked child'", binary))
			fakeProvider.block.Store(true)
			fakeProvider.configure(fixture, "")
			command := fixture.real("--trust", "parent task")
			var stderr bytes.Buffer
			command.Stderr = &stderr
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if command.ProcessState == nil {
					// Cleanup may race a process that has already exited.
					_ = command.Process.Kill()
					// These processes are deliberately stopped; their exit errors are expected.
					_ = command.Wait()
				}
			}()
			select {
			case <-fakeProvider.childStarted:
			case <-time.After(10 * time.Second):
				t.Fatal("child did not start", stderr.String())
			}
			if signal == syscall.SIGINT {
				runs := fixture.snapshot(2)
				if runs[0].Root != nil || runs[0].Phase != "tool" || runs[1].Root == nil || *runs[1].Root != runs[0].Run || runs[1].Phase != "provider" || runs[1].Name == nil || *runs[1].Name != "worker" {
					t.Fatal(runs)
				}
			}
			if err := command.Process.Signal(signal); err != nil {
				t.Fatal(err)
			}
			// These processes are deliberately stopped; their exit errors are expected.
			_ = command.Wait()
			if signal == syscall.SIGKILL {
				fakeProvider.block.Store(false)
				fixture.runReal(0, "continued after parent death")
			}
			assertTreeFinished(fixture)
		})
	}
}

// TestSubagentToolGroupsStopWithRoot kills a root with each signal while children run tools. The children's tool process groups must stop with it, and the next invocation must recover.
func TestSubagentToolGroupsStopWithRoot(t *testing.T) {
	for _, signal := range []syscall.Signal{syscall.SIGINT, syscall.SIGKILL} {
		t.Run(signal.String(), func(t *testing.T) {
			fixture := setup(t)
			marker := filepath.Join(fixture.workingDirectory, "child-tool-started")
			fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --name worker 'child task'", binary))
			fakeProvider.childCommand = fmt.Sprintf("touch %q; sleep 30", marker)
			fakeProvider.configure(fixture, "")
			command := fixture.real("--trust", "parent task")
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if command.ProcessState == nil {
					// Cleanup may race a process that has already exited.
					_ = command.Process.Kill()
					// These processes are deliberately stopped; their exit errors are expected.
					_ = command.Wait()
				}
			}()
			waitFile(t, marker)
			if err := command.Process.Signal(signal); err != nil {
				t.Fatal(err)
			}
			// These processes are deliberately stopped; their exit errors are expected.
			_ = command.Wait()
			if signal == syscall.SIGKILL {
				fakeProvider.mutex.Lock()
				fakeProvider.childCommand = ""
				fakeProvider.mutex.Unlock()
				fixture.runReal(0, "continue after root death")
			}
			assertTreeFinished(fixture)
		})
	}
}

// TestSubagentFollowupUsesCurrentRootSettings protects follow-ups to a child. The child keeps the model and projection epoch it was admitted with, while its deadline and step limit never exceed those of the current root run.
func TestSubagentFollowupUsesCurrentRootSettings(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --name worker --timeout 999999 --max-steps 999999 'child task'", binary))
	fakeProvider.configure(fixture, "[models.\"recorder/child2\"]\ncontext_window=1000000\nmax_output_tokens=1000\nefforts=[\"low\",\"high\"]\n")
	fixture.runReal(0, "--trust", "--timeout", "10", "--max-steps", "2", "first root")
	fixture.runReal(0, "--timeout", "10", "--max-steps", "2", "--subagent-model", "recorder/child2", "--subagent-effort", "low", "second root")
	database := fixture.database()
	var children, models, roots, epochs, exceeded int
	if err := database.QueryRow(`SELECT count(*) FROM conversations WHERE origin='subagent'`).Scan(&children); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRow(`SELECT count(DISTINCT model),count(DISTINCT root_run_id) FROM runs WHERE role='subagent'`).Scan(&models, &roots); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRow(`SELECT count(*) FROM projection_epochs WHERE conversation_id IN (SELECT id FROM conversations WHERE origin='subagent')`).Scan(&epochs); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRow(`SELECT count(*) FROM runs child JOIN runs root ON root.id=child.root_run_id JOIN events e ON e.run_id=child.id AND e.kind='run_started' JOIN events r ON r.run_id=root.id AND r.kind='run_started' WHERE child.deadline_ms>root.deadline_ms OR json_extract(e.payload_json,'$.max_steps')>json_extract(r.payload_json,'$.max_steps')`).Scan(&exceeded); err != nil {
		t.Fatal(err)
	}
	// The follow-up keeps the model admitted with its conversation; only the new root limits apply.
	if children != 1 || models != 1 || roots != 2 || epochs != 1 || exceeded != 0 {
		t.Fatal(children, models, roots, epochs, exceeded, toolOutput(fixture))
	}
	assertTreeFinished(fixture)
}

// TestRunsWithoutLimits protects the default of a prompt: the run and its subagent have no step limit and no deadline, and both finish. A limit of the settings applies to both, and a flag with 0 lifts it for that prompt.
func TestRunsWithoutLimits(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, fmt.Sprintf("%q agent usage; %q --name worker 'child task'", binary, binary))
	fakeProvider.configure(fixture, "")
	limited := func() (steps, deadlines int) {
		t.Helper()
		if err := fixture.database().QueryRow(`SELECT coalesce(sum(max_steps>0),0),count(deadline_ms) FROM (SELECT * FROM runs ORDER BY rowid DESC LIMIT 2)`).Scan(&steps, &deadlines); err != nil {
			t.Fatal(err)
		}
		return steps, deadlines
	}
	fixture.runReal(0, "--trust", "without limits")
	if steps, deadlines := limited(); steps != 0 || deadlines != 0 {
		t.Fatal(steps, deadlines)
	}
	if output := latestToolOutput(fixture); !strings.Contains(output, "no step limit, no time limit") || !strings.Contains(output, "child done") {
		t.Fatal(output)
	}
	fixture.run(0, "settings", "set", "limits.max_steps", "20")
	fixture.run(0, "settings", "set", "limits.timeout_seconds", "600")
	fixture.runReal(0, "limits of the settings")
	if steps, deadlines := limited(); steps != 2 || deadlines != 2 {
		t.Fatal(steps, deadlines)
	}
	fixture.runReal(0, "--max-steps", "0", "--timeout", "0", "lifted once")
	var steps int
	var deadline *int64
	if err := fixture.database().QueryRow(`SELECT max_steps,deadline_ms FROM runs WHERE role='primary' ORDER BY rowid DESC LIMIT 1`).Scan(&steps, &deadline); err != nil || steps != 0 || deadline != nil {
		t.Fatal(steps, deadline, err)
	}
	assertTreeFinished(fixture)
}

// A primary agent reads uio's text written for it: help that lists only what it may run, refusals that point back to that help, and failed subagent runs whose advice it can follow instead of commands it would be refused.
func TestPrimaryAgentReadsAgentText(t *testing.T) {
	fixture := setup(t)
	var script strings.Builder
	for _, arguments := range []string{"help", "--help", "help status", "help trust", "trust list", "list --active", "models refresh"} {
		fmt.Fprintf(&script, "echo '== %s'; %q %s; printf 'exit=%%s\\n' $?; ", arguments, binary, arguments)
	}
	fmt.Fprintf(&script, "echo '== elsewhere'; mkdir sub && (cd sub && %q --name w --model fake/echo 'first'); %q --name w --model fake/echo 'again'; printf 'exit=%%s\\n' $?; ", binary, binary)
	fmt.Fprintf(&script, "echo '== missing'; rmdir sub; %q --name w --model fake/echo 'gone'; printf 'exit=%%s\\n' $?; ", binary)
	fmt.Fprintf(&script, "echo '== full'; %q --name full --model fake/echo 'fake:long 12 8000 bad-summary'; printf 'exit=%%s\\n' $?", binary)
	fakeProvider := delegateRecorder(t, script.String())
	fakeProvider.configure(fixture, "[models.\"fake/echo\"]\ncontext_window = 40000\nmax_output_tokens = 1000\n")
	fixture.runReal(0, "--trust", "parent task")
	var output string
	if err := fixture.database().QueryRow(`SELECT json_extract(e.payload_json,'$.result.model_output') FROM events e JOIN runs r ON r.id=e.run_id WHERE e.kind='tool_result' AND r.role='primary'`).Scan(&output); err != nil {
		t.Fatal(err)
	}
	sections := map[string]string{}
	for _, part := range strings.Split(output, "== ")[1:] {
		name, body, _ := strings.Cut(part, "\n")
		sections[name] = body
	}
	refusal := func(command string) string {
		return "error: uio " + command + ` is not available to agents. Run "uio help" for what is.`
	}
	for name, want := range map[string][]string{
		"help":           {"uio inside an agent run", "Delegating:", "exit=0"},
		"--help":         {"uio inside an agent run", "exit=0"},
		"help status":    {"Show this run's conversation", "exit=0"},
		"help trust":     {refusal("trust"), "exit=5"},
		"list --active":  {"No active runs.", "exit=0"},
		"trust list":     {refusal("trust"), "exit=5"},
		"models refresh": {refusal("models refresh"), "exit=5"},
		"elsewhere":      {"this subagent works in " + fixture.workingDirectory + "/sub; start a new subagent with another --name to work here.", "exit=0"},
		"missing":        {"working directory " + fixture.workingDirectory + "/sub is missing; this subagent cannot continue; start a new subagent with another --name", "exit=1"},
		"full":           {"; start a new subagent with another --name and give it what this one found", "exit=4"},
	} {
		for _, needle := range want {
			if !strings.Contains(sections[name], needle) {
				t.Errorf("%s: missing %q in\n%s", name, needle, sections[name])
			}
		}
	}
	for _, name := range []string{"help", "--help"} {
		for _, word := range []string{"login", "trust", "-q", "Prompting:"} {
			if strings.Contains(sections[name], word) {
				t.Errorf("%s shows %q to an agent:\n%s", name, word, sections[name])
			}
		}
	}
	for name, body := range sections {
		if strings.Contains(body, "uio clear") || strings.Contains(body, "uio fork") || strings.Contains(body, "uio continue") {
			t.Errorf("%s advises an agent to run a refused command:\n%s", name, body)
		}
	}
	assertTreeFinished(fixture)
}

// The advice a person reads for the same failures still names the command that fixes them.
func TestPeopleKeepCommandAdvice(t *testing.T) {
	fixture := setup(t)
	root := fixture.workingDirectory
	subdirectory := filepath.Join(root, "sub")
	if err := os.Mkdir(subdirectory, 0700); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = subdirectory
	fixture.run(0, "--trust", "first")
	fixture.workingDirectory = root
	if _, stderr := fixture.run(2, "again"); !strings.Contains(stderr, fmt.Sprintf("this conversation works in %s, and you are in %s; start one here with uio --new, move it here with uio fork --here, pick one with -c REF, or detach with uio clear (conversation.project_mismatch)\n", subdirectory, root)) {
		t.Fatal(stderr)
	}
	if err := os.Remove(subdirectory); err != nil {
		t.Fatal(err)
	}
	if _, stderr := fixture.run(1, "gone"); !strings.Contains(stderr, fmt.Sprintf("error: working directory %s is missing; use uio clear\n", subdirectory)) {
		t.Fatalf("%q", stderr)
	}
	if output, _ := fixture.run(0, "help"); !strings.Contains(output, "Usage:") || !strings.Contains(output, "login PROVIDER") {
		t.Fatal(output)
	}
}

// TestAgentFileReports exercises nested commands while the parent holds the lease. Neither a different attachment nor an explicit reference may change the report scope.
func TestAgentFileReports(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a": "old\n", "b": "before\n"})
	provider := delegateRecorder(t, "echo changed > a; echo added > b")
	provider.configure(fixture, "")
	fixture.runReal(0, "--trust", "edit")
	fixture.run(0, "name", "mine")
	fixture.run(0, "undo", "--", "b")
	var run string
	database := fixture.database()
	if err := database.QueryRow(`SELECT run_id FROM file_changes`).Scan(&run); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "clear")
	fixture.run(0, "name", "elsewhere")
	var script strings.Builder
	for index, arguments := range []string{"diff --json", "diff --run " + run, "undo --dry-run --json -- a", "redo --dry-run -- b", "undo -- a", "redo -- b", "undo --dry-run --force -- a", "redo --force --dry-run -- b", "diff -c elsewhere", "undo -c elsewhere --dry-run"} {
		fmt.Fprintf(&script, "%q %s; printf 'report%d=%%s\\n' $?; ", binary, arguments, index)
	}
	provider.mutex.Lock()
	provider.command = script.String()
	provider.mutex.Unlock()
	fixture.runReal(0, "-c", "mine", "review")
	output := latestToolOutput(fixture)
	for _, want := range []string{`"state":"partial"`, `"dry_run":true`, "+changed", "+added", "would be restored b", "report0=0", "report1=0", "report2=0", "report3=0", "report4=5", "report5=5", "report6=5", "report7=5", "report8=5", "report9=5"} {
		if !strings.Contains(output, want) {
			t.Fatalf("missing %q: %s", want, output)
		}
	}
	if strings.Contains(output, "uio fork") || strings.Contains(output, "git reset") {
		t.Fatal(output)
	}
	expectFiles(t, fixture, map[string]string{"a": "changed\n", "b": "before\n"})
	var restores int
	if err := database.QueryRow(`SELECT count(*) FROM file_restores`).Scan(&restores); err != nil || restores != 1 {
		t.Fatal(restores, err)
	}
	if fixture.status().Name != "elsewhere" {
		t.Fatal("agent changed attachment")
	}
	assertTreeFinished(fixture)
}

// TestAgentHiddenSnapshot keeps Git history from revealing a file hidden by the conversation's sandbox settings.
func TestAgentHiddenSnapshot(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"private.txt": "sensitive old value\n", "visible": "old\n"})
	provider := delegateRecorder(t, "echo changed > private.txt; echo updated > visible")
	// Disable OS sandboxing so the initial turn can edit private.txt into Git snapshots while keeping private.txt pinned in sandbox.hidden_files.
	provider.configure(fixture, "[sandbox]\nenabled = false\nhidden_files = [\"private.txt\"]\n")
	fixture.runReal(0, "--trust", "edit")
	provider.mutex.Lock()
	provider.command = fmt.Sprintf(`%q diff --json; echo diff=$?; %q undo --dry-run -- private.txt; echo hidden=$?; %q undo --dry-run -- visible; echo visible=$?`, binary, binary, binary)
	provider.mutex.Unlock()
	fixture.runReal(0, "review")
	output := latestToolOutput(fixture)
	if strings.Contains(output, "sensitive old value") || !strings.Contains(output, "diff=5") || !strings.Contains(output, "hidden=5") || !strings.Contains(output, "visible=0") {
		t.Fatal(output)
	}
}

// latestToolOutput reads the result once, without the duplicate model-facing copy in the event JSON.
func latestToolOutput(fixture *testFixture) string {
	fixture.t.Helper()
	var output string
	if err := fixture.database().QueryRow(`SELECT json_extract(payload_json,'$.result.model_output') FROM events WHERE kind='tool_result' ORDER BY id DESC LIMIT 1`).Scan(&output); err != nil {
		fixture.t.Fatal(err)
	}
	return output
}

// TestSubagentOutlivesTheCommandTimeout runs a subagent that takes longer than the command timeout. The parent waits for it, because a subagent has its own deadline, and the child's answer reaches the parent as a completed command.
func TestSubagentOutlivesTheCommandTimeout(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --name slow 'slow child'", binary))
	fakeProvider.childDelay = 5 * time.Second
	fakeProvider.configure(fixture, "[tools]\ntimeout_seconds = 3\n")
	if output, _ := fixture.runReal(0, "--trust", "parent task"); output != "parent done\n" {
		t.Fatal(output)
	}
	result := toolOutput(fixture)
	if !strings.Contains(result, "child done") || strings.Contains(result, "timed_out") {
		t.Fatal(result)
	}
	assertTreeFinished(fixture)
}

// TestUserSelectsSubagentByQualifiedAndUniqueBareName protects user-facing subagent selection: both PARENT/NAME and a unique bare subagent name select the child in history, last and diff.
func TestUserSelectsSubagentByQualifiedAndUniqueBareName(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --name slowhelper 'delegate task'", binary))
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "parent task")
	fixture.run(0, "name", "parent-work")

	for _, reference := range []string{"slowhelper", "parent-work/slowhelper"} {
		history, _ := fixture.run(0, "history", "-c", reference)
		if !strings.Contains(history, "child done") {
			t.Fatalf("history -c %s did not show subagent transcript:\n%s", reference, history)
		}
		last, _ := fixture.run(0, "last", "-c", reference)
		if strings.TrimSpace(last) != "child done" {
			t.Fatalf("last -c %s returned %q, want child done", reference, last)
		}
		// diff selects the subagent cleanly and explains that a subagent's file changes belong to its primary conversation (exit 5 rather than exit 2 not-found).
		_, diffErr := fixture.run(5, "diff", "-c", reference)
		if !strings.Contains(diffErr, "primary conversation") {
			t.Fatalf("diff -c %s returned unexpected error: %s", reference, diffErr)
		}
	}
}
