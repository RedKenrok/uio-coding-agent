package projection

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// lateNote renders a late_results notice after a segment of role previous, as the store does when it appends one.
func lateNote(t *testing.T, protocol core.Protocol, previous core.SegmentRole, media []core.Media) core.Segment {
	t.Helper()
	notice := core.LateResultsNotice([]core.ToolResultEvent{{ProviderID: "call", Result: core.Result{Status: core.ToolCompleted, Output: "late", Media: media}}})
	payload, err := textutil.EncodeJSON(notice)
	if err != nil {
		t.Fatal(err)
	}
	role, rendered, err := For(protocol).Following(previous).Event(core.EventNotice, payload)
	if err != nil {
		t.Fatal(err)
	}
	return core.Segment{Role: role, JSON: rendered}
}

// toolResultSegment renders the tool result of call "call" with output "own".
func toolResultSegment(t *testing.T, protocol core.Protocol) core.Segment {
	t.Helper()
	payload, err := textutil.EncodeJSON(core.ToolResultEvent{ProviderID: "call", Result: core.Result{Status: core.ToolCompleted, Output: "own"}})
	if err != nil {
		t.Fatal(err)
	}
	role, rendered, err := For(protocol).Event(core.EventToolResult, payload)
	if err != nil {
		t.Fatal(err)
	}
	return core.Segment{Role: role, JSON: rendered}
}

// TestLateNoteFoldsIntoToolResult protects the prefix cache of local servers: a late note sent together with the tool result it follows ends that tool result instead of following it as a user message, which many chat templates read as the start of a new task.
func TestLateNoteFoldsIntoToolResult(t *testing.T) {
	expected := map[core.Protocol]string{
		core.ProtocolChat:      `[{"content":"own\n\nResults of commands that were still running when call call returned:\nlate","role":"tool","tool_call_id":"call"}]`,
		core.ProtocolResponses: `[{"call_id":"call","output":"own\n\nResults of commands that were still running when call call returned:\nlate","type":"function_call_output"}]`,
		core.ProtocolAnthropic: `[{"content":[{"content":[{"text":"own","type":"text"},{"text":"Results of commands that were still running when call call returned:\nlate","type":"text"}],"is_error":false,"tool_use_id":"call","type":"tool_result"}],"role":"user"}]`,
		core.ProtocolGemini:    `[{"parts":[{"functionResponse":{"id":"call","name":"bash","response":{"output":"own\n\nResults of commands that were still running when call call returned:\nlate"}}}],"role":"user"}]`,
	}
	for protocol, want := range expected {
		note := lateNote(t, protocol, core.SegmentToolResults, nil)
		if note.Role != core.SegmentToolNote {
			t.Fatalf("%s: %s", protocol, note.Role)
		}
		folded, err := For(protocol).FoldNotes([]core.Segment{toolResultSegment(t, protocol), note})
		if err != nil || len(folded) != 1 || folded[0].Role != core.SegmentToolResults || string(folded[0].JSON) != want {
			t.Errorf("%s: %v %+v", protocol, err, folded)
		}
	}
}

// TestLateNoteOutsideToolResults protects that command output never reaches the model as the user's words: a note after an assistant answer, whose tool result an earlier request already sent, and a Chat note with files, which a tool message cannot hold, become a call that uio adds and its tool result. A tool note without tool results before it is sent as the user message its bytes are, and a Responses note with files still folds.
func TestLateNoteOutsideToolResults(t *testing.T) {
	for _, protocol := range []core.Protocol{core.ProtocolChat, core.ProtocolResponses, core.ProtocolAnthropic, core.ProtocolGemini} {
		note := lateNote(t, protocol, core.SegmentAssistant, nil)
		if note.Role != core.SegmentToolResults || !strings.Contains(string(note.JSON), "uio_late_") || outputInUserText(t, note.JSON) {
			t.Errorf("%s: a note after an answer must become a call and its result: %s %s", protocol, note.Role, note.JSON)
		}
		again := lateNote(t, protocol, core.SegmentAssistant, nil)
		if string(again.JSON) != string(note.JSON) {
			t.Errorf("%s: the added call must render the same bytes every time", protocol)
		}
		folded := lateNote(t, protocol, core.SegmentToolResults, nil)
		alone, err := For(protocol).FoldNotes([]core.Segment{folded})
		if err != nil || len(alone) != 1 || string(alone[0].JSON) != string(folded.JSON) {
			t.Errorf("%s: %v %+v", protocol, err, alone)
		}
	}
	image := []core.Media{{MediaType: "image/png", Hash: "hash", Width: 1, Height: 1}}
	if note := lateNote(t, core.ProtocolChat, core.SegmentToolResults, image); note.Role != core.SegmentToolResults || outputInUserText(t, note.JSON) || !strings.Contains(string(note.JSON), "image_url") {
		t.Errorf("a Chat note with files must become a call that keeps the files: %s %s", note.Role, note.JSON)
	}
	if note := lateNote(t, core.ProtocolResponses, core.SegmentToolResults, image); note.Role != core.SegmentToolNote {
		t.Errorf("a Responses note with files became %s", note.Role)
	}
}

// outputInUserText reports whether the late output is in the text of a user message other than an Anthropic tool result, where it would read as the user's own words.
func outputInUserText(t *testing.T, rendered []byte) bool {
	t.Helper()
	var items []map[string]any
	if err := json.Unmarshal(rendered, &items); err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item["role"] != "user" {
			continue
		}
		if text, ok := item["content"].(string); ok && strings.Contains(text, "still running") {
			return true
		}
		parts, _ := item["content"].([]any)
		for _, part := range parts {
			if block, ok := part.(map[string]any); ok && block["type"] == "text" && strings.Contains(block["text"].(string), "still running") {
				return true
			}
		}
	}
	return false
}

// TestResponseLoopNoticeFolds protects the place of the notice about a repeating response: after tool results, or after a note that itself follows them, it ends the last tool result together with that note. Anywhere else it is the user message it renders as, without a call that uio adds, because it holds no command output.
func TestResponseLoopNoticeFolds(t *testing.T) {
	payload, err := textutil.EncodeJSON(core.ResponseLoopNotice())
	if err != nil {
		t.Fatal(err)
	}
	for _, protocol := range []core.Protocol{core.ProtocolChat, core.ProtocolResponses, core.ProtocolAnthropic, core.ProtocolGemini} {
		render := func(previous core.SegmentRole) core.Segment {
			role, rendered, err := For(protocol).Following(previous).Event(core.EventNotice, payload)
			if err != nil {
				t.Fatal(err)
			}
			return core.Segment{Role: role, JSON: rendered}
		}
		for _, previous := range []core.SegmentRole{core.SegmentUser, core.SegmentAssistant, core.SegmentNotice} {
			if alone := render(previous); alone.Role != core.SegmentNotice || strings.Contains(string(alone.JSON), "uio_late_") || !strings.Contains(string(alone.JSON), `"role":"user"`) {
				t.Errorf("%s after %s: %s %s", protocol, previous, alone.Role, alone.JSON)
			}
		}
		results := toolResultSegment(t, protocol)
		stored := string(results.JSON)
		late, loop := lateNote(t, protocol, core.SegmentToolResults, nil), render(core.SegmentToolNote)
		for name, segments := range map[string][]core.Segment{
			"results":     {results, render(core.SegmentToolResults)},
			"late first":  {results, late, loop},
			"late second": {results, render(core.SegmentToolResults), lateNote(t, protocol, core.SegmentToolNote, nil)},
		} {
			folded, err := For(protocol).FoldNotes(segments)
			if err != nil || len(folded) != 1 || folded[0].Role != core.SegmentToolResults || !strings.Contains(string(folded[0].JSON), "repeated itself") || !strings.Contains(string(folded[0].JSON), "own") {
				t.Errorf("%s %s: %v %+v", protocol, name, err, folded)
			}
			if len(segments) == 3 && !strings.Contains(string(folded[0].JSON), "late") {
				t.Errorf("%s %s lost the late result: %s", protocol, name, folded[0].JSON)
			}
		}
		if string(results.JSON) != stored {
			t.Errorf("%s: folding changed the stored segment", protocol)
		}
	}
}
