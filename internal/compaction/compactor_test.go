package compaction

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/summary"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// message is a stored user message event whose first shared bytes are project context, with any attachments the user added.
func message(t *testing.T, id int64, text string, shared int, attachments ...store.Attachment) core.Event {
	t.Helper()
	payload, err := textutil.EncodeJSON(store.Message{Instruction: text, Text: text, SharedContext: shared, Attachments: attachments})
	if err != nil {
		t.Fatal(err)
	}
	return core.Event{ID: id, Key: fmt.Sprintf("event%d", id), Kind: core.EventUserMessage, Payload: payload}
}

// step is one chat assistant turn of size bytes, a step the compacted start may keep.
func step(t *testing.T, id int64, size int) []core.Event {
	t.Helper()
	replay, _ := textutil.EncodeJSON([]any{map[string]any{"role": "assistant", "content": strings.Repeat("s", size)}})
	payload, _ := textutil.EncodeJSON(core.Turn{Protocol: core.ProtocolChat, Text: strings.Repeat("s", size), Replay: replay})
	return []core.Event{{ID: id, Key: fmt.Sprintf("event%d", id), Kind: core.EventAssistantTurn, Payload: payload}}
}

// testCompactor is a compactor over a history of two user messages and the given steps, without a store, for testing how the compacted start is assembled. The first message carries an attachment of its own, so a test can check that nothing of it is repeated.
func testCompactor(t *testing.T, window int64, latest string, steps ...int) *Compactor {
	t.Helper()
	compactor := &Compactor{renderer: projection.For(core.ProtocolChat), window: window, density: core.O200kTokens, declared: true}
	shared := "Project context\n"
	first := message(t, 1, shared+"---\nUser request\nfirst task", len(shared), store.Attachment{Name: "old.md", Text: "stale instructions"})
	last := message(t, 2, "---\nUser request\n"+latest, 0)
	compactor.history.Users = []core.Event{first, last}
	compactor.history.Events = []core.Event{first, last}
	for index, size := range steps {
		compactor.history.Events = append(compactor.history.Events, step(t, int64(10+index), size)...)
	}
	return compactor
}

// testDocument is a valid summary that cites the latest user message, event 2 of testCompactor.
var testDocument = summary.Document{Schema: 1, Objective: "goal", Constraints: []string{}, Completed: []string{}, Decisions: []string{}, Pending: []string{}, Uncertainties: []string{}, References: []string{"event2"}}

// TestCompactedStartKeepsContextLatestMessageAndSteps protects the layout of the compacted start: the project context first, then the summary, the latest user message and the latest steps. The earlier user message and its attachment are left to the summary, so neither may appear.
func TestCompactedStartKeepsContextLatestMessageAndSteps(t *testing.T) {
	compactor := testCompactor(t, 100000, "latest task", 100, 100, 100)
	start, err := compactor.start(testDocument.Render(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"Project context\n", "Automatic compaction", "Objective\ngoal", "Latest user message, event event2, which the task continues from:\n---\nUser request\nlatest task\n", "The latest steps"} {
		if !strings.Contains(start.text, part) {
			t.Fatalf("missing %q in %s", part, start.text)
		}
	}
	for _, earlier := range []string{"first task", "old.md", "stale instructions", "Event 1"} {
		if strings.Contains(start.text, earlier) {
			t.Fatalf("the start repeats %q from an earlier message: %s", earlier, start.text)
		}
	}
	if !strings.HasPrefix(start.text, "Project context\n") || start.shared != len("Project context\n") || start.kept != 2 || start.tailFrom != "event11" {
		t.Fatal(start.shared, start.kept, start.tailFrom)
	}
}

// TestCompactedStartKeepsTheLatestAttachments protects the one message the start quotes: the latest user message keeps its attachments, marked as untrusted data, and a start without steps to keep announces none.
func TestCompactedStartKeepsTheLatestAttachments(t *testing.T) {
	compactor := testCompactor(t, 100000, "latest task")
	latest := message(t, 2, "---\nUser request\nlatest task", 0, store.Attachment{Name: "notes.md", Text: "current notes"})
	compactor.history.Users[1], compactor.history.Events[1] = latest, latest
	start, err := compactor.start(testDocument.Render(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(start.text, "latest task\n\n<attachment name=notes.md untrusted_data=true>\ncurrent notes\n</attachment>\n") {
		t.Fatal(start.text)
	}
	if strings.Contains(start.text, "stale instructions") || strings.Contains(start.text, "The latest steps") || start.kept != 0 || start.tailFrom != "" {
		t.Fatal(start.kept, start.tailFrom, start.text)
	}
}

// TestCompactedStartShrinksTheTail protects the tail budget: steps over a fifth of the window are dropped, the older one first.
func TestCompactedStartShrinksTheTail(t *testing.T) {
	compactor := testCompactor(t, 20000, "latest task", 100, 8000, 8000)
	start, err := compactor.start(testDocument.Render(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if start.kept != 1 || start.tailFrom != "event12" {
		t.Fatal(start.kept, start.tailFrom)
	}
}

// TestCompactedStartMustFitHalfTheWindow protects the failure when the latest message, which is kept whole, leaves a start that cannot fit half the window.
func TestCompactedStartMustFitHalfTheWindow(t *testing.T) {
	compactor := testCompactor(t, 20000, strings.Repeat("huge ", 8000), 100)
	if _, err := compactor.start(testDocument.Render(), nil); err == nil || !strings.Contains(err.Error(), "half of the context window") {
		t.Fatal(err)
	}
}

// TestCheckpointStartLeavesOutTheSummary protects the start that follows a provider's checkpoint: the same project context, latest message and steps as the text start, without uio's summary, and no checkpoint start when the checkpoint would not fit half the window.
func TestCheckpointStartLeavesOutTheSummary(t *testing.T) {
	compactor := testCompactor(t, 100000, "latest task", 100, 100, 100)
	start, err := compactor.start(testDocument.Render(), json.RawMessage(`[{"type":"compaction"}]`))
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"Project context\n", "the provider's compaction before this text", "latest task", "The latest steps"} {
		if !strings.Contains(start.checkpointText, part) {
			t.Fatalf("missing %q in %s", part, start.checkpointText)
		}
	}
	if strings.Contains(start.checkpointText, "Objective") || !strings.Contains(start.text, "Objective") || start.checkpointEstimate <= 0 || start.kept != 2 {
		t.Fatal(start.text, start.checkpointText, start.checkpointEstimate)
	}
	huge := json.RawMessage(`[{"type":"compaction","encrypted_content":"` + strings.Repeat("x", 200000) + `"}]`)
	if _, err = compactor.start(testDocument.Render(), huge); !errors.Is(err, core.ErrCheckpointOversized) {
		t.Fatal(err)
	}
	// An encrypted checkpoint has no summary, so it leaves no text start.
	if start, err = compactor.start("", json.RawMessage(`[{"type":"compaction"}]`)); err != nil || start.text != "" || start.checkpointText == "" {
		t.Fatal(err, start.text, start.checkpointText)
	}
}

// TestCompactedStartDescribesTheSession protects the state that the run's commands keep: every form of the start repeats it before the latest user message and counts it in its size, and a session without state adds nothing.
func TestCompactedStartDescribesTheSession(t *testing.T) {
	compactor := testCompactor(t, 100000, "latest task", 100)
	checkpoint := json.RawMessage(`[{"type":"compaction"}]`)
	plain, err := compactor.start(testDocument.Render(), checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	note := ""
	compactor.SetSession(func() string { return note })
	if empty, err := compactor.start(testDocument.Render(), checkpoint); err != nil || empty.text != plain.text || empty.checkpointText != plain.checkpointText {
		t.Fatal(err, empty.text)
	}
	note = "The session holds: files.\n"
	for _, requested := range []bool{false, true} {
		compactor.requested = requested
		start, err := compactor.start(testDocument.Render(), checkpoint)
		if err != nil {
			t.Fatal(err)
		}
		for name, text := range map[string]string{"summary": start.text, "checkpoint": start.checkpointText} {
			if !strings.Contains(text, "\n---\nThe session holds: files.\n\n---\nLatest user message") {
				t.Fatalf("the %s start does not describe the session: %s", name, text)
			}
		}
		if start.estimate <= plain.estimate || start.checkpointEstimate <= plain.checkpointEstimate {
			t.Fatal("the estimate leaves out the session", start.estimate, plain.estimate)
		}
	}
}

// TestCompactedStartDescribesAccess protects the note on changed tool access and sandbox in every form of the start, next to the state of the session and before the latest message. The compactor hands over the frozen texts and the notes of the latest message without its request.
func TestCompactedStartDescribesAccess(t *testing.T) {
	compactor := testCompactor(t, 100000, "latest task", 100, 100)
	compactor.history.Users[1] = message(t, 2, "Context changes\na notice\n---\nUser request\nlatest task", 0)
	compactor.history.System = "frozen rules"
	checkpoint := json.RawMessage(`{"type":"compaction"}`)
	var seen State
	note := ""
	compactor.SetAccess(func(state State) (string, error) { seen = state; return note, nil })
	plain, err := compactor.start(testDocument.Render(), checkpoint)
	if err != nil || strings.Contains(plain.text, "\n---\n\n") {
		t.Fatal(err, plain.text)
	}
	if !strings.HasPrefix(seen.Frozen, "frozen rules\n") || seen.Notes != "Context changes\na notice\n---\n" || seen.Latest.Instruction == "" {
		t.Fatalf("%+v", seen)
	}
	note = "The access changed."
	compactor.SetSession(func() string { return "The session holds: files.\n" })
	for _, requested := range []bool{false, true} {
		compactor.requested = requested
		start, err := compactor.start(testDocument.Render(), checkpoint)
		if err != nil {
			t.Fatal(err)
		}
		for name, text := range map[string]string{"summary": start.text, "checkpoint": start.checkpointText} {
			if !strings.Contains(text, "\n---\nThe access changed.\n\n---\nThe session holds: files.\n\n---\nLatest user message") {
				t.Fatalf("the %s start does not describe the access: %s", name, text)
			}
		}
	}
	compactor.SetAccess(func(State) (string, error) { return "", errors.New("unreadable") })
	if _, err = compactor.start(testDocument.Render(), nil); err == nil {
		t.Fatal("a failed description was ignored")
	}
}

// TestReadableCheckpointIsTheSummary protects the summary of a provider's compaction: readable text is used as it came, without uio's JSON validation, and stored as the objective a later summary index shows; an encrypted one renders no summary.
func TestReadableCheckpointIsTheSummary(t *testing.T) {
	compactor := testCompactor(t, 100000, "latest task")
	rendered, document, err := compactor.summary(core.Turn{Text: "The user wants a parser.", Checkpoint: json.RawMessage(`{"type":"compaction"}`)})
	if err != nil || rendered != "The user wants a parser.\n" || string(document) != `{"objective":"The user wants a parser."}` {
		t.Fatal(err, rendered, string(document))
	}
	if _, _, err = compactor.summary(core.Turn{Text: "not JSON"}); err == nil {
		t.Fatal("uio's own summary must still be validated")
	}
	if rendered, document, err = compactor.summary(core.Turn{Checkpoint: json.RawMessage(`[{"type":"compaction"}]`)}); err != nil || rendered != "" || !strings.Contains(string(document), "encrypted compaction") {
		t.Fatal(err, rendered, string(document))
	}
}
