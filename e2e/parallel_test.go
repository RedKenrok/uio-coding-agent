package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// requestText returns the recorded requests as text, in order.
func (recorder *recorder) requestText() []string {
	recorder.mutex.Lock()
	defer recorder.mutex.Unlock()
	var texts []string
	for _, content := range recorder.requests {
		texts = append(texts, string(content))
	}
	return texts
}

// The second command finishes first. With the 5-second early-results grace window, a slow command next to a fast command still returns early once the grace window expires and delivers the slow command's result later, while eight quick commands return together in a single call.
func TestCommandListDeliveryModes(t *testing.T) {
	t.Run("eight quick commands return in one call", func(t *testing.T) {
		fixture := setup(t)
		fakeProvider := newRecorder(t, "")
		fakeProvider.commands = []string{"echo c1", "echo c2", "echo c3", "echo c4", "echo c5", "echo c6", "echo c7", "echo c8"}
		fakeProvider.configure(fixture, "")
		output, _ := fixture.runReal(0, "--trust", "hello")
		if output != "final <>&\n" {
			t.Fatal(output)
		}
		requests := fakeProvider.requestText()
		if len(requests) != 2 || strings.Contains(requests[1], "Still running") {
			t.Fatalf("expected 8 quick commands to return in one call (2 requests), got %d requests", len(requests))
		}
	})

	t.Run("slow command next to quick returns early after grace window", func(t *testing.T) {
		slow, fast := "sleep 6; echo SLOW | tr A-Z a-z", "echo FAST | tr A-Z a-z"
		fixture := setup(t)
		fakeProvider := newRecorder(t, "")
		fakeProvider.commands = []string{slow, fast}
		fakeProvider.configure(fixture, "")
		output, progress := fixture.runReal(0, "--trust", "hello")
		if output != "final <>&\n" {
			t.Fatal(output)
		}
		requests := fakeProvider.requestText()
		fastLabel, slowLabel := `[2/2] `+fast+` (exit 0, `, `[1/2] `+slow+` (exit 0, `
		if !strings.Contains(requests[0], `"maxItems":8`) || !strings.Contains(requests[1], fastLabel) || !strings.Contains(requests[1], `fast`) {
			t.Fatal(requests[1])
		}
		if len(requests) != 3 || strings.Contains(requests[1], slowLabel) || !strings.Contains(requests[1], "Still running") || !strings.Contains(requests[2], `"call_id":"uio_late_`) || !strings.Contains(requests[2], "Results of commands that were still running when call wire-call returned:") || !strings.Contains(requests[2], slowLabel) {
			t.Fatal(requests)
		}
		order := []string{"> [1/2] sleep 6", "> [2/2] echo FAST", "< [2/2] exit 0", "< [1/2] exit 0"}
		at := 0
		for _, line := range order {
			i := strings.Index(progress[at:], line)
			if i < 0 {
				t.Fatalf("%q missing or out of order in %s", line, progress)
			}
			at += i
		}
	})
}

// A list longer than tools.max_parallel_commands runs nothing; the model learns why. The conversation's tool schema declares the limit of its first message.
func TestCommandListLimit(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fakeProvider.commands = []string{"touch one", "touch two", "touch three"}
	fakeProvider.configure(fixture, "[tools]\nmax_parallel_commands = 2\n")
	fixture.runReal(0, "--trust", "hello")
	requests := fakeProvider.requestText()
	if len(requests) != 2 || !strings.Contains(requests[0], `"maxItems":2`) || !strings.Contains(requests[1], "Refused: 3 commands exceed tools.max_parallel_commands (2).") {
		t.Fatal(requests)
	}
	for _, name := range []string{"one", "two", "three"} {
		if _, err := os.Stat(filepath.Join(fixture.workingDirectory, name)); !os.IsNotExist(err) {
			t.Fatal("a refused command ran", name, err)
		}
	}
	var started int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM events WHERE kind='tool_started'`).Scan(&started); err != nil || started != 0 {
		t.Fatal(started, err)
	}
}

// A hard kill while one command of a list has exited and two still run leaves each command's own record. Recovery stops the survivors and gives the model the exited command's output and an unknown outcome for the others in a note after the result that listed them as running.
func TestHardKillWithMixedCommands(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fakeProvider.commands = []string{"echo done", "sleep 30", "sleep 31"}
	fakeProvider.configure(fixture, "")
	command := fixture.real("--trust", "hello")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	database := fixture.database()
	var supervisors []int
	waitUntilFor(t, 20*time.Second, func() bool {
		var exited, running int
		if database.QueryRow(`SELECT count(*) FROM tool_processes WHERE state='exited'`).Scan(&exited) != nil || database.QueryRow(`SELECT count(*) FROM tool_processes WHERE state='authorized'`).Scan(&running) != nil {
			return false
		}
		// Early results return the call after the 5-second grace window, and the model's answer then waits for the commands that still run.
		return exited == 1 && running == 2 && len(fakeProvider.requestText()) == 2
	})
	rows, err := database.Query(`SELECT supervisor_pid FROM tool_processes WHERE state='authorized'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var processID int
		if err = rows.Scan(&processID); err != nil {
			t.Fatal(err)
		}
		supervisors = append(supervisors, processID)
	}
	_ = rows.Close()
	// Cleanup may race a process that has already exited.
	_ = command.Process.Kill()
	// These processes are deliberately stopped; their exit errors are expected.
	_ = command.Wait()
	for _, processID := range supervisors {
		awaitStopped(t, processID)
	}
	fixture.runReal(0, "continue after kill")
	var result, note string
	if err := database.QueryRow(`SELECT payload_json FROM events WHERE kind='tool_result'`).Scan(&result); err != nil {
		t.Fatal(err)
	}
	var payload core.ToolResultEvent
	if err := json.Unmarshal([]byte(result), &payload); err != nil {
		t.Fatal(err)
	}
	unknown := "[2/3] sleep 30 (interrupted, outcome unknown)"
	if !strings.HasPrefix(payload.Result.ModelOutput, "$ [1/3] echo done (exit 0, ") {
		t.Fatal(payload.Result.ModelOutput)
	}
	if err := database.QueryRow(`SELECT payload_json FROM events WHERE kind='notice' AND json_extract(payload_json,'$.reason')='late_results'`).Scan(&note); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload.Result.ModelOutput, "Still running") || !strings.Contains(note, unknown) || !strings.Contains(note, "[3/3] sleep 31 (interrupted, outcome unknown)") {
		t.Fatal(payload.Result.ModelOutput, note)
	}
}
