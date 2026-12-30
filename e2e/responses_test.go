package e2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tokens"
)

// recorder is a fake responses-protocol server. It streams a scripted answer with optional deltas, a scripted shell command and optional commentary, and records every request body so tests can inspect what uio sent.
type recorder struct {
	answer    string
	deltaSent chan struct{}
	complete  chan struct{}
	server    *httptest.Server
	mutex     sync.Mutex
	requests  [][]byte
	command   string
	// commands is a command list for the first response; command, when set, is appended.
	commands []string
	// arguments, when set, replaces the encoded arguments of the first response's call verbatim, so a test can send a call that does not match the schema.
	arguments   string
	timeout     *int
	partial     bool
	status      int
	deltas      []string
	emptyOutput bool
	commentary  string
}

// newRecorder starts the fake responses server. The command is the shell command that its scripted tool call asks the model to run. The server stops when the test ends.
func newRecorder(t *testing.T, command string) *recorder {
	fakeProvider := &recorder{command: command}
	fakeProvider.server = httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		content, _ := io.ReadAll(request.Body)
		crossProcessBoundary()
		fakeProvider.mutex.Lock()
		fakeProvider.requests = append(fakeProvider.requests, content)
		count := len(fakeProvider.requests)
		command, timeout, partial, status := fakeProvider.command, fakeProvider.timeout, fakeProvider.partial, fakeProvider.status
		commands := append([]string(nil), fakeProvider.commands...)
		if command != "" {
			commands = append(commands, command)
		}
		rawArguments := fakeProvider.arguments
		answer, emptyOutput, commentary := fakeProvider.answer, fakeProvider.emptyOutput, fakeProvider.commentary
		deltas := append([]string(nil), fakeProvider.deltas...)
		deltaSent, complete := fakeProvider.deltaSent, fakeProvider.complete
		fakeProvider.mutex.Unlock()
		if status != 0 {
			responseWriter.WriteHeader(status)
			if _, err := responseWriter.Write([]byte(`{"error":{"message":"test-secret"}}`)); err != nil {
				t.Fatal(err)
			}
			return
		}
		if partial {
			if _, err := responseWriter.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")); err != nil {
				t.Fatal(err)
			}
			return
		}
		if answer == "" {
			answer = "final <>&"
		}
		items := []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": answer}}}}
		if (len(commands) > 0 || rawArguments != "") && count == 1 {
			arguments, _ := textutil.EncodeJSON(map[string]any{"commands": commands, "timeout_seconds": timeout})
			if rawArguments != "" {
				arguments = []byte(rawArguments)
			}
			items = []any{map[string]any{"type": "reasoning", "id": "reasoning_fixture", "encrypted_content": "opaque", "summary": []any{}}, map[string]any{"type": "function_call", "call_id": "wire-call", "name": "bash", "arguments": string(arguments)}}
		}
		if commentary != "" && len(commands) > 0 && count == 1 {
			items = append([]any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": commentary}}}}, items...)
		}
		for _, text := range deltas {
			delta, _ := textutil.EncodeJSON(map[string]string{"type": "response.output_text.delta", "delta": text})
			if _, err := responseWriter.Write(append(append([]byte("data: "), delta...), []byte("\n\n")...)); err != nil {
				t.Fatal(err)
			}
		}
		if deltaSent != nil {
			responseWriter.(http.Flusher).Flush()
			close(deltaSent)
			select {
			case <-complete:
			case <-request.Context().Done():
				return
			}
		}
		if emptyOutput {
			for index, item := range items {
				done, _ := textutil.EncodeJSON(map[string]any{"type": "response.output_item.done", "output_index": index, "item": item})
				if _, err := responseWriter.Write(append(append([]byte("data: "), done...), []byte("\n\n")...)); err != nil {
					t.Fatal(err)
				}
			}
			items = []any{}
		}
		event, _ := textutil.EncodeJSON(map[string]any{"type": "response.completed", "response": map[string]any{"id": fmt.Sprint("response-", count), "status": "completed", "output": items, "usage": map[string]any{"input_tokens": 100, "output_tokens": 10, "input_tokens_details": map[string]int{"cached_tokens": 60}}}})
		if _, err := responseWriter.Write(append(append([]byte("data: "), event...), []byte("\n\n")...)); err != nil {
			t.Fatal(err)
		}
	}))
	t.Cleanup(fakeProvider.server.Close)
	return fakeProvider
}

// TestResponsesTerminalCompletedText protects terminal output when the provider sends the answer in deltas, only in the completed event, or in both: the answer is shown once, never missing and never duplicated.
func TestResponsesTerminalCompletedText(t *testing.T) {
	for _, emptyOutput := range []bool{false, true} {
		for _, testCase := range []struct {
			name   string
			deltas []string
		}{{"completed-only", nil}, {"partial-deltas", []string{"final "}}, {"all-deltas", []string{"final ", "<>&"}}} {
			t.Run(fmt.Sprintf("empty-envelope-%t/%s", emptyOutput, testCase.name), func(t *testing.T) {
				fixture := setup(t)
				fakeProvider := newRecorder(t, "")
				fakeProvider.deltas = testCase.deltas
				fakeProvider.emptyOutput = emptyOutput
				fakeProvider.configure(fixture, "")
				command := fixture.real("--tools=off", "explain the code")
				terminal, err := pty.Start(command)
				if err != nil {
					t.Fatal(err)
				}
				// The operation's result is already determined; closing this handle is cleanup only.
				defer func() { _ = terminal.Close() }()
				text := make(chan []byte, 1)
				go func() { content, _ := io.ReadAll(terminal); text <- content }()
				if err = command.Wait(); err != nil {
					t.Fatal(err)
				}
				select {
				case content := <-text:
					if strings.Count(string(content), "final <>&") != 1 {
						t.Fatalf("completed answer missing or duplicated: %q", content)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("terminal did not close")
				}
			})
		}
	}
}

// TestSettingsGPT61SolKeepsEffort protects settings for a model with built-in capability records. Setting the model keeps its default effort, unsupported efforts are refused with the list of supported ones, and the offline model list contains the built-in record.
func TestSettingsGPT61SolKeepsEffort(t *testing.T) {
	fixture := setup(t)
	base := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio")
	if err := os.MkdirAll(base, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(base, "config.toml")
	if err := os.WriteFile(path, []byte("model = \"openai/gpt-6-sol\"\neffort = \"low\" # keep my choice\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixture.runReal(0, "settings", "set", "model", `"openai/gpt-6.1-sol"`)
	output, _ := fixture.runReal(0, "settings", "--json")
	var view struct {
		Settings []struct {
			Key   string `json:"key"`
			Value any    `json:"effective_value"`
		}
	}
	if err := json.Unmarshal([]byte(output), &view); err != nil {
		t.Fatal(output, err)
	}
	values := map[string]any{}
	for _, entry := range view.Settings {
		values[entry.Key] = entry.Value
	}
	if values["model"] != "openai/gpt-6.1-sol" || values["effort"] != "low" {
		t.Fatal("lost default model or effort", output)
	}
	fixture.runReal(0, "settings", "set", "subagents.model", `"chatgpt/gpt-6.1-sol"`)
	fixture.runReal(0, "settings", "set", "subagents.effort", `"high"`)
	_, progress := fixture.runReal(2, "settings", "set", "effort", `"none"`)
	if !strings.Contains(progress, "low medium high xhigh max") {
		t.Fatal("missing supported efforts", progress)
	}
	command := fixture.real("models", "openai", "--json")
	command.Env = append(command.Env, "OPENAI_API_KEY=")
	content, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	var models []struct {
		Model   string
		Record  bool `json:"capability_record"`
		Efforts []string
	}
	if err = member(string(content), "models", &models); err != nil {
		t.Fatal(err)
	}
	for _, model := range models {
		if model.Model == "openai/gpt-6.1-sol" && model.Record && strings.Join(model.Efforts, " ") == "low medium high xhigh max" {
			return
		}
	}
	t.Fatal("builtin capability record missing from offline list", string(content))
}

// TestResponsesEmptyEnvelopeJSON protects JSON output when the completed event carries no output items: the streamed answer must still be returned.
func TestResponsesEmptyEnvelopeJSON(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fakeProvider.emptyOutput = true
	fakeProvider.configure(fixture, "")
	output, _ := fixture.runReal(0, "--tools=off", "--json", "reply with a short answer")
	var result struct {
		Response string
		Status   string
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil || result.Response != "final <>&" || result.Status != "completed" {
		t.Fatal("missing JSON answer", output, err)
	}
}

// TestResponsesEmptyEnvelopeToolReplay protects replay when the completed event carries no output items. Streamed reasoning and tool calls must still run and be replayed, and the replay prefix must not change across processes.
func TestResponsesEmptyEnvelopeToolReplay(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "printf OK > completed-stream-tool.txt")
	fakeProvider.emptyOutput = true
	fakeProvider.configure(fixture, "")
	output, _ := fixture.runReal(0, "--trust", "read and explain")
	if output != "final <>&\n" {
		t.Fatal("missing answer", output)
	}
	content, err := os.ReadFile(filepath.Join(fixture.workingDirectory, "completed-stream-tool.txt"))
	if err != nil || string(content) != "OK" {
		t.Fatal("streamed call did not execute", string(content), err)
	}
	fakeProvider.mutex.Lock()
	var firstAnswer map[string]json.RawMessage
	err = json.Unmarshal(fakeProvider.requests[1], &firstAnswer)
	fakeProvider.mutex.Unlock()
	if err != nil || !bytes.Contains(firstAnswer["input"], []byte(`"encrypted_content":"opaque"`)) || !bytes.Contains(firstAnswer["input"], []byte(`"call_id":"wire-call"`)) {
		t.Fatal("streamed reasoning/call were not replayed", err)
	}
	fixture.runReal(0, "follow up")
	fakeProvider.mutex.Lock()
	defer fakeProvider.mutex.Unlock()
	var next map[string]json.RawMessage
	if err = json.Unmarshal(fakeProvider.requests[2], &next); err != nil {
		t.Fatal(err)
	}
	var before, after []json.RawMessage
	if err := json.Unmarshal(firstAnswer["input"], &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(next["input"], &after); err != nil {
		t.Fatal(err)
	}
	for index, item := range before {
		if index >= len(after) || !bytes.Equal(item, after[index]) {
			t.Fatal("streamed replay prefix changed across processes", index)
		}
	}
}

// configure writes settings that point the fixture at this server through the responses protocol, and appends the extra settings text.
func (recorder *recorder) configure(fixture *testFixture, extra string) {
	base := filepath.Join(filepath.Dir(fixture.dataDirectory), "config")
	if err := os.MkdirAll(filepath.Join(base, "uio"), 0700); err != nil {
		fixture.t.Fatal(err)
	}
	config := fmt.Sprintf("model = \"recorder/gpt-6-sol\"\n[providers.recorder]\nprotocol = \"openai-responses\"\nbase_url = %q\napi_key_env = \"UIO_RECORDER_KEY\"\n[models.\"recorder/gpt-6-sol\"]\ncontext_window = 1050000\nmax_output_tokens = 128000\nefforts = [\"none\", \"low\", \"medium\", \"high\"]\n%s", recorder.server.URL, extra)
	if err := os.WriteFile(filepath.Join(base, "uio/config.toml"), []byte(config), 0600); err != nil {
		fixture.t.Fatal(err)
	}
}

// real builds an invocation that takes its model from the settings file written for a recorder server. It removes the fake model selection from the environment and sets the credential the recorder expects.
func (fixture *testFixture) real(arguments ...string) *exec.Cmd {
	command := fixture.command(arguments...)
	environment := []string{}
	for _, variable := range command.Env {
		if !strings.HasPrefix(variable, "UIO_TEST_MODEL=") && !strings.HasPrefix(variable, "XDG_CONFIG_HOME=") {
			environment = append(environment, variable)
		}
	}
	command.Env = append(environment, "XDG_CONFIG_HOME="+filepath.Join(filepath.Dir(fixture.dataDirectory), "config"), "UIO_RECORDER_KEY=test-secret")
	return command
}

// runReal runs uio against a recorder server and checks the exit code. It returns standard output and standard error.
func (fixture *testFixture) runReal(code int, arguments ...string) (string, string) {
	fixture.t.Helper()
	return fixture.runRealEnvironment(code, nil, arguments...)
}

// runRealEnvironment is runReal with extra environment variables.
func (fixture *testFixture) runRealEnvironment(code int, environment []string, arguments ...string) (string, string) {
	fixture.t.Helper()
	command := fixture.real(arguments...)
	command.Env = append(command.Env, environment...)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	crossProcessBoundary()
	got := 0
	if err != nil {
		var exitError *exec.ExitError
		if !errors.As(err, &exitError) {
			fixture.t.Fatal(err)
		}
		got = exitError.ExitCode()
	}
	if got != code {
		fixture.t.Fatalf("%v exit %d want %d: %s / %s", arguments, got, code, &stdout, &stderr)
	}
	return stdout.String(), stderr.String()
}

// TestResponsesBashReplayAcrossProcesses protects replay across processes. The history only grows, earlier request bytes stay identical, reasoning is kept, the epoch cache key stays the same, and a fork keeps the parent's cache routing.
func TestResponsesBashReplayAcrossProcesses(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "printf '\\377\\033[31mred\\033[0m'; pwd; printf '%s' \"$NO_COLOR:$TERM:$UIO_PARENT\"")
	fakeProvider.configure(fixture, "")
	output, progress := fixture.runReal(0, "--trust", "--effort", "low", "first")
	if output != "final <>&\n" || !strings.Contains(progress, "> printf") || !strings.Contains(progress, "< exit 0") {
		t.Fatal(output, progress)
	}
	if _, err := os.Stat(filepath.Join(fixture.workingDirectory, "not-a-file")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	fixture.runReal(0, "second")
	fakeProvider.mutex.Lock()
	requests := append([][]byte{}, fakeProvider.requests...)
	fakeProvider.mutex.Unlock()
	if len(requests) != 3 {
		t.Fatal(len(requests))
	}
	var first, second map[string]json.RawMessage
	if err := json.Unmarshal(requests[1], &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(requests[2], &second); err != nil {
		t.Fatal(err)
	}
	var firstInput, secondInput []json.RawMessage
	if err := json.Unmarshal(first["input"], &firstInput); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(second["input"], &secondInput); err != nil {
		t.Fatal(err)
	}
	if len(secondInput) <= len(firstInput) {
		t.Fatal("history did not grow")
	}
	for i := range firstInput {
		if !bytes.Equal(firstInput[i], secondInput[i]) {
			t.Fatal("prefix changed", i)
		}
	}
	if !bytes.Contains(requests[1], []byte(`"encrypted_content":"opaque"`)) {
		t.Fatal("reasoning omitted")
	}
	if !bytes.Equal(first["prompt_cache_key"], second["prompt_cache_key"]) {
		t.Fatal("epoch cache key changed")
	}
	// A fork replays the parent's prefix, so it must keep the parent's cache routing.
	fixture.runReal(0, "fork")
	fixture.runReal(0, "third")
	fakeProvider.mutex.Lock()
	forkRequest := fakeProvider.requests[len(fakeProvider.requests)-1]
	fakeProvider.mutex.Unlock()
	var forked map[string]json.RawMessage
	if err := json.Unmarshal(forkRequest, &forked); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(forked["prompt_cache_key"], second["prompt_cache_key"]) {
		t.Fatal("fork changed the cache key", string(forked["prompt_cache_key"]), string(second["prompt_cache_key"]))
	}
	usage, _ := fixture.runReal(0, "status", "--requests", "-c", fixture.status().ID, "--json")
	var rows []struct {
		Turn  int             `json:"turn"`
		Step  int             `json:"step"`
		Usage usageReportJSON `json:"usage"`
		Share *float64        `json:"cache_read_share"`
	}
	if err := member(usage, "requests", &rows); err != nil {
		t.Fatal(err, usage)
	}
	if len(rows) != 4 || rows[1].Step != 2 || rows[3].Turn != 3 || rows[3].Usage.CacheRead == nil || *rows[3].Usage.CacheRead != 60 || rows[3].Share == nil || *rows[3].Share != 0.6 {
		t.Fatal(usage)
	}
	database := fixture.database()
	var model, effort string
	if err := database.QueryRow(`SELECT provider||'/'||model,effort FROM runs ORDER BY rowid DESC LIMIT 1`).Scan(&model, &effort); err != nil {
		t.Fatal(err)
	}
	if model != "recorder/gpt-6-sol" || effort != "low" {
		t.Fatal(model, effort)
	}
	var payload string
	if err := database.QueryRow(`SELECT payload_json FROM events WHERE kind='tool_result' LIMIT 1`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(payload, `\u001b`) || !strings.Contains(payload, "�red") || !strings.Contains(payload, fixture.workingDirectory) {
		t.Fatal(payload)
	}
}

// TestNestedCommandsAndPinnedDirectory protects nested invocations. A uio command run by a tool does not change the shell attachment, and tools keep running in the pinned directory.
func TestNestedCommandsAndPinnedDirectory(t *testing.T) {
	fixture := setup(t)
	command := fmt.Sprintf("%q clear; %q status --json; env -u UIO_PARENT -u UIO_TOOLS %q clear; env -u UIO_PARENT -u UIO_TOOLS %q history --json; %q models; %q --help; pwd", binary, binary, binary, binary, binary, binary)
	fakeProvider := newRecorder(t, command)
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "first")
	database := fixture.database()
	var toolResult string
	if err := database.QueryRow(`SELECT payload_json FROM events WHERE kind='tool_result'`).Scan(&toolResult); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(toolResult, "refused") || !strings.Contains(toolResult, "configured") || !strings.Contains(toolResult, fixture.workingDirectory) {
		t.Fatal(toolResult)
	}
	var count int
	if err := database.QueryRow(`SELECT count(*) FROM shell_attachments`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatal("nested command changed attachment", count)
	}
	subdirectory := filepath.Join(fixture.workingDirectory, "sub")
	if err := os.Mkdir(subdirectory, 0700); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = subdirectory
	fixture.runReal(0, "later")
	fakeProvider.mutex.Lock()
	last := fakeProvider.requests[len(fakeProvider.requests)-1]
	fakeProvider.mutex.Unlock()
	if !bytes.Contains(last, []byte("Bash commands still start in")) {
		t.Fatal(string(last))
	}
}

// With tool access revoked, the tools stay declared and a call is answered with a refusal instead of running, so the model can still answer in the same run.
func TestNoToolsRefusesCalls(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "touch forbidden")
	fakeProvider.configure(fixture, "[tools]\nenabled = false\n")
	output, _ := fixture.runReal(0, "hello")
	if output != "final <>&\n" {
		t.Fatal(output)
	}
	if _, err := os.Stat(filepath.Join(fixture.workingDirectory, "forbidden")); !os.IsNotExist(err) {
		t.Fatal("executed revoked tool")
	}
	fakeProvider.mutex.Lock()
	requests := append([][]byte(nil), fakeProvider.requests...)
	fakeProvider.mutex.Unlock()
	if len(requests) != 2 || !bytes.Contains(requests[0], []byte(`"tools":`)) || !bytes.Contains(requests[0], []byte("You have no tool access.")) {
		t.Fatal(len(requests), string(requests[0]))
	}
	if !bytes.Contains(requests[1], []byte("Tool access is revoked for this turn; the command was not run.")) {
		t.Fatal(string(requests[1]))
	}
	var missing, processes int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM tool_calls t WHERE NOT EXISTS(SELECT 1 FROM events e WHERE e.call_id=t.call_id AND e.kind='tool_result')`).Scan(&missing); err != nil {
		t.Fatal(err)
	}
	if err := fixture.database().QueryRow(`SELECT count(*) FROM tool_processes`).Scan(&processes); err != nil {
		t.Fatal(err)
	}
	if missing != 0 || processes != 0 {
		t.Fatal("refusal left pending declarations or started a supervisor", missing, processes)
	}
}

// A call whose command list holds a number runs nothing, even though its first command is valid. The next request answers that call ID with a not_run result that names the mistake, the run completes, and a later run replays the same answer.
func TestMisshapedCallIsAnsweredAndTheRunContinues(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fakeProvider.arguments = `{"commands":["touch made",1],"timeout_seconds":null,"verbatim":null}`
	fakeProvider.configure(fixture, "")
	if output, _ := fixture.runReal(0, "--trust", "hello"); output != "final <>&\n" {
		t.Fatal(output)
	}
	fixture.runReal(0, "again")
	requests := fakeProvider.requestText()
	if len(requests) != 3 {
		t.Fatal(requests)
	}
	for _, request := range requests[1:] {
		var body struct {
			Input []struct {
				Type   string
				CallID string `json:"call_id"`
				Output string
			}
		}
		if err := json.Unmarshal([]byte(request), &body); err != nil {
			t.Fatal(err)
		}
		var answers []string
		for _, item := range body.Input {
			if item.Type == "function_call_output" && item.CallID == "wire-call" {
				answers = append(answers, item.Output)
			}
		}
		if len(answers) != 1 || strings.HasPrefix(strings.TrimSpace(answers[0]), "{") || !strings.Contains(answers[0], "Invalid bash arguments: commands holds a JSON number, but it must be an array of non-empty strings.") {
			t.Fatal(answers)
		}
	}
	if _, err := os.Stat(filepath.Join(fixture.workingDirectory, "made")); !os.IsNotExist(err) {
		t.Fatal("a refused command ran", err)
	}
	var missing, processes int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM tool_calls t WHERE NOT EXISTS(SELECT 1 FROM events e WHERE e.call_id=t.call_id AND e.kind='tool_result')`).Scan(&missing); err != nil {
		t.Fatal(err)
	}
	if err := fixture.database().QueryRow(`SELECT count(*) FROM tool_processes`).Scan(&processes); err != nil {
		t.Fatal(err)
	}
	if missing != 0 || processes != 0 {
		t.Fatal("the refused call left a pending declaration or started a supervisor", missing, processes)
	}
}

// TestFailedRequestsKeepUserMessages protects user input when the provider rejects requests: the secret is not printed, no projection reset happens, and the next request still contains both prompts.
func TestFailedRequestsKeepUserMessages(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fakeProvider.status = 400
	fakeProvider.configure(fixture, "")
	_, stderr := fixture.runReal(1, "--tools=off", "first")
	if strings.Contains(stderr, "test-secret") {
		t.Fatal(stderr)
	}
	fixture.runReal(1, "--tools=off", "second")
	var resets int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM events WHERE kind='projection_reset'`).Scan(&resets); err != nil {
		t.Fatal(err)
	}
	if resets != 0 {
		t.Fatal("failed request reset epoch")
	}
	fakeProvider.mutex.Lock()
	content := fakeProvider.requests[1]
	fakeProvider.mutex.Unlock()
	if !bytes.Contains(content, []byte("first")) || !bytes.Contains(content, []byte("second")) {
		t.Fatal(string(content))
	}
}

// TestPartialResponseAppendsAndNeverExecutes protects against half-received answers. The next prompt after a response that ends early appends to the same prefix instead of resetting it, and tool calls from that response are never declared or executed.
func TestPartialResponseAppendsAndNeverExecutes(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "touch forbidden")
	fakeProvider.partial = true
	fakeProvider.configure(fixture, "")
	fixture.runReal(core.ExitProviderRetry, "--trust", "first")
	fixture.runReal(core.ExitProviderRetry, "second")
	var count int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM events WHERE kind='projection_reset'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("a partial response reset the prefix", count)
	}
	if err := fixture.database().QueryRow(`SELECT count(*) FROM tool_calls`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("declared incomplete calls")
	}
}

// TestBashLimitsFinalize checks that every run limit (run time, steps and tokens) stops the run with exit code 4 and still finishes the run record. A command stopped at the run deadline records the stop, the time it ran and a null exit code.
func TestBashLimitsFinalize(t *testing.T) {
	for _, test := range []struct {
		name, command, limits, internal string
		arguments                       []string
	}{{"run-time", "sleep 30", "", "", []string{"--timeout", "1"}}, {"steps", "true", "", "", []string{"--max-steps", "1"}}, {"tokens", "true", "", "", []string{"--max-tokens", "1"}}} {
		t.Run(test.name, func(t *testing.T) {
			fixture := setup(t)
			fakeProvider := newRecorder(t, test.command)
			fixture.limits = test.internal
			fakeProvider.configure(fixture, "[limits]\n"+test.limits+"\n")
			arguments := append([]string{"--trust"}, test.arguments...)
			arguments = append(arguments, "hello")
			fixture.runReal(4, arguments...)
			var unfinished int
			if err := fixture.database().QueryRow(`SELECT count(*) FROM runs WHERE finished_at_ms IS NULL`).Scan(&unfinished); err != nil {
				t.Fatal(err)
			}
			if unfinished != 0 {
				t.Fatal("unfinished limited run")
			}
			if test.name != "run-time" {
				return
			}
			// A command stopped at the run deadline ran until then, so it records that stop, the time it ran and no exit code, rather than an unknown outcome.
			var status, exitCode string
			var duration int64
			if err := fixture.database().QueryRow(`SELECT json_extract(payload_json,'$.commands[0].status'),json_type(payload_json,'$.commands[0].exit_code'),json_extract(payload_json,'$.commands[0].duration_ms') FROM events WHERE kind='tool_result'`).Scan(&status, &exitCode, &duration); err != nil {
				t.Fatal(err)
			}
			if status != "deadline" || exitCode != "null" || duration < 500 {
				t.Fatal("command stopped at the deadline", status, exitCode, duration)
			}
		})
	}
}

// TestCommandLimitsLetTheRunContinue protects what a command limit stops: only the command. A command that reaches its timeout or prints more than the output limit gives a result with the status timed_out or output_limit and the output it printed, the model reads that result in the next request, and the run completes. A command killed by a signal reports 128 plus the signal number and the signal's name.
func TestCommandLimitsLetTheRunContinue(t *testing.T) {
	for _, test := range []struct {
		name, command, limits, internal, status, label, printed string
		exitCode                                                int
	}{
		{"timeout", "printf before-the-timeout; sleep 30", "[tools]\ntimeout_seconds = 1", "", "timed_out", "output so far; if it needs longer, run it again with a higher timeout_seconds)", "before-the-timeout", 124},
		{"output", "printf start-of-flood; while :; do printf '0123456789abcdef'; done", "", "tool_output_total_bytes=16384", "output_limit", "(stopped at the output limit after ", "start-of-flood", 124},
		{"signal", "printf before-the-signal; kill -KILL $$", "", "", "completed", "(exit 137, killed by SIGKILL, ", "before-the-signal", 137},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := setup(t)
			fakeProvider := newRecorder(t, test.command)
			fixture.limits = test.internal
			fakeProvider.configure(fixture, "[limits]\n"+test.limits+"\n")
			fixture.runReal(0, "--trust", "hello")
			var status, signal string
			var exitCode int
			if err := fixture.database().QueryRow(`SELECT json_extract(payload_json,'$.commands[0].status'),json_extract(payload_json,'$.commands[0].exit_code'),coalesce(json_extract(payload_json,'$.commands[0].signal'),'') FROM events WHERE kind='tool_result'`).Scan(&status, &exitCode, &signal); err != nil {
				t.Fatal(err)
			}
			if status != test.status || exitCode != test.exitCode || (test.name == "signal") != (signal == "SIGKILL") {
				t.Fatal("command result", status, exitCode, signal)
			}
			fakeProvider.mutex.Lock()
			requests := fakeProvider.requests
			fakeProvider.mutex.Unlock()
			if len(requests) != 2 || !strings.Contains(string(requests[1]), test.label) || !strings.Contains(string(requests[1]), test.printed) {
				t.Fatalf("the model did not read the stopped command's output: %d requests, %s", len(requests), requests[len(requests)-1])
			}
		})
	}
}

// TestBashModelTimeoutOverride protects the timeout a model can request for one command. A longer request than the configured limit lets a slow command complete, and a shorter one stops a long command, which the run reports as timed out and then continues.
func TestBashModelTimeoutOverride(t *testing.T) {
	for _, test := range []struct {
		name, command string
		seconds, exit int
	}{
		{"longer", "sleep 2; printf completed", 5, 0},
		{"shorter", "sleep 30", 1, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := setup(t)
			fakeProvider := newRecorder(t, test.command)
			fakeProvider.timeout = &test.seconds
			fallback := 1
			if test.name == "shorter" {
				fallback = 60
			}
			fakeProvider.configure(fixture, fmt.Sprintf("[tools]\ntimeout_seconds = %d\n", fallback))
			fixture.runReal(test.exit, "--trust", "hello")
			if test.name == "shorter" {
				var status string
				if err := fixture.database().QueryRow(`SELECT json_extract(payload_json, '$.commands[0].status') FROM events WHERE kind='tool_result'`).Scan(&status); err != nil || status != "timed_out" {
					t.Fatal(status, err)
				}
			}
			if test.name == "longer" {
				var output string
				if err := fixture.database().QueryRow(`SELECT json_extract(payload_json, '$.result.output') FROM events WHERE kind='tool_result'`).Scan(&output); err != nil {
					t.Fatal(err)
				}
				if !strings.HasPrefix(output, "$ sleep 2; printf completed (exit 0, ") || !strings.HasSuffix(output, "s)\ncompleted\n") {
					t.Fatalf("tool output = %q", output)
				}
			}
		})
	}
}

// TestRealToolInterruptAndRecovery interrupts a running tool with each signal. The next invocation must recover without losing a recorded result.
func TestRealToolInterruptAndRecovery(t *testing.T) {
	for _, signal := range []syscall.Signal{syscall.SIGINT, syscall.SIGKILL} {
		t.Run(signal.String(), func(t *testing.T) {
			fixture := setup(t)
			fakeProvider := newRecorder(t, "sleep 30")
			fakeProvider.configure(fixture, "")
			command := fixture.real("--trust", "hello")
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, func() bool {
				if _, err := os.Stat(filepath.Join(fixture.dataDirectory, "uio.db")); err != nil {
					return false
				}
				database := fixture.database()
				var count int
				// The database file appears before schema initialization commits.
				if err := database.QueryRow(`SELECT count(*) FROM events WHERE kind='tool_started'`).Scan(&count); err != nil {
					return false
				}
				return count == 1
			})
			if err := command.Process.Signal(signal); err != nil {
				t.Fatal(err)
			}
			// These processes are deliberately stopped; their exit errors are expected.
			_ = command.Wait()
			// The supervisor outlives uio briefly while it stops the tool and records the result; recovery must find that result, not race it.
			var supervisor int
			if err := fixture.database().QueryRow(`SELECT supervisor_pid FROM tool_processes`).Scan(&supervisor); err != nil {
				t.Fatal(err)
			}
			awaitStopped(t, supervisor)
			fixture.runReal(0, "continue after interruption")
			var missing int
			if err := fixture.database().QueryRow(`SELECT count(*) FROM tool_calls t WHERE NOT EXISTS(SELECT 1 FROM events e WHERE e.call_id=t.call_id AND e.kind='tool_result')`).Scan(&missing); err != nil {
				t.Fatal(err)
			}
			if missing != 0 {
				t.Fatal("recovery lost a result")
			}
		})
	}
}

// TestFileLimitsBeforeProvider protects input limits and piped stdin behaviour. Oversized files and FIFOs are refused with exit code 2 before the provider is contacted, oversized piped stdin keeps head and tail within limits.input_bytes with an omission notice on stderr, and an open pipe waits until EOF or SIGINT.
func TestFileLimitsBeforeProvider(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fixture.limits = "input_bytes=128"
	fakeProvider.configure(fixture, "")
	path := filepath.Join(fixture.workingDirectory, "large")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 129), 0600); err != nil {
		t.Fatal(err)
	}
	fixture.runReal(2, "-f", path, "hello")
	fifo := filepath.Join(fixture.workingDirectory, "fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	fixture.runReal(2, "-f", fifo, "hello")
	// An open pipe waits for EOF and exits 130 on SIGINT without contacting the provider.
	command := fixture.real("hello")
	pipeReader, pipeWriter, _ := os.Pipe()
	defer func() { _ = pipeReader.Close() }()
	defer func() { _ = pipeWriter.Close() }()
	command.Stdin = pipeReader
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if err := command.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err == nil {
		t.Fatal("interrupted stdin succeeded")
	}
	fakeProvider.mutex.Lock()
	count := len(fakeProvider.requests)
	fakeProvider.mutex.Unlock()
	if count != 0 {
		t.Fatal("provider contacted for refused or cancelled input")
	}

	// Oversized piped stdin keeps head, omission marker and tail within input_bytes and notes the omitted count on stderr.
	oversized := "START-LINE\n" + strings.Repeat("middle-line-text\n", 40) + "FINAL-LINE\n"
	pipeCommand := fixture.real("--trust", "go")
	pipeCommand.Stdin = strings.NewReader(oversized)
	var stdout, stderr bytes.Buffer
	pipeCommand.Stdout, pipeCommand.Stderr = &stdout, &stderr
	if err := pipeCommand.Run(); err != nil {
		t.Fatalf("oversized piped stdin failed: %v stderr=%s", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "bytes omitted") {
		t.Fatalf("expected omitted byte notice on stderr, got %q", stderr.String())
	}
	fakeProvider.mutex.Lock()
	last := string(fakeProvider.requests[len(fakeProvider.requests)-1])
	fakeProvider.mutex.Unlock()
	if !strings.Contains(last, "START-LINE") || !strings.Contains(last, "FINAL-LINE") || !strings.Contains(last, "bytes omitted]") {
		t.Fatalf("expected head, marker and tail in provider request, got %s", last)
	}
}

// Switching tool access off and on appends notices to one epoch: every request extends the previous one, keeps the same tools and cache key, and the notices appear only on change.
func TestToolsSwitchKeepsEpoch(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "first")
	fixture.runReal(0, "--tools=off", "second")
	fixture.runReal(0, "--tools=off", "third")
	fixture.runReal(0, "fourth")
	fixture.runReal(0, "fifth")
	var count int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM projection_epochs`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatal(count)
	}
	fakeProvider.mutex.Lock()
	requests := append([][]byte(nil), fakeProvider.requests...)
	fakeProvider.mutex.Unlock()
	var bodies []map[string]json.RawMessage
	for _, content := range requests {
		var body map[string]json.RawMessage
		if err := json.Unmarshal(content, &body); err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, body)
	}
	for i := 1; i < len(requests); i++ {
		assertPrefix(t, requests[i-1], requests[i])
		if !bytes.Equal(bodies[i]["tools"], bodies[0]["tools"]) || !bytes.Equal(bodies[i]["prompt_cache_key"], bodies[0]["prompt_cache_key"]) {
			t.Fatal("tools or cache key changed", i)
		}
	}
	notices := []string{"", "Tool access has been revoked.", "", "Tool access has been granted.", ""}
	for i, want := range notices {
		items := requestItems(t, requests[i])
		last := string(items[len(items)-1])
		for _, notice := range []string{"Tool access has been revoked.", "Tool access has been granted."} {
			if strings.Contains(last, notice) != (notice == want) {
				t.Fatal(i, last)
			}
		}
	}
}

var _ = core.Run{}

// awaitStopped waits until pid has exited. A zombie counts as stopped because only its parent can reap it and it no longer runs anything.
func awaitStopped(t *testing.T, processID int) {
	t.Helper()
	waitUntil(t, func() bool {
		process, err := procinfo.Inspect(processID)
		return err != nil || process.Zombie
	})
}

// readPID reads a process identifier that a test script wrote to a file.
func readPID(t *testing.T, path string) int {
	t.Helper()
	var processID int
	waitUntil(t, func() bool {
		content, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		processID, err = strconv.Atoi(strings.TrimSpace(string(content)))
		return err == nil && processID > 0
	})
	return processID
}

// TestHardKillAtRealHandshakePoints kills uio at the points of the tool start handshake. A command must not run before the go signal, a supervisor must stop its group when its parent dies, and the next invocation must recover to a finished run.
func TestHardKillAtRealHandshakePoints(t *testing.T) {
	for _, testCase := range []struct{ name, point, prefix string }{
		{"after_tool_started", "after_tool_started", ""},
		{"mid_tool", "mid_tool", ""},
		// A command that ignores SIGTERM must still be stopped by the forced kill that follows.
		{"ignore_term", "mid_tool", "trap '' TERM; "},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := setup(t)
			shellPID, childPID := filepath.Join(fixture.workingDirectory, "shell.pid"), filepath.Join(fixture.workingDirectory, "child.pid")
			fakeProvider := newRecorder(t, fmt.Sprintf("%secho $$ > %s; sleep 30 & echo $! > %s; wait", testCase.prefix, shellQuote(shellPID), shellQuote(childPID)))
			fakeProvider.configure(fixture, "")
			ready := filepath.Join(filepath.Dir(fixture.dataDirectory), "pause")
			command := fixture.real("--trust", "hello")
			command.Env = append(command.Env, "UIO_TEST_PAUSE="+testCase.point, "UIO_TEST_READY="+ready)
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, func() bool { _, err := os.Stat(ready); return err == nil })
			var supervisor int
			if err := fixture.database().QueryRow(`SELECT supervisor_pid FROM tool_processes`).Scan(&supervisor); err != nil {
				t.Fatal(err)
			}
			var pids []int
			if testCase.point == "mid_tool" {
				pids = []int{readPID(t, shellPID), readPID(t, childPID)}
			}
			// Cleanup may race a process that has already exited.
			_ = command.Process.Kill()
			// These processes are deliberately stopped; their exit errors are expected.
			_ = command.Wait()
			// The supervisor notices its parent's death through the liveness pipe and stops its group.
			for _, processID := range append(pids, supervisor) {
				awaitStopped(t, processID)
			}
			if testCase.point == "after_tool_started" {
				if _, err := os.Stat(shellPID); !os.IsNotExist(err) {
					t.Fatal("command ran before the go signal", err)
				}
			}
			fixture.runReal(0, "continue after kill")
			var count int
			if err := fixture.database().QueryRow(`SELECT count(*) FROM runs WHERE finished_at_ms IS NULL`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count != 0 {
				t.Fatal("recovery unfinished")
			}
		})
	}
}

// TestSupervisorKillBlocksUnverifiableSurvivors protects against double execution. When the supervisor is killed and survivors cannot be verified, the next run is refused, and it works again after manual cleanup.
func TestSupervisorKillBlocksUnverifiableSurvivors(t *testing.T) {
	fixture := setup(t)
	started := filepath.Join(fixture.workingDirectory, "started")
	fakeProvider := newRecorder(t, "touch started && sleep 30")
	fakeProvider.configure(fixture, "")
	ready := filepath.Join(filepath.Dir(fixture.dataDirectory), "pause")
	command := fixture.real("--trust", "hello")
	command.Env = append(command.Env, "UIO_TEST_PAUSE=mid_tool", "UIO_TEST_READY="+ready)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { _, err := os.Stat(ready); return err == nil })
	// Wait until the sandboxed shell is running so killing the supervisor always leaves a live survivor in the process group.
	waitUntil(t, func() bool { _, err := os.Stat(started); return err == nil })
	database := fixture.database()
	var processID, group int
	if err := database.QueryRow(`SELECT supervisor_pid,pgid FROM tool_processes`).Scan(&processID, &group); err != nil {
		t.Fatal(err)
	}
	if processID <= 1 {
		t.Fatal(processID)
	}
	if err := syscall.Kill(processID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	// Cleanup may race a process that has already exited.
	_ = command.Process.Kill()
	// These processes are deliberately stopped; their exit errors are expected.
	_ = command.Wait()
	// The group may already be gone when test cleanup runs.
	defer func() { _ = syscall.Kill(-group, syscall.SIGKILL) }()
	_, stderr := fixture.runReal(1, "continue after supervisor loss")
	if !strings.Contains(stderr, "unverifiable") {
		t.Fatal(stderr)
	}
	var finished int
	if err := database.QueryRow(`SELECT count(*) FROM events WHERE kind='run_finished'`).Scan(&finished); err != nil {
		t.Fatal(err)
	}
	if finished != 0 {
		t.Fatal("unverifiable run finalized")
	}
	if err := syscall.Kill(-group, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	// The group leader is the tool that the killed supervisor started, and its process id is the group id; recovery only proceeds once it is gone.
	awaitStopped(t, group)
	fixture.runReal(0, "continue after manual cleanup")
}

// TestTerminalAndModelOutputBounds protects output limits. The terminal and the model each get bounded output, and the model excerpt keeps the start and the end, where failure causes usually appear, while the stored output keeps the larger capture.
func TestTerminalAndModelOutputBounds(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "read value; printf 'HEAD'; printf '%05000d' 0; printf 'TAIL'; printf '\\n%s' \"$PAGER:$GIT_TERMINAL_PROMPT:$CLICOLOR\"")
	fixture.limits = "tool_output_store_bytes=1024"
	fakeProvider.configure(fixture, "[tools]\noutput_tokens = 100\n")
	fixture.runReal(0, "--trust", "hello")
	var payload string
	if err := fixture.database().QueryRow(`SELECT payload_json FROM events WHERE kind='tool_result'`).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var result struct{ Result core.Result }
	if err := json.Unmarshal([]byte(payload), &result); err != nil {
		t.Fatal(err)
	}
	// Each output follows its label line; the configured limit bounds the output, not the label.
	label, stored, _ := strings.Cut(result.Result.Output, "\n")
	if !strings.HasPrefix(label, "$ read value; ") || !strings.HasSuffix(label, ")") || !strings.HasPrefix(stored, "HEAD") || !strings.Contains(stored, "TAIL") || !strings.Contains(stored, "cat:0:0") || len(stored) <= 256 {
		t.Fatal(result.Result)
	}
	// The model excerpt keeps the start and the end, where failure causes usually appear, while the stored output keeps the larger capture for history.
	_, model, _ := strings.Cut(result.Result.ModelOutput, "\n")
	model = strings.TrimSuffix(model, "\n")
	if tokens.Count(tokens.Generic, model) > 100 || !strings.HasPrefix(model, "HEAD") || !strings.HasSuffix(model, "TAIL\ncat:0:0") || !strings.Contains(model, " omitted, about ") {
		t.Fatal(model)
	}
	fakeProvider.mutex.Lock()
	content := fakeProvider.requests[1]
	fakeProvider.mutex.Unlock()
	if bytes.Contains(content, []byte(strings.Repeat("0", 400))) || !bytes.Contains(content, []byte("cat:0:0")) {
		t.Fatal("model saw full capture or lost the tail")
	}
}

// TestContextLimitAndBareStickyModel protects model choice and limits. A bare model name and its effort stay for later prompts without a new epoch, an unsupported effort is refused with exit code 2, and a model with a tiny context window finishes with the context_limit status.
func TestContextLimitAndBareStickyModel(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--tools=off", "--model", "gpt-6-sol", "--effort", "high", "first")
	fixture.runReal(0, "--tools=off", "second")
	var epochs int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM projection_epochs`).Scan(&epochs); err != nil {
		t.Fatal(err)
	}
	if epochs != 1 {
		t.Fatal(epochs)
	}
	fixture.runReal(2, "--effort", "minimal", "third")
	fakeProvider.configure(fixture, "[models.\"recorder/tiny\"]\ncontext_window = 128\nmax_output_tokens = 64\nefforts = [\"high\"]\n")
	fixture.runReal(4, "--tools=off", "--model", "tiny", "hello")
	var kind string
	if err := fixture.database().QueryRow(`SELECT json_extract(payload_json,'$.cause') FROM events WHERE kind='run_finished' ORDER BY id DESC LIMIT 1`).Scan(&kind); err != nil {
		t.Fatal(err)
	}
	if kind != "limit.context" {
		t.Fatal(kind)
	}
}

// TestHardKillDuringRealHeavyOutput kills uio while a tool floods its output. The next invocation must still recover.
func TestHardKillDuringRealHeavyOutput(t *testing.T) {
	fixture := setup(t)
	shellPID := filepath.Join(fixture.workingDirectory, "shell.pid")
	// The shell writes its process id only after a first burst of output, so a readable id means the flood is under way.
	fakeProvider := newRecorder(t, "i=0; while [ $i -lt 1000 ]; do printf '0123456789'; printf '0123456789' >&2; i=$((i+1)); done; echo $$ > "+shellQuote(shellPID)+"; while :; do printf '0123456789'; printf '0123456789' >&2; done")
	fakeProvider.configure(fixture, "")
	ready := filepath.Join(filepath.Dir(fixture.dataDirectory), "pause")
	command := fixture.real("--trust", "hello")
	command.Env = append(command.Env, "UIO_TEST_PAUSE=mid_tool", "UIO_TEST_READY="+ready)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { _, err := os.Stat(ready); return err == nil })
	processID := readPID(t, shellPID)
	// Cleanup may race a process that has already exited.
	_ = command.Process.Kill()
	// These processes are deliberately stopped; their exit errors are expected.
	_ = command.Wait()
	awaitStopped(t, processID)
	fixture.runReal(0, "continue after flood interruption")
}

// A fork that continues without tools sends its parent's request prefix under the parent's cache key, followed by the revoked notice.
func TestForkWithoutToolsKeepsParentPrefix(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "first")
	fixture.runReal(0, "fork", "no-tools-branch")
	fixture.runReal(0, "--tools=off", "in fork")
	fakeProvider.mutex.Lock()
	requests := append([][]byte(nil), fakeProvider.requests...)
	fakeProvider.mutex.Unlock()
	if len(requests) != 2 {
		t.Fatal(len(requests))
	}
	assertPrefix(t, requests[0], requests[1])
	var parent, fork map[string]json.RawMessage
	if json.Unmarshal(requests[0], &parent) != nil || json.Unmarshal(requests[1], &fork) != nil {
		t.Fatal("invalid request JSON")
	}
	if !bytes.Equal(parent["tools"], fork["tools"]) || !bytes.Equal(parent["prompt_cache_key"], fork["prompt_cache_key"]) {
		t.Fatal("fork changed tools or cache key")
	}
	items := requestItems(t, requests[1])
	if !bytes.Contains(items[len(items)-1], []byte("Tool access has been revoked.")) {
		t.Fatal(string(items[len(items)-1]))
	}
}
