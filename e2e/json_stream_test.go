package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/output"
)

// streamEvent is one parsed line of --json-stream with its raw text.
type streamEvent struct {
	Version int             `json:"version"`
	Seq     int             `json:"seq"`
	Type    string          `json:"type"`
	Run     string          `json:"run_id"`
	Text    *string         `json:"text"`
	Final   bool            `json:"final"`
	Command string          `json:"command_id"`
	Status  string          `json:"status"`
	Name    string          `json:"name"`
	Code    *int            `json:"exit_code"`
	Result  json.RawMessage `json:"result"`
	raw     string
}

// parseStream parses every line on its own and checks the contract every stream keeps: version 1, sequence numbers counting from 1, one run ID once the run is known, and exactly one terminal record, which is the last line.
func parseStream(t *testing.T, output string) []streamEvent {
	t.Helper()
	var events []streamEvent
	for line := range strings.Lines(output) {
		var event streamEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil || !strings.HasSuffix(line, "\n") {
			t.Fatalf("line %d is not one JSON object: %q %v", len(events)+1, line, err)
		}
		event.raw = line
		if event.Version != 1 || event.Seq != len(events)+1 {
			t.Fatalf("bad version or sequence: %s", line)
		}
		if len(events) > 0 && events[0].Run != event.Run {
			t.Fatalf("run ID changed: %s", line)
		}
		events = append(events, event)
	}
	terminals := 0
	for _, event := range events {
		if event.Type == "run.finished" || event.Type == "error" {
			terminals++
		}
	}
	if terminals != 1 || len(events) == 0 || (events[len(events)-1].Type != "run.finished" && events[len(events)-1].Type != "error") {
		t.Fatalf("the stream must end with one terminal record:\n%s", output)
	}
	return events
}

// ofType returns the events of one type.
func ofType(events []streamEvent, kind string) []streamEvent {
	var found []streamEvent
	for _, event := range events {
		if event.Type == kind {
			found = append(found, event)
		}
	}
	return found
}

// normalizedResult decodes a run result and removes the fields that differ between two runs of the same prompt.
func normalizedResult(t *testing.T, encoded []byte) map[string]any {
	t.Helper()
	var result map[string]any
	if err := json.Unmarshal(encoded, &result); err != nil {
		t.Fatal(string(encoded), err)
	}
	for _, key := range []string{"run_id", "conversation_id", "duration_ms"} {
		delete(result, key)
	}
	return result
}

// TestJSONStreamDeliversEventsWhileTheRunWorks reads the first text delta while the fake provider still holds its response open, then checks the whole stream and that its terminal result matches what --json prints for the same prompt.
func TestJSONStreamDeliversEventsWhileTheRunWorks(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fakeProvider.answer, fakeProvider.deltas = "streamed answer", []string{"streamed "}
	fakeProvider.deltaSent, fakeProvider.complete = make(chan struct{}), make(chan struct{})
	fakeProvider.configure(fixture, "")
	command := fixture.real("--trust", "--tools=off", "--json-stream", "stream please")
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = io.Discard
	if err = command.Start(); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(stdout)
	var early strings.Builder
	for !strings.Contains(early.String(), `"type":"text.delta"`) {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal("the stream ended before the first delta:", early.String(), err)
		}
		early.WriteString(line)
	}
	select {
	case <-fakeProvider.complete:
		t.Fatal("the provider finished before the delta was read")
	default:
	}
	close(fakeProvider.complete)
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if err = command.Wait(); err != nil {
		t.Fatal(err)
	}
	events := parseStream(t, early.String()+string(rest))
	if events[0].Type != "run.started" || events[0].Run == "" {
		t.Fatal(events[0].raw)
	}
	turns := ofType(events, "turn.finished")
	if len(turns) != 1 || !turns[0].Final || turns[0].Text == nil || *turns[0].Text != "streamed answer" {
		t.Fatal(turns)
	}
	if len(ofType(events, "usage")) != 1 || len(ofType(events, "request.started")) != 1 {
		t.Fatal("missing request or usage events")
	}
	last := events[len(events)-1]
	if last.Code == nil || *last.Code != 0 {
		t.Fatal(last.raw)
	}

	fakeProvider.mutex.Lock()
	fakeProvider.deltaSent, fakeProvider.complete = nil, nil
	fakeProvider.mutex.Unlock()
	plain, _ := fixture.runReal(0, "--tools=off", "--json", "stream please")
	if got, want := normalizedResult(t, last.Result), normalizedResult(t, []byte(plain)); !reflect.DeepEqual(got, want) {
		t.Fatalf("the terminal result differs from --json:\n%v\n%v", got, want)
	}
}

// TestJSONStreamReportsCommandsAndChecks runs two commands in parallel, one of them silent, then a project check, through a reader that reads slowly. Commands are named by ID and outcome only, never by their text or output.
func TestJSONStreamReportsCommandsAndChecks(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fakeProvider.commands = []string{"echo secret-output-marker > made.txt", "true"}
	fakeProvider.configure(fixture, "[checks]\ncommands = ['test -f made.txt']\n")
	command := fixture.real("--trust", "--json-stream", "make a file")
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = io.Discard
	if err = command.Start(); err != nil {
		t.Fatal(err)
	}
	// A slow reader makes the run wait for room but loses nothing.
	var output strings.Builder
	reader := bufio.NewReader(stdout)
	for {
		line, err := reader.ReadString('\n')
		output.WriteString(line)
		if err != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err = command.Wait(); err != nil {
		t.Fatal(err, output.String())
	}
	events := parseStream(t, output.String())
	started, finished := ofType(events, "command.started"), ofType(events, "command.finished")
	if len(started) != 2 || len(finished) != 2 || started[0].Command == started[1].Command {
		t.Fatal(output.String())
	}
	for _, event := range finished {
		if event.Status != "completed" && event.Status != "exited" || event.Code == nil || *event.Code != 0 {
			t.Fatal(event.raw)
		}
	}
	checks := ofType(events, "check.finished")
	if len(checks) != 1 || checks[0].Status != "passed" {
		t.Fatal(output.String())
	}
	for _, private := range []string{"secret-output-marker", "echo secret-output-marker"} {
		if strings.Contains(output.String(), private) {
			t.Fatalf("the stream must not contain %q: %s", private, output.String())
		}
	}
}

// TestJSONStreamWithSchemaShowsOnlyTheValidatedAnswer checks that a run with --schema streams no candidate answer: the rejected prose never appears, and the terminal result holds the value.
func TestJSONStreamWithSchemaShowsOnlyTheValidatedAnswer(t *testing.T) {
	fixture := setup(t)
	output, _ := fixture.run(0, "--trust", "--tools=off", "--json-stream", "--schema", yesNoSchema, `fake:json-invalid-once {"answer":false}`)
	events := parseStream(t, output)
	if strings.Contains(output, "Here is the answer") || len(ofType(events, "text.delta")) != 0 {
		t.Fatal(output)
	}
	if len(ofType(events, "request.started")) != 2 || !strings.Contains(string(events[len(events)-1].Result), `"output":{"answer":false}`) {
		t.Fatal(output)
	}
}

// TestJSONStreamErrors checks the records of failures: a refusal before admission has no run ID, a misuse of the flags still ends the stream, and an interrupted run ends with its result.
func TestJSONStreamErrors(t *testing.T) {
	fixture := setup(t)
	for _, arguments := range [][]string{{"--json-stream", "-c", "missing", "x"}, {"--json-stream", "--json", "x"}} {
		output, _ := fixture.run(2, arguments...)
		events := parseStream(t, output)
		if len(events) != 1 || events[0].Type != "error" || events[0].Run != "" || *events[0].Code != 2 {
			t.Fatal(output)
		}
	}

	path := filepath.Join(filepath.Dir(fixture.dataDirectory), "ready-stream")
	command := fixture.command("--trust", "--json-stream", "fake:tools")
	command.Env = append(command.Env, "UIO_TEST_PAUSE=mid_stream", "UIO_TEST_READY="+path)
	var stdout bytes.Buffer
	command.Stdout, command.Stderr = &stdout, io.Discard
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, path)
	if err := command.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	var exitError *exec.ExitError
	if err := command.Wait(); !errors.As(err, &exitError) || exitError.ExitCode() != 130 {
		t.Fatal(err)
	}
	events := parseStream(t, stdout.String())
	last := events[len(events)-1]
	if last.Type != "run.finished" || *last.Code != 130 || !strings.Contains(string(last.Result), `"status":"cancelled"`) {
		t.Fatal(stdout.String())
	}
}

// TestJSONStreamClosedPipeStopsTheRun closes the reader in the middle of a run. uio must not die from SIGPIPE: it cancels the run, finalizes it, releases the lease and leaves no process running.
func TestJSONStreamClosedPipeStopsTheRun(t *testing.T) {
	fixture := setup(t)
	path := filepath.Join(filepath.Dir(fixture.dataDirectory), "ready-pipe")
	command := fixture.command("--trust", "--json-stream", "fake:tools")
	command.Env = append(command.Env, "UIO_TEST_PAUSE=after_tool_result", "UIO_TEST_READY="+path)
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = io.Discard
	if err = command.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, path)
	if err = stdout.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path+".release", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	select {
	case err = <-done:
	case <-time.After(20 * time.Second):
		_ = command.Process.Kill()
		t.Fatal("uio kept running after its reader went away")
	}
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) || exitError.ExitCode() != 130 {
		t.Fatal("a closed reader must cancel the run:", err)
	}
	assertTreeFinished(fixture)
}

// TestJSONStreamNamesSubagents checks that work a subagent does is named by its run ID and name, and that nothing the subagent printed enters the parent's stream.
func TestJSONStreamNamesSubagents(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --name helper 'child task'", binary))
	fakeProvider.mutex.Lock()
	fakeProvider.childText = "child-answer-marker"
	fakeProvider.mutex.Unlock()
	fakeProvider.configure(fixture, "")
	output, _ := fixture.runReal(0, "--trust", "--json-stream", "delegate")
	events := parseStream(t, output)
	started, finished := ofType(events, "subagent.started"), ofType(events, "subagent.finished")
	if len(started) != 1 || started[0].Name != "helper" || len(finished) != 1 || finished[0].Status != "completed" {
		t.Fatal(output)
	}
	if strings.Contains(output, "child-answer-marker") || strings.Contains(output, "child task") {
		t.Fatal("subagent output entered the stream:", output)
	}
	assertTreeFinished(fixture)
}

// TestJSONStreamEmptyInput protects the empty prompt: a stream with nothing to send ends with one error record and exit 2, without a provider call or a new conversation, whatever the input looks like. A caller that pipes or attaches empty input gets the same refusal with plain --json, while bare uio still shows the conversation, and a prompt with an empty attachment still runs.
func TestJSONStreamEmptyInput(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "hello")
	empty := filepath.Join(fixture.workingDirectory, "empty.txt")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	conversations := func() int {
		var count int
		if err := fixture.database().QueryRow("SELECT count(*) FROM conversations").Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	before := conversations()
	for _, testCase := range []struct {
		arguments []string
		stdin     io.Reader
	}{
		{[]string{"--json-stream"}, strings.NewReader("")},
		{[]string{"--json-stream", "-f", "empty.txt"}, nil},
		{[]string{"--json-stream"}, nil},
		{[]string{"--json-stream", "--new"}, nil},
		{[]string{"--json"}, strings.NewReader("")},
		{[]string{"--json", "-f", "empty.txt"}, nil},
	} {
		command := fixture.command(testCase.arguments...)
		command.Stdin = testCase.stdin
		var stdout bytes.Buffer
		command.Stdout = &stdout
		var exitError *exec.ExitError
		if err := command.Run(); !errors.As(err, &exitError) || exitError.ExitCode() != 2 {
			t.Fatal(testCase.arguments, err, stdout.String())
		}
		if testCase.arguments[0] == "--json-stream" {
			if events := parseStream(t, stdout.String()); len(events) != 1 || events[0].Type != "error" || *events[0].Code != 2 {
				t.Fatal(testCase.arguments, stdout.String())
			}
		}
	}
	if after := conversations(); after != before {
		t.Fatal("an empty prompt created a conversation", before, after)
	}
	if output, _ := fixture.run(0, "--json"); !json.Valid([]byte(output)) {
		t.Fatal("bare uio --json must still show the conversation:", output)
	}
	output, _ := fixture.run(0, "--json-stream", "-f", "empty.txt", "with an empty file")
	if events := parseStream(t, output); events[len(events)-1].Type != "run.finished" {
		t.Fatal(output)
	}
}

// TestNoStdinLeavesInputToTheCaller protects --no-stdin: a while read loop gives each line to its own prompt, under bash and zsh, and a producer that keeps its pipe open does not delay the run.
func TestNoStdinLeavesInputToTheCaller(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "first")
	for _, shell := range []string{"bash", "zsh"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			t.Log("skipping", shell, err)
			continue
		}
		command := fixture.command()
		command.Path, command.Args = path, []string{shell, "-c", "printf 'one\\ntwo\\nthree\\n' | while read line; do \"$0\" -q --no-stdin \"$line\"; done", binary}
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatal(shell, string(output), err)
		}
		if answers := strings.Count(string(output), "\n"); answers != 3 {
			t.Fatalf("%s gave %d answers instead of 3: %s", shell, answers, output)
		}
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// The writer stays open until the test ends, like a producer that has not finished.
	defer func() { _ = writer.Close() }()
	command := fixture.command("-q", "--no-stdin", "hello")
	command.Stdin = reader
	started := time.Now()
	if output, err := command.CombinedOutput(); err != nil || time.Since(started) > 10*time.Second {
		t.Fatal("uio --no-stdin waited for the open pipe:", string(output), err, time.Since(started))
	}
	_ = reader.Close()
}

// TestStalledStreamReaderCannotHoldTheRun protects --json-stream against a reader that keeps the pipe open but never reads: SIGTERM returns control within the grace period, before and after the run completes, the lease is released, and stderr names the stored outcome.
func TestStalledStreamReaderCannotHoldTheRun(t *testing.T) {
	for _, point := range []string{"before_finish", ""} {
		t.Run("pause_"+point, func(t *testing.T) {
			fixture := setup(t)
			fixture.run(0, "--trust", "first")
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reader.Close() }()
			// The pipe is filled before uio starts, so its first line already blocks. Fd puts the file in blocking mode, so it is called once, before the descriptor is made non-blocking for the fill.
			descriptor := int(writer.Fd())
			if err := unix.SetNonblock(descriptor, true); err != nil {
				t.Fatal(err)
			}
			chunk := bytes.Repeat([]byte("x"), 4096)
			for {
				if _, err := unix.Write(descriptor, chunk); err != nil {
					break
				}
			}
			if err := unix.SetNonblock(descriptor, false); err != nil {
				t.Fatal(err)
			}
			ready := filepath.Join(filepath.Dir(fixture.dataDirectory), "ready")
			command := fixture.command("--json-stream", "hello")
			if point != "" {
				command.Env = append(command.Env, "UIO_TEST_PAUSE="+point, "UIO_TEST_READY="+ready)
			}
			var stderr bytes.Buffer
			command.Stdout, command.Stderr = writer, &stderr
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			_ = writer.Close()
			if point != "" {
				waitFile(t, ready)
			} else {
				// The run completes on its own; it then waits for the reader to take the last record.
				deadline := time.Now().Add(10 * time.Second)
				for rowsOf(fixture, "SELECT count(*) FROM runs WHERE finished_at_ms IS NULL") != 0 && time.Now().Before(deadline) {
					time.Sleep(50 * time.Millisecond)
				}
			}
			signaled := time.Now()
			if err := command.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			waited := make(chan struct{})
			go func() {
				// The exit status belongs to the cancellation; the timing and the stored state are what this test checks.
				_ = command.Wait()
				close(waited)
			}()
			select {
			case <-waited:
			case <-time.After(output.StreamGrace + 5*time.Second):
				_ = command.Process.Kill()
				t.Fatal("a stalled reader kept uio alive after SIGTERM")
			}
			if elapsed := time.Since(signaled); elapsed > output.StreamGrace+3*time.Second {
				t.Fatal("too slow after SIGTERM:", elapsed)
			}
			if leases := rowsOf(fixture, "SELECT count(*) FROM leases"); leases != 0 {
				t.Fatal("the lease was not released")
			}
			var status string
			if err := fixture.database().QueryRow("SELECT status FROM runs ORDER BY rowid DESC LIMIT 1").Scan(&status); err != nil {
				t.Fatal(err)
			}
			// A process that the signal itself ended had no chance to write; otherwise stderr must name the stored outcome.
			killed := command.ProcessState.Sys().(syscall.WaitStatus).Signaled()
			if !killed && !strings.Contains(stderr.String(), "the run is "+status) {
				t.Fatalf("stderr must name the stored outcome %s: %s", status, stderr.String())
			}
		})
	}
}

// TestJSONStreamReportsSubagentsWhileTheyRun protects live subagent events: a subagent shows up in the stream while the command that started it still runs, not only once that command ends.
func TestJSONStreamReportsSubagentsWhileTheyRun(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --name helper 'child task'; sleep 3", binary))
	fakeProvider.configure(fixture, "")
	output, _ := fixture.runReal(0, "--trust", "--json-stream", "delegate")
	events := parseStream(t, output)
	started, finished := -1, -1
	for index, event := range events {
		if event.Type == "subagent.started" && started < 0 {
			started = index
		}
		if event.Type == "command.finished" && finished < 0 {
			finished = index
		}
	}
	if started < 0 || finished < 0 || started > finished {
		t.Fatal("subagent.started must come before its command ends:", output)
	}
	assertTreeFinished(fixture)
}
