package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// checkSettings is a project settings file whose one check passes only when state.txt holds "fixed".
const checkSettings = "[checks]\ncommands = [\"grep -q fixed state.txt\"]\n"

// firstUserMessage returns the content of the first user message of a recorded openai-chat request, which holds the project context and the check guidance.
func firstUserMessage(t *testing.T, request string) string {
	t.Helper()
	var payload struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(request), &payload); err != nil {
		t.Fatal(err)
	}
	for _, message := range payload.Messages {
		if message.Role == "user" {
			return fmt.Sprint(message.Content)
		}
	}
	t.Fatal("no user message:", request)
	return ""
}

// TestCheckSendsFailureBack runs a prompt whose model breaks the check, gets the check's output, fixes it and ends with a passing check, all in one invocation. Only the answer after the passing check reaches stdout. A later prompt that changes no files runs no checks and keeps the request prefix, and --no-checks is announced to the model.
func TestCheckSendsFailureBack(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"state.txt": "fixed\n", ".agents/uio.toml": checkSettings})
	var sentBack string
	server := newChatServer(t, func(count int, _, last string) chatReply {
		switch count {
		case 1:
			return chatReply{text: "breaking it", commands: []string{"echo broken > state.txt"}}
		case 2:
			return chatReply{text: "done too early"}
		case 3:
			sentBack = last
			return chatReply{text: "fixing it", commands: []string{"echo fixed > state.txt"}}
		case 4:
			return chatReply{text: "fixed it"}
		}
		return chatReply{text: "nothing to change"}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	stdout, stderr := fixture.runReal(0, "--trust", "change the state")
	if stdout != "fixed it\n" {
		t.Errorf("stdout must hold only the answer after the passing check: %q", stdout)
	}
	if !strings.Contains(sentBack, `project check "grep -q fixed state.txt"`) || !strings.Contains(sentBack, "failed with exit 1") {
		t.Error("the model did not get the failed check:", sentBack)
	}
	if !strings.Contains(stderr, "check grep -q fixed state.txt failed with exit 1; the model continues\nfixing it") || !strings.Contains(stderr, "check grep -q fixed state.txt passed") {
		t.Error("stderr must show one line per check:", stderr)
	}
	history, _ := fixture.run(0, "history")
	if !strings.Contains(history, "[check: grep -q fixed state.txt failed with exit 1; the model continued]") {
		t.Error("history does not show the check:", history)
	}
	requests := server.snapshot()
	if strings.Count(requests[0], "uio runs these project checks: grep -q fixed state.txt.") != 1 || strings.Contains(firstUserMessage(t, requests[0]), "project checks") {
		t.Error("the system prompt, and not the first message, must name the checks:", requests[0])
	}

	_, stderr = fixture.runReal(0, "--trust", "look again")
	if strings.Contains(stderr, "check grep") {
		t.Error("a run that changed no files ran the checks:", stderr)
	}
	requests = server.snapshot()
	if firstUserMessage(t, requests[4]) != firstUserMessage(t, requests[0]) || strings.Contains(requests[4], "Project checks changed") {
		t.Error("the same settings changed the request:", requests[4])
	}
	fixture.runReal(0, "--trust", "--set", "checks.commands=", "once more")
	if requests = server.snapshot(); !strings.Contains(requests[5], "uio no longer runs project checks") {
		t.Error("--set checks.commands= was not announced:", requests[5])
	}
}

// TestCheckAttemptsRunOut runs a prompt whose check keeps failing: after checks.attempts answers the run stops with exit 4 and names the check.
func TestCheckAttemptsRunOut(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"state.txt": "fixed\n", ".agents/uio.toml": checkSettings + "attempts = 1\n"})
	server := newChatServer(t, func(count int, _, _ string) chatReply {
		if count == 1 {
			return chatReply{text: "breaking it", commands: []string{"echo broken > state.txt"}}
		}
		return chatReply{text: "cannot fix it"}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	stdout, stderr := fixture.runReal(7, "--trust", "--json", "change the state")
	if decoded := decodeEnvelope(t, stdout); decoded.Status != "stopped" || decoded.Cause != "check.failed" || decoded.Response != "cannot fix it" {
		t.Error("the run must stop with check.failed and the model's last answer:", stdout)
	}
	if !strings.Contains(stderr, `the check "grep -q fixed state.txt" still failed with exit 1`) {
		t.Error("the error must name the check:", stderr)
	}
	if answer, _ := fixture.run(2, "last"); answer != "" {
		t.Errorf("last returned an answer rejected by project checks: %q", answer)
	}
	if requests := len(server.snapshot()); requests != 3 {
		t.Errorf("one attempt allows 3 requests, the run sent %d", requests)
	}
}

// TestChecksAfterStepLimit runs a prompt that stops at its step limit after changing files: the checks run once as a report, the model gets no further request, and the result reaches stderr, the JSON envelope and the history. A passing check is reported the same way.
func TestChecksAfterStepLimit(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"state.txt": "fixed\n", ".agents/uio.toml": checkSettings})
	server := newChatServer(t, func(count int, _, _ string) chatReply {
		if count == 1 {
			return chatReply{text: "breaking it", commands: []string{"echo broken > state.txt"}}
		}
		return chatReply{text: "repairing it", commands: []string{"echo fixed > state.txt"}}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	stdout, stderr := fixture.runReal(4, "--trust", "--json", "--max-steps", "1", "change the state")
	var envelope struct {
		Status     string `json:"status"`
		LimitCheck *struct {
			Passed  bool   `json:"passed"`
			Command string `json:"command"`
			Outcome string `json:"outcome"`
		} `json:"limit_check"`
	}
	if err := json.Unmarshal([]byte(stdout), &envelope); err != nil || envelope.Status != "stopped" || envelope.LimitCheck == nil || envelope.LimitCheck.Passed || envelope.LimitCheck.Command != "grep -q fixed state.txt" || envelope.LimitCheck.Outcome != "failed with exit 1" {
		t.Fatal("the envelope must report the failed check after the limit:", err, stdout)
	}
	if !strings.Contains(stderr, "check grep -q fixed state.txt failed with exit 1\n") {
		t.Error("stderr must show the check without another attempt:", stderr)
	}
	if requests := len(server.snapshot()); requests != 1 {
		t.Errorf("the model must get no request after the limit, it got %d", requests)
	}
	history, _ := fixture.run(0, "history")
	if !strings.Contains(history, "[check after the limit: grep -q fixed state.txt failed with exit 1]") {
		t.Error("history does not show the check after the limit:", history)
	}

	stdout, _ = fixture.runReal(4, "--trust", "--json", "--max-steps", "1", "repair the state")
	if !strings.Contains(stdout, `"limit_check":{"passed":true}`) {
		t.Error("the envelope must report the passing check:", stdout)
	}
	if history, _ = fixture.run(0, "history"); !strings.Contains(history, "[checks after the limit: passed]") {
		t.Error("history does not show the passing check:", history)
	}
}

// TestCheckChangesAreUndone runs a formatter as a check: it changes a file after the model's answer, and uio undo puts that file back together with the model's own change.
func TestCheckChangesAreUndone(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n", ".agents/uio.toml": "[checks]\ncommands = [\"printf 'formatted\\\\n' > a.txt\"]\n"})
	server := newChatServer(t, func(count int, _, _ string) chatReply {
		if count == 1 {
			return chatReply{text: "adding a file", commands: []string{"echo new > b.txt"}}
		}
		return chatReply{text: "done"}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	fixture.runReal(0, "--trust", "add a file")
	expectFiles(t, fixture, map[string]string{"a.txt": "formatted\n", "b.txt": "new\n"})
	fixture.run(0, "undo")
	expectFiles(t, fixture, map[string]string{"a.txt": "one\n", "b.txt": ""})
}

// TestChecksAddedLaterRun protects project checks of a file created after the conversation started: they run at the next prompt once the file is trusted, and the first message of the request stays the same.
func TestChecksAddedLaterRun(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"state.txt": "start\n"})
	server := newChatServer(t, func(count int, _, _ string) chatReply {
		if count == 2 {
			return chatReply{text: "touching it", commands: []string{"echo fixed > state.txt"}}
		}
		return chatReply{text: "done"}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	fixture.runReal(0, "--trust", "look")
	if err := os.MkdirAll(filepath.Join(fixture.workingDirectory, ".agents"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, ".agents", "uio.toml"), []byte(checkSettings), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.runReal(6, "change it")
	_, stderr := fixture.runReal(0, "--trust", "change it")
	if !strings.Contains(stderr, "check grep -q fixed state.txt passed") {
		t.Error("a check added after the first message did not run:", stderr)
	}
	requests := server.snapshot()
	if firstUserMessage(t, requests[len(requests)-1]) != firstUserMessage(t, requests[0]) {
		t.Error("adopting checks changed the first message")
	}
}

// TestRedirectedAnswerWaitsForTheOutcome protects redirected output: the answer is written only once the run has delivered it, so a run cancelled after its last turn, or one whose checks still failed, leaves stdout empty while history keeps the answer.
func TestRedirectedAnswerWaitsForTheOutcome(t *testing.T) {
	fixture := setup(t)
	path := filepath.Join(filepath.Dir(fixture.dataDirectory), "ready-before-finish")
	command := fixture.command("--trust", "hello")
	command.Env = append(command.Env, "UIO_TEST_PAUSE=before_finish", "UIO_TEST_READY="+path)
	var stdout bytes.Buffer
	command.Stdout, command.Stderr = &stdout, io.Discard
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, path)
	if err := command.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	// The exit code is the cancellation's; only the output matters here.
	_ = command.Wait()
	if stdout.Len() != 0 {
		t.Fatalf("a cancelled run wrote its answer: %q", stdout.String())
	}

	checked := setup(t)
	gitProject(t, checked, map[string]string{"state.txt": "fixed\n", ".agents/uio.toml": checkSettings + "attempts = 1\n"})
	server := newChatServer(t, func(count int, _, _ string) chatReply {
		if count == 1 {
			return chatReply{text: "breaking it", commands: []string{"echo broken > state.txt"}}
		}
		return chatReply{text: "cannot fix it"}
	})
	server.configure(checked, fmt.Sprintf(localModels, 100000))
	if answer, _ := checked.runReal(7, "--trust", "change the state"); answer != "" {
		t.Fatalf("an answer whose checks still failed reached stdout: %q", answer)
	}
	if history, _ := checked.run(0, "history"); !strings.Contains(history, "cannot fix it") {
		t.Fatal("history lost the answer:", history)
	}
}

// TestUnwritableStderrKeepsTheResult protects the result when progress output fails: with stderr on a read-only descriptor, --json prints the result and --json-stream ends with run.finished, both with the run's exit code.
func TestUnwritableStderrKeepsTheResult(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "first")
	readOnly := filepath.Join(t.TempDir(), "stderr")
	if err := os.WriteFile(readOnly, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"--json", "--json-stream"} {
		stderr, err := os.Open(readOnly)
		if err != nil {
			t.Fatal(err)
		}
		command := fixture.command(mode, "-v", "hello")
		var stdout bytes.Buffer
		command.Stdout, command.Stderr = &stdout, stderr
		runErr := command.Run()
		_ = stderr.Close()
		if runErr != nil {
			t.Fatal(mode, runErr, stdout.String())
		}
		if mode == "--json" {
			if decoded := decodeEnvelope(t, stdout.String()); decoded.Status != "completed" {
				t.Fatal(stdout.String())
			}
			continue
		}
		events := parseStream(t, stdout.String())
		if last := events[len(events)-1]; last.Type != "run.finished" || *last.Code != 0 {
			t.Fatal(stdout.String())
		}
	}
}

// TestSmallContextWindowAnswers protects models with a small context window: with 8,000 tokens a short prompt is answered, because the summary reserve shrinks with the window.
func TestSmallContextWindowAnswers(t *testing.T) {
	fixture := setup(t)
	server := newChatServer(t, func(int, string, string) chatReply { return chatReply{text: "small answer"} })
	server.configure(fixture, fmt.Sprintf(localModels, 8000))
	if answer, stderr := fixture.runReal(0, "--trust", "hello"); answer != "small answer\n" {
		t.Fatal(answer, stderr)
	}
}

// TestForkNamesTheOwnerOfInheritedChanges protects the advice in a new fork: diff and undo find no file changes of the fork's own, and say which conversation owns the inherited runs and how to inspect it.
func TestForkNamesTheOwnerOfInheritedChanges(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"state.txt": "start\n"})
	fixture.run(0, "--trust", "--name", "original", "hello")
	parent := fixture.status().ID
	fixture.run(0, "fork", "copy", "-c", "original")
	for _, arguments := range [][]string{{"diff", "--all", "-c", "copy"}, {"undo", "--dry-run", "-c", "copy"}} {
		if _, stderr := fixture.run(2, arguments...); !strings.Contains(stderr, "uio diff -c "+parent) {
			t.Fatal(arguments, stderr)
		}
	}
}

// TestCheckTimeoutKeepsItsOutput protects what the model learns from a check that hangs: the check is stopped at checks.timeout_seconds, and the model reads both why it stopped and the line it printed first.
func TestCheckTimeoutKeepsItsOutput(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"state.txt": "start\n", ".agents/uio.toml": "[checks]\ncommands = [\"echo waiting-for-the-database; sleep 30\"]\ntimeout_seconds = 1\nattempts = 1\n"})
	var sentBack string
	server := newChatServer(t, func(count int, _, last string) chatReply {
		switch count {
		case 1:
			return chatReply{text: "changing it", commands: []string{"echo changed > state.txt"}}
		case 3:
			sentBack = last
		}
		return chatReply{text: "done"}
	})
	server.configure(fixture, fmt.Sprintf(localModels, 100000))
	fixture.runReal(7, "--trust", "change the state")
	if !strings.Contains(sentBack, "took longer than checks.timeout_seconds allows") || !strings.Contains(sentBack, "waiting-for-the-database") {
		t.Fatal("the model did not get the stopped check's output:", sentBack)
	}
}
