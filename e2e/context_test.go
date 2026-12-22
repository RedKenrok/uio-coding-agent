package e2e

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// contextJSON is the part of the context report that the tests read.
type contextJSON struct {
	Conversation string `json:"conversation_id"`
	Model        string `json:"model"`
	Window       *int64 `json:"context_window"`
	Input        int64  `json:"estimated_input_tokens"`
	Available    *int64 `json:"available_tokens"`
	Files        []string
	Instructions []string
	Breakdown    []struct {
		Source string `json:"source"`
		Tokens int64  `json:"estimated_tokens"`
	}
	Attachments []struct {
		Name   string `json:"name"`
		Kind   string `json:"kind"`
		Tokens int64  `json:"estimated_tokens"`
	}
	Sources []struct {
		Kind, Name, State string
	} `json:"instruction_sources"`
}

// readContext runs uio status with --json and decodes its embedded context report.
func readContext(t *testing.T, fixture *testFixture, arguments ...string) contextJSON {
	t.Helper()
	// The report never calls a provider, so the fake model of the plain runner does not matter.
	output, _ := fixture.run(0, append([]string{"status", "--json"}, arguments...)...)
	var envelope struct {
		Conversation struct {
			Context *contextJSON `json:"context"`
		} `json:"conversation"`
	}
	if err := json.Unmarshal([]byte(output), &envelope); err != nil || envelope.Conversation.Context == nil {
		t.Fatal(output, err)
	}
	result := *envelope.Conversation.Context
	var sum int64
	for _, part := range result.Breakdown {
		sum += part.Tokens
	}
	// Each segment counts once and the adjustment row closes the gap, so the rows always add up to the estimate.
	if sum != result.Input || result.Input <= 0 {
		t.Fatalf("the breakdown adds up to %d, the estimate is %d: %s", sum, result.Input, output)
	}
	return result
}

// tokensOf returns the estimated tokens of one source of the breakdown.
func tokensOf(result contextJSON, source string) int64 {
	for _, part := range result.Breakdown {
		if part.Source == source {
			return part.Tokens
		}
	}
	return -1
}

// storageState counts the rows of every table, so a test can show that an inspection wrote nothing. Row counts are used rather than file times, because SQLite updates its shared-memory index even for readers.
func storageState(t *testing.T, fixture *testFixture) map[string]int {
	t.Helper()
	rows, err := fixture.database().Query(`SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err = rows.Close(); err != nil {
		t.Fatal(err)
	}
	state := map[string]int{}
	for _, table := range tables {
		state[table] = rowsOf(fixture, `SELECT count(*) FROM "`+table+`"`)
	}
	return state
}

// TestContextReportsTheNextRequest checks the report for people: it refuses without a conversation, splits the estimate by source, lists attachments with their type and the instruction sources with listed and requested skills, follows a model switch, keeps working when the project folder is gone, and neither writes nor calls the provider.
func TestContextReportsTheNextRequest(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fakeProvider.configure(fixture, "image_input = \"supported\"\n[models.\"recorder/small\"]\ncontext_window = 200000\nmax_output_tokens = 8000\nimage_input = \"supported\"\n")
	stdout, _ := fixture.runReal(0, "status", "--files")
	if !strings.Contains(stdout, "No conversation") {
		t.Fatal(stdout)
	}
	if _, err := os.Stat(fixture.dataDirectory); err == nil {
		t.Fatal("status must not create storage")
	}
	writeProject(t, fixture, map[string]string{"note.txt": "a note worth reading\n", "AGENTS.md": "project rules\n"})
	skill := filepath.Join(fixture.workingDirectory, ".agents", "skills", "notes")
	if err := os.MkdirAll(skill, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("---\nname: notes\ndescription: Write release notes.\n---\nSteps.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "shot.png"), markedPNG(t, "CONTEXT-PICTURE"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.runReal(0, "--trust", "--name", "inspected", "-f", "note.txt", "-f", "shot.png", "first question")
	fixture.runReal(0, "-c", "inspected", "/skill:notes write them")

	fakeProvider.mutex.Lock()
	requests := len(fakeProvider.requests)
	fakeProvider.mutex.Unlock()
	state := storageState(t, fixture)
	result := readContext(t, fixture, "-c", "inspected", "--files", "--instructions")
	// The default limits.max_context_tokens caps the model's larger window, and the report shows the window the loop uses.
	if result.Model != "recorder/gpt-6-sol" || result.Window == nil || *result.Window != 272000 || result.Available == nil {
		t.Fatalf("%+v %d", result, *result.Window)
	}
	for _, source := range []string{"harness", "project_context", "conversation", "attachments"} {
		if tokensOf(result, source) <= 0 {
			t.Errorf("%s must have tokens: %+v", source, result.Breakdown)
		}
	}
	if !slices.Equal(result.Files, []string{"note.txt", "shot.png"}) {
		t.Fatal(result.Files)
	}
	kinds := map[string]string{}
	for _, attachment := range result.Attachments {
		kinds[attachment.Name] = attachment.Kind
		if attachment.Tokens <= 0 {
			t.Errorf("%s must have an estimate", attachment.Name)
		}
	}
	if kinds["note.txt"] != "text" || kinds["shot.png"] != "image" {
		t.Fatal(kinds)
	}
	if !slices.Equal(result.Instructions, []string{"AGENTS.md", "skill:notes"}) {
		t.Fatal(result.Instructions)
	}
	var sources []string
	for _, source := range result.Sources {
		sources = append(sources, source.Kind+":"+source.Name+":"+source.State)
	}
	if !slices.Equal(sources, []string{"instructions:AGENTS.md:", "skill:notes:listed", "skill:notes:requested"}) {
		t.Fatal(sources)
	}
	text, _ := fixture.runReal(0, "status", "-c", "inspected", "--files")
	for _, want := range []string{"estimated input", "project context", "attachments", "attachment shot.png (image"} {
		if !strings.Contains(text, want) {
			t.Errorf("the text report must contain %q: %s", want, text)
		}
	}
	fakeProvider.mutex.Lock()
	after := len(fakeProvider.requests)
	fakeProvider.mutex.Unlock()
	if after != requests {
		t.Fatal("context must not call the provider")
	}
	if !maps.Equal(storageState(t, fixture), state) {
		t.Fatal("context must not write to storage")
	}

	// The window follows the model of the latest prompt.
	fixture.runReal(0, "-c", "inspected", "--model", "recorder/small", "smaller model")
	switched := readContext(t, fixture, "-c", "inspected")
	if switched.Model != "recorder/small" || switched.Window == nil || *switched.Window != 200000 {
		t.Fatalf("%+v", switched)
	}

	// The report reads stored data only, so it still works when the project folder is gone.
	moved := filepath.Join(filepath.Dir(fixture.workingDirectory), "elsewhere")
	if err := os.Rename(fixture.workingDirectory, moved); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = filepath.Dir(moved)
	if gone := readContext(t, fixture, "-c", "inspected"); gone.Input != switched.Input {
		t.Fatal("a missing project must not change the report", gone.Input, switched.Input)
	}
}

// TestContextAfterForkAndCompaction checks that a fork reports the history it inherits, that compaction moves the history into the summaries row, and that compacting the fork leaves the parent's report unchanged.
func TestContextAfterForkAndCompaction(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "--name", "original", "a question about the parser")
	fixture.run(0, "-c", "original", "a second question about the lexer")
	original := readContext(t, fixture, "-c", "original")
	fixture.run(0, "fork", "copy", "-c", "original")
	inherited := readContext(t, fixture)
	if inherited.Conversation == original.Conversation {
		t.Fatal("the shell must use the fork")
	}
	// The fork has not sent a request yet, so its estimate starts from bytes, while the parent's starts from the provider's report; the history by source is the same.
	for _, source := range []string{"harness", "project_context", "conversation"} {
		if tokensOf(inherited, source) != tokensOf(original, source) {
			t.Fatalf("a fork must report the history it inherits: %+v %+v", inherited.Breakdown, original.Breakdown)
		}
	}
	if tokensOf(original, "summaries") != 0 {
		t.Fatal(original.Breakdown)
	}
	fixture.run(0, "compact")
	compacted := readContext(t, fixture)
	if tokensOf(compacted, "summaries") <= 0 {
		t.Fatal(compacted.Breakdown)
	}
	if again := readContext(t, fixture, "-c", "original"); again.Input != original.Input {
		t.Fatal("compacting the fork must not change the parent", again.Input, original.Input)
	}
}
