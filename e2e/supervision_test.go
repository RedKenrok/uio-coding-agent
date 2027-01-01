package e2e

import (
	"fmt"
	"strings"
	"syscall"
	"testing"
	"time"
)

// storedResults returns the status and output of each finished command, in the order they were stored.
func storedResults(fixture *testFixture) string {
	fixture.t.Helper()
	rows, err := fixture.database().Query(`SELECT coalesce(json_extract(payload_json,'$.result.status'),'')||' '||coalesce(json_extract(payload_json,'$.result.model_output'),'') FROM events WHERE kind='tool_result' ORDER BY id`)
	if err != nil {
		fixture.t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = rows.Close() }()
	var results strings.Builder
	for rows.Next() {
		var result string
		if err = rows.Scan(&result); err != nil {
			fixture.t.Fatal(err)
		}
		results.WriteString(result + "\n")
	}
	return results.String()
}

// scriptedCommands starts a server whose first answer runs the commands and whose later answers end the run.
func scriptedCommands(t *testing.T, fixture *testFixture, settings string, commands ...string) {
	t.Helper()
	server := newChatServer(t, func(count int, _, _ string) chatReply {
		if count == 1 {
			return chatReply{commands: commands}
		}
		return chatReply{text: "done"}
	})
	server.configure(fixture, settings)
}

// TestStoppedSubagentsEndAsCancelled protects the end of subagents that are stopped from several places at once: each stores its run as cancelled by the interruption, and none keeps its place in the pool.
func TestStoppedSubagentsEndAsCancelled(t *testing.T) {
	fixture := setup(t)
	var command strings.Builder
	for _, name := range []string{"a", "b", "c", "d"} {
		fmt.Fprintf(&command, "%q --name %s 'blocked child' & ", binary, name)
	}
	fakeProvider := delegateRecorder(t, command.String()+"sleep 2")
	fakeProvider.block.Store(true)
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "parent task")
	var cancelled, others int
	if err := fixture.database().QueryRow(`SELECT coalesce(sum(status='cancelled'),0),coalesce(sum(status<>'cancelled' OR finished_at_ms IS NULL),0) FROM runs WHERE role='subagent'`).Scan(&cancelled, &others); err != nil {
		t.Fatal(err)
	}
	if cancelled != 4 || others != 0 {
		t.Fatal("cancelled and other subagents:", cancelled, others, storedResults(fixture))
	}
	assertTreeFinished(fixture)
}

// TestLateCommandKeepsItsOutputAtTheDeadline protects the output of a slow command in a list whose quick command already returned: when the run reaches its deadline, the slow one is stored with its status and output.
func TestLateCommandKeepsItsOutputAtTheDeadline(t *testing.T) {
	fixture := setup(t)
	server := newChatServer(t, func(count int, _, _ string) chatReply {
		if count == 1 {
			return chatReply{commands: []string{"echo fast", "echo partial; sleep 60"}}
		}
		// The answer comes after the deadline, so the run ends while it waits for the model.
		time.Sleep(4 * time.Second)
		return chatReply{text: "done"}
	})
	server.configure(fixture, "")
	fixture.runReal(4, "--trust", "--timeout", "8", "run both")
	if history, _ := fixture.runReal(0, "history"); !strings.Contains(history, "stopped at the run deadline") || !strings.Contains(history, "8 bytes") {
		t.Fatal(history)
	}
}

// TestWorkAfterASubagentGetsTheFullTimeout protects a command that delegates and then works on: the time of the subagent does not count against the work after it, which still stops at the timeout itself.
func TestWorkAfterASubagentGetsTheFullTimeout(t *testing.T) {
	for work, want := range map[string]string{"sleep 2; echo after-$((1+1))": "(exit 0", "sleep 20; echo after-$((1+1))": "(stopped at its timeout"} {
		t.Run(want, func(t *testing.T) {
			fixture := setup(t)
			fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --name slow 'slow child'; %s", binary, work))
			fakeProvider.childDelay = 5 * time.Second
			fakeProvider.configure(fixture, "[tools]\ntimeout_seconds = 3\n")
			fixture.runReal(0, "--trust", "parent task")
			results := storedResults(fixture)
			if !strings.Contains(results, want) || strings.Contains(results, "after-2") != (want == "(exit 0") {
				t.Fatal(results)
			}
		})
	}
}

// TestCommandSignalsItsOwnGroup protects a run without the sandbox from a script that stops its own process group: the command ends with its output and the run goes on.
func TestCommandSignalsItsOwnGroup(t *testing.T) {
	fixture := setup(t)
	scriptedCommands(t, fixture, "[sandbox]\nenabled = false\n", "trap 'kill 0' EXIT; echo hello")
	if output, _ := fixture.runReal(0, "--trust", "run it"); output != "done\n" {
		t.Fatal(output)
	}
	if results := storedResults(fixture); !strings.Contains(results, "(exit 0") || !strings.Contains(results, "\nhello") {
		t.Fatal(results)
	}
}

// TestCommandWithNULCharacter protects the run from a command that holds the character with code zero, which no program argument can hold: nothing runs and the model can correct the call.
func TestCommandWithNULCharacter(t *testing.T) {
	fixture := setup(t)
	scriptedCommands(t, fixture, "", "printf 'a"+string(rune(0))+"b'")
	fixture.runReal(0, "--trust", "run it")
	if results := storedResults(fixture); !strings.Contains(results, "not_run") || !strings.Contains(results, "NUL character") {
		t.Fatal(results)
	}
}

// TestSecondInterruptStillEndsAtOnce protects the hard stop of a person: a second SIGINT ends uio while the first is still handled.
func TestSecondInterruptStillEndsAtOnce(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, "trap '' TERM; echo started; sleep 30")
	fakeProvider.configure(fixture, "")
	command := fixture.real("--trust", "parent task")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	started := time.Now()
	_ = command.Process.Signal(syscall.SIGINT)
	time.Sleep(100 * time.Millisecond)
	_ = command.Process.Signal(syscall.SIGINT)
	// The exit status is that of an interruption, which Wait reports as an error.
	_ = command.Wait()
	if elapsed := time.Since(started); command.ProcessState.ExitCode() != 130 || elapsed > time.Second {
		t.Fatal(command.ProcessState, elapsed)
	}
}
