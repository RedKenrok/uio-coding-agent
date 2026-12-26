package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// TestLastAnswer follows a fork after the parent moves on, even when its original files no longer exist.
func TestLastAnswer(t *testing.T) {
	fixture := setup(t)
	if output, _ := fixture.run(core.ExitUsage, "last"); output != "" {
		t.Fatal(output)
	}
	fixture.run(0, "clear")
	fixture.run(core.ExitUsage, "last")
	fixture.run(0, "name", "original")
	first, _ := fixture.run(0, "--tools=off", "# Result\n\n**Keep this**\n")
	encoded, _ := fixture.run(0, "last", "--json")
	var answer struct {
		Conversation string          `json:"conversation_id"`
		Run          string          `json:"run_id"`
		Response     string          `json:"response"`
		Output       json.RawMessage `json:"output"`
		Version      int             `json:"schema_version"`
	}
	if err := json.Unmarshal([]byte(encoded), &answer); err != nil || answer.Version != 1 || answer.Conversation != fixture.status().ID || answer.Response+"\n" != first || string(answer.Output) != "null" || answer.Run == "" {
		t.Fatal(encoded, err)
	}
	fixture.run(0, "fork", "copy")
	second, _ := fixture.run(0, "-c", "original", "--tools=off", "second")
	var newer string
	encoded, _ = fixture.run(0, "last", "-c", "original", "--json")
	if err := member(encoded, "run_id", &newer); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(fixture.workingDirectory, fixture.workingDirectory+"-moved"); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = filepath.Dir(fixture.workingDirectory)
	if output, _ := fixture.run(0, "last", "-c", "original"); output != second {
		t.Fatal(output)
	}
	if output, warning := fixture.run(0, "last"); output != first || warning != "" {
		t.Fatal(output, warning)
	}
	fixture.run(core.ExitUsage, "last", "--run", newer)
	fixture.run(core.ExitUsage, "last", "--run", answer.Run[:5])
	if output, _ := fixture.run(0, "last", "-c", "original", "--run", store.ShortPrefix(answer.Run, newer)); output != first {
		t.Fatal(output)
	}
}

// TestLastStructuredAnswer keeps rejected candidates out of pipelines and warns about a later failed attempt.
func TestLastStructuredAnswer(t *testing.T) {
	fixture := setup(t)
	accepted, _ := fixture.run(0, "--tools=off", "--schema", yesNoSchema, `fake:json-invalid-once { "answer": true }`)
	encoded, _ := fixture.run(0, "last", "--json")
	var value json.RawMessage
	if err := member(encoded, "output", &value); err != nil || string(value)+"\n" != accepted {
		t.Fatal(encoded, err)
	}
	failed, _ := fixture.run(core.ExitUnaccepted, "--json", "--tools=off", "--schema", yesNoSchema, "fake:json-invalid")
	var run string
	if err := member(failed, "run_id", &run); err != nil {
		t.Fatal(err)
	}
	if output, warning := fixture.run(0, "last"); output != accepted || !strings.Contains(warning, "newer prompt") {
		t.Fatal(output, warning)
	}
	if output, _ := fixture.run(core.ExitUsage, "last", "--run", run); output != "" {
		t.Fatal(output)
	}
}

// TestLastDuringRun rejects even a fully written assistant turn until the run commits its successful outcome.
func TestLastDuringRun(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "first")
	answer, _ := fixture.run(0, "fake:tools")
	fixture.run(0, "compact")
	if output, warning := fixture.run(0, "last"); output != answer || warning != "" {
		t.Fatal(output, warning)
	}
	command, _ := paused(fixture, "before_finish", "not finished")
	if output, warning := fixture.run(0, "last"); output != answer || !strings.Contains(warning, "newer prompt") {
		t.Fatal(output, warning)
	}
	if err := command.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err == nil || command.ProcessState.ExitCode() != 130 {
		t.Fatal(err)
	}
	if output, warning := fixture.run(0, "last"); output != answer || !strings.Contains(warning, "newer prompt") {
		t.Fatal(output, warning)
	}
}
