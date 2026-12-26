package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// hookEnvelope is the part of a prompt's JSON result that reports hooks.
type hookEnvelope struct {
	Status string `json:"status"`
	Cause  string `json:"cause"`
	Hooks  []struct {
		Hook     string `json:"hook"`
		Command  string `json:"command"`
		Status   string `json:"status"`
		Attempts int    `json:"attempts"`
		ExitCode *int   `json:"exit_code"`
	} `json:"hooks"`
}

// decodeHooks parses the JSON result of a prompt run and fails the test when it is not valid JSON.
func decodeHooks(t *testing.T, output string) hookEnvelope {
	t.Helper()
	var decoded hookEnvelope
	if err := json.Unmarshal([]byte(output), &decoded); err != nil {
		t.Fatal(err, output)
	}
	return decoded
}

// editThenAnswer is a model that changes a.txt with its first request and answers "done" after it, and answers without commands from then on.
func editThenAnswer(count int, _, _ string) chatReply {
	switch count {
	case 1:
		return chatReply{text: "editing", commands: []string{"echo two > a.txt"}}
	case 2:
		return chatReply{text: "done"}
	}
	return chatReply{text: "nothing to change"}
}

// TestAfterEditHookRunsBeforeChecks runs a formatter as an after_edit hook and a check that only passes on the formatted file. The hook runs first, reads the changed paths on stdin, and its change is part of the run's undo. A later run that changes nothing runs no hook.
func TestAfterEditHookRunsBeforeChecks(t *testing.T) {
	fixture := setup(t)
	settings := "[checks]\ncommands = [\"grep -q FORMATTED a.txt\"]\n[hooks]\nafter_edit = [\"cat > input.json && echo FORMATTED >> a.txt\"]\n"
	gitProject(t, fixture, map[string]string{"a.txt": "one\n", ".agents/uio.toml": settings})
	server := newChatServer(t, editThenAnswer)
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	stdout, stderr := fixture.runReal(0, "--trust", "edit the file")
	if stdout != "done\n" {
		t.Errorf("the check must pass on the formatted file: %q %s", stdout, stderr)
	}
	hookLine, checkLine := strings.Index(stderr, "hook after_edit cat > input.json && echo FORMATTED >> a.txt passed"), strings.Index(stderr, "check grep -q FORMATTED a.txt passed")
	if hookLine < 0 || checkLine < 0 || hookLine > checkLine {
		t.Error("the hook must run and pass before the check:", stderr)
	}
	expectFiles(t, fixture, map[string]string{"a.txt": "two\nFORMATTED\n"})
	content, err := os.ReadFile(filepath.Join(fixture.workingDirectory, "input.json"))
	if err != nil {
		t.Fatal(err)
	}
	var input struct {
		Version   int      `json:"version"`
		Event     string   `json:"event"`
		Run       string   `json:"run_id"`
		Root      string   `json:"project_root"`
		Paths     []string `json:"paths"`
		Truncated bool     `json:"paths_truncated"`
	}
	if err = json.Unmarshal(content, &input); err != nil || input.Version != 1 || input.Event != "after_edit" || input.Run == "" || input.Root != fixture.workingDirectory || len(input.Paths) != 1 || input.Paths[0] != "a.txt" || input.Truncated {
		t.Errorf("the hook input is wrong: %v %s", err, content)
	}
	if history, _ := fixture.run(0, "history"); !strings.Contains(history, "[hook after_edit: cat > input.json && echo FORMATTED >> a.txt passed]") {
		t.Error("history does not show the hook:", history)
	}
	fixture.run(0, "undo")
	expectFiles(t, fixture, map[string]string{"a.txt": "one\n", "input.json": ""})

	if _, stderr = fixture.runReal(0, "--trust", "look again"); strings.Contains(stderr, "hook after_edit") {
		t.Error("a run that changed no files ran the hook:", stderr)
	}
}

// TestAfterEditHookFailureGoesBackToModel runs a hook that fails until the model fixes the file. The failure reaches the model like a failed check, the hook runs again after the fix, and history shows both outcomes.
func TestAfterEditHookFailureGoesBackToModel(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"state.txt": "ok\n", ".agents/uio.toml": "[hooks]\nafter_edit = [\"grep -q ok state.txt\"]\n"})
	var sentBack string
	server := newChatServer(t, func(count int, _, last string) chatReply {
		switch count {
		case 1:
			return chatReply{text: "breaking it", commands: []string{"echo bad > state.txt"}}
		case 2:
			return chatReply{text: "done too early"}
		case 3:
			sentBack = last
			return chatReply{text: "fixing it", commands: []string{"echo ok > state.txt"}}
		}
		return chatReply{text: "fixed it"}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	stdout, stderr := fixture.runReal(0, "--trust", "change the state")
	if stdout != "fixed it\n" {
		t.Errorf("stdout must hold only the answer after the passing hook: %q", stdout)
	}
	if !strings.Contains(sentBack, `after_edit hook "grep -q ok state.txt"`) || !strings.Contains(sentBack, "failed with exit 1") {
		t.Error("the model did not get the failed hook:", sentBack)
	}
	if !strings.Contains(stderr, "hook after_edit grep -q ok state.txt failed with exit 1; the model continues") || !strings.Contains(stderr, "hook after_edit grep -q ok state.txt passed") {
		t.Error("stderr must show both hook outcomes:", stderr)
	}
	history, _ := fixture.run(0, "history")
	if !strings.Contains(history, "[hook after_edit: grep -q ok state.txt failed with exit 1; the model continued]") || !strings.Contains(history, "[hook after_edit: grep -q ok state.txt passed]") {
		t.Error("history does not show the hook:", history)
	}
}

// TestHookTimeoutEndsRun runs a hook that outlives hooks.timeout_seconds with no attempts left: the run stops with hook.failed and exit 8, the JSON result reports the hook, and retry then needs --repeat.
func TestHookTimeoutEndsRun(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n", ".agents/uio.toml": "[checks]\nattempts = 0\n[hooks]\nafter_edit = [\"sleep 5\"]\ntimeout_seconds = 1\n"})
	server := newChatServer(t, editThenAnswer)
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	stdout, stderr := fixture.runReal(7, "--trust", "--json", "edit the file")
	decoded := decodeHooks(t, stdout)
	if decoded.Status != "stopped" || decoded.Cause != "hook.failed" || len(decoded.Hooks) != 1 || decoded.Hooks[0].Hook != "after_edit" || decoded.Hooks[0].Status != "failed" || decoded.Hooks[0].ExitCode != nil {
		t.Error("the run must stop with hook.failed and report the hook:", stdout)
	}
	if !strings.Contains(stderr, `the after_edit hook "sleep 5" still was stopped after 1s`) {
		t.Error("the error must name the hook:", stderr)
	}
	if _, stderr = fixture.runReal(2, "retry", "--trust"); !strings.Contains(stderr, "hooks") {
		t.Error("retry must name the hook as a risk:", stderr)
	}
}

// TestAfterRunHookOnlyObserves runs three after_run hooks: one reads its input and passes, the others try to write the project and a temporary index in the Git folder, which their sandbox blocks. A failure is a warning that leaves the run's result alone. --no-hooks and --tools=off run no hooks, and the JSON stream reports each hook.
func TestAfterRunHookOnlyObserves(t *testing.T) {
	fixture := setup(t)
	reader := `input=$(cat); case "$input" in *'"event":"after_run"'*'"paths":["a.txt"]'*'"status":"completed"'*) ;; *) exit 9 ;; esac`
	settings := "[hooks]\nafter_run = ['''" + reader + "''', 'touch written.txt', 'touch .git/index.stash.1']\n"
	gitProject(t, fixture, map[string]string{"a.txt": "one\n", ".agents/uio.toml": settings})
	server := newChatServer(t, editThenAnswer)
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	stdout, stderr := fixture.runReal(0, "--trust", "--json", "edit the file")
	decoded := decodeHooks(t, stdout)
	if decoded.Status != "completed" || len(decoded.Hooks) != 3 || decoded.Hooks[0].Status != "passed" || decoded.Hooks[1].Status != "failed" || decoded.Hooks[2].Status != "failed" || decoded.Hooks[1].Hook != "after_run" {
		t.Error("the result must report the hooks and stay completed:", stdout, stderr)
	}
	if !strings.Contains(stderr, "hook after_run touch written.txt failed with exit 1\n") {
		t.Error("the blocked write must be a warning:", stderr)
	}
	expectFiles(t, fixture, map[string]string{"written.txt": "", "a.txt": "two\n"})
	if history, _ := fixture.run(0, "history"); !strings.Contains(history, "[hook after_run: touch written.txt failed with exit 1]") {
		t.Error("history does not show the hook:", history)
	}

	stdout, _ = fixture.runReal(0, "--trust", "--json-stream", "look again")
	if strings.Count(stdout, `"type":"hook.finished"`) != 3 || !strings.Contains(stdout, `"hook":"after_run"`) {
		t.Error("the stream must report each hook:", stdout)
	}
	for _, args := range [][]string{{"--set", "hooks.after_run="}, {"--tools=off"}} {
		if stdout, stderr = fixture.runReal(0, append(append([]string{"--trust", "--json"}, args...), "once more")...); len(decodeHooks(t, stdout).Hooks) != 0 || strings.Contains(stderr, "hook after_run") {
			t.Error(args, "must run no hooks:", stdout, stderr)
		}
	}
}

// TestHooksSkippedWithoutSandbox protects the rule that project settings never run hooks on the host: with the sandbox off, hooks are skipped with a warning.
func TestHooksSkippedWithoutSandbox(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n", ".agents/uio.toml": "[hooks]\nafter_run = ['touch ran.txt']\n"})
	server := newChatServer(t, editThenAnswer)
	server.configure(fixture, fmt.Sprintf(localModels, 100000)+"[sandbox]\nenabled = false\n")
	_, stderr := fixture.runReal(0, "--trust", "edit the file")
	if !strings.Contains(stderr, "hooks did not run: they need the shell sandbox") {
		t.Error("the skipped hooks must be named:", stderr)
	}
	expectFiles(t, fixture, map[string]string{"ran.txt": ""})
}

// TestHooksNeedTrustAndNoRecursion protects two limits. A project file that adds hooks to a trusted folder must be confirmed again. A hook that starts uio is refused, so it cannot start another run.
func TestHooksNeedTrustAndNoRecursion(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n", ".agents/uio.toml": "[checks]\nattempts = 1\n"})
	server := newChatServer(t, editThenAnswer)
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	fixture.runReal(0, "--trust", "first")
	writeProject(t, fixture, map[string]string{".agents/uio.toml": "[hooks]\nafter_run = [" + strconv.Quote(textutil.ShellQuote(binary)+" status") + "]\n"})
	// Without a terminal uio cannot ask, so it refuses; TestProjectHooks covers the hook's place in the question.
	fixture.runReal(6, "second")
	stdout, _ := fixture.runReal(0, "--trust", "--json", "third")
	if decoded := decodeHooks(t, stdout); len(decoded.Hooks) != 1 || decoded.Hooks[0].ExitCode == nil || *decoded.Hooks[0].ExitCode != 5 {
		t.Error("a hook that starts uio must be refused with exit 5:", stdout)
	}
}

// TestCancelledRunRunsNoHooks interrupts a run between tool calls: its record holds no hook results, while an uninterrupted run of the same project records its after_run hook.
func TestCancelledRunRunsNoHooks(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n", ".agents/uio.toml": "[hooks]\nafter_run = ['true']\n"})
	command, _ := paused(fixture, "after_tool_result", "fake:tools")
	if err := command.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	// The process is deliberately stopped; its exit error is expected.
	_ = command.Wait()
	fixture.run(0, "--trust", "fake:tools")
	rows, err := fixture.database().Query(`SELECT json_extract(payload_json,'$.status'), coalesce(json_extract(payload_json,'$.hook_results'),'') FROM events WHERE kind='run_finished' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var found []string
	for rows.Next() {
		var status, hooks string
		if err = rows.Scan(&status, &hooks); err != nil {
			t.Fatal(err)
		}
		found = append(found, status+" "+hooks)
	}
	if len(found) != 2 || found[0] != "cancelled " || !strings.HasPrefix(found[1], "completed [{\"hook\":\"after_run\"") {
		t.Error("only the uninterrupted run may run the hook:", found)
	}
}

// TestUserHooksRunOutsideSandbox protects Plan 5: an after_run hook from user settings runs outside the sandbox (writing to a file in the user's home folder and reaching a local HTTP server, even when sandbox.enabled = false), receives no prompt text or secrets, while the same hook from .agents/uio.toml is blocked by the sandbox.
func TestUserHooksRunOutsideSandbox(t *testing.T) {
	newWebhook := func(t *testing.T) (int, func() []string) {
		t.Helper()
		var mutex sync.Mutex
		var bodies []string
		webhook := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			body, _ := io.ReadAll(request.Body)
			mutex.Lock()
			bodies = append(bodies, string(body))
			mutex.Unlock()
			writer.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(webhook.Close)
		return webhook.Listener.Addr().(*net.TCPAddr).Port, func() []string {
			mutex.Lock()
			defer mutex.Unlock()
			return append([]string(nil), bodies...)
		}
	}
	postCommand := func(logPath string, webhookPort int) string {
		// Use Bash's built-in /dev/tcp rather than curl so the hook works in minimal containers such as Alpine.
		return fmt.Sprintf("body=$(cat); printf '%%s' \"$body\" > %s && exec 3<>/dev/tcp/127.0.0.1/%d && printf 'POST / HTTP/1.1\\r\\nHost: 127.0.0.1\\r\\nContent-Length: %%d\\r\\nConnection: close\\r\\n\\r\\n%%s' \"${#body}\" \"$body\" >&3 && cat <&3 >/dev/null && exec 3>&-", textutil.ShellQuote(logPath), webhookPort)
	}

	// Part 1: user hook in ~/.config/uio/config.toml succeeds against home folder and local HTTP server, with sandbox on and with sandbox off.
	for _, sandboxEnabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("user_hook_sandbox_%t", sandboxEnabled), func(t *testing.T) {
			fixture := setup(t)
			webhookPort, readBodies := newWebhook(t)
			gitProject(t, fixture, map[string]string{"a.txt": "one\n"})
			fakeHome := filepath.Join(filepath.Dir(fixture.dataDirectory), "userhome")
			if err := os.MkdirAll(fakeHome, 0700); err != nil {
				t.Fatal(err)
			}
			homeLog := filepath.Join(fakeHome, "hook-log.json")
			hookCmd := postCommand(homeLog, webhookPort)
			server := newChatServer(t, editThenAnswer)
			server.configure(fixture, fmt.Sprintf(localModels, 100000)+fmt.Sprintf("[sandbox]\nenabled = %t\n[hooks]\nafter_run = [%s]\n", sandboxEnabled, strconv.Quote(hookCmd)))
			cmd := fixture.real("--trust", "--json", "SECRET_PROMPT_MARKER edit the file")
			cmd.Env = append(cmd.Env, "HOME="+fakeHome)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("user hook run failed: %v\n%s", err, out)
			}
			logged, readErr := os.ReadFile(homeLog)
			if readErr != nil {
				t.Fatalf("user hook did not write to $HOME: %v\n%s", readErr, out)
			}
			if !strings.Contains(string(logged), `"event":"after_run"`) || strings.Contains(string(logged), "SECRET_PROMPT_MARKER") {
				t.Fatalf("unexpected user hook payload: %s", string(logged))
			}
			bodies := readBodies()
			if len(bodies) == 0 || !strings.Contains(bodies[len(bodies)-1], `"event":"after_run"`) {
				t.Fatalf("user hook did not reach webhook server; bodies=%v", bodies)
			}
		})
	}

	// Part 2: identical hook in .agents/uio.toml is blocked by the sandbox from writing to $HOME or reaching the network.
	t.Run("project_hook_stays_sandboxed", func(t *testing.T) {
		fixture := setup(t)
		webhookPort, readBodies := newWebhook(t)
		fakeHome := filepath.Join(filepath.Dir(fixture.dataDirectory), "projhome")
		if err := os.MkdirAll(fakeHome, 0700); err != nil {
			t.Fatal(err)
		}
		homeLog := filepath.Join(fakeHome, "blocked-log.json")
		hookCmd := postCommand(homeLog, webhookPort)
		gitProject(t, fixture, map[string]string{"a.txt": "one\n", ".agents/uio.toml": fmt.Sprintf("[hooks]\nafter_run = [%s]\n", strconv.Quote(hookCmd))})
		server := newChatServer(t, editThenAnswer)
		server.configure(fixture, fmt.Sprintf(localModels, 100000))
		cmd := fixture.real("--trust", "--json", "edit the file")
		cmd.Env = append(cmd.Env, "HOME="+fakeHome)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("project hook run failed: %v\n%s", err, out)
		}
		decoded := decodeHooks(t, string(out))
		if len(decoded.Hooks) != 1 || decoded.Hooks[0].Status != "failed" {
			t.Fatalf("expected sandboxed project hook to fail, got: %s", out)
		}
		if _, statErr := os.Stat(homeLog); !os.IsNotExist(statErr) {
			t.Fatalf("project hook wrote to $HOME despite sandbox: %v", statErr)
		}
		if bodies := readBodies(); len(bodies) != 0 {
			t.Fatalf("project hook reached webhook despite sandbox: %v", bodies)
		}
	})
}
