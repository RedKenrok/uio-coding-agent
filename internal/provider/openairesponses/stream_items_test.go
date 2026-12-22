package openairesponses

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// itemStream encodes events as a server-sent event stream.
func itemStream(t *testing.T, events ...map[string]any) string {
	t.Helper()
	var builder strings.Builder
	for _, event := range events {
		encoded, err := textutil.EncodeJSON(event)
		if err != nil {
			t.Fatal(err)
		}
		builder.WriteString("data: ")
		builder.Write(encoded)
		builder.WriteString("\n\n")
	}
	return builder.String()
}

// emptyEnvelope is a completed event whose response has no output items, as subscription responses can send. The envelope is a sanitized manual subscription capture; the individual done items in these tests are synthetic.
func emptyEnvelope(t *testing.T) map[string]any {
	t.Helper()
	content, err := os.ReadFile("../../../testdata/openai-responses/subscription-completed-empty-output.json")
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{"type": "response.completed", "response": json.RawMessage(content)}
}

// TestStreamItemsWithEmptyCompletedEnvelope protects the recovery of output from done items when the completed envelope is empty: items are ordered by output index whatever order they arrive in, the replay is exactly those items, the envelope is rebuilt with them, and a replay that differs from the envelope is refused.
func TestStreamItemsWithEmptyCompletedEnvelope(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		items []json.RawMessage
		text  string
		calls int
	}{
		{"text", []json.RawMessage{json.RawMessage(`{"type":"message","content":[{"type":"output_text","text":"hello <>&"}]}`)}, "hello <>&", 0},
		{"refusal", []json.RawMessage{json.RawMessage(`{"type":"message","content":[{"type":"refusal","refusal":"declined"}]}`)}, "declined", 0},
		{"reasoning-and-calls", []json.RawMessage{json.RawMessage(`{"type":"reasoning","encrypted_content":"opaque","summary":[]}`), json.RawMessage(`{"type":"function_call","call_id":"first","namespace":"functions","name":"bash","arguments":"{\"command\":\"pwd\"}"}`), json.RawMessage(`{"type":"function_call","call_id":"second","namespace":"functions","name":"bash","arguments":"{\"command\":\"ls\"}"}`)}, "", 2},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			var events []map[string]any
			// Transport arrival order must not change the provider's output-index order.
			for index := len(testCase.items) - 1; index >= 0; index-- {
				events = append(events, map[string]any{"type": "response.output_item.done", "output_index": index, "item": testCase.items[index]})
			}
			events = append(events, emptyEnvelope(t))
			provider := Provider{Options: transport.Options{Model: "gpt-6-sol"}, Subscription: true}
			turn, err := provider.Stream(strings.NewReader(itemStream(t, events...)), func(string) {})
			if err != nil || turn.Text != testCase.text || len(turn.Calls) != testCase.calls {
				t.Fatal("lost completed stream items", turn.Text, turn.Calls, err)
			}
			want, err := textutil.EncodeJSON(testCase.items)
			if err != nil || !bytes.Equal(turn.Replay, want) {
				t.Fatal("streamed replay changed", err)
			}
			if bytes.Contains(turn.Raw, []byte(`"output":[]`)) {
				t.Fatal("the envelope was not rebuilt with the streamed items")
			}
			if err = projection.For(core.ProtocolResponses).Validate(turn); err != nil {
				t.Fatal(err)
			}
			bad := turn
			bad.Raw = json.RawMessage(`{"status":"completed","output":[]}`)
			if projection.For(core.ProtocolResponses).Validate(bad) == nil {
				t.Fatal("unverifiable replay was accepted")
			}
		})
	}
}

// TestStreamItemsRequireOverallCompletion protects that done items of a response that never completed (cut off, failed or incomplete) produce no executable output.
func TestStreamItemsRequireOverallCompletion(t *testing.T) {
	done := map[string]any{"type": "response.output_item.done", "output_index": 0, "item": json.RawMessage(`{"type":"function_call","call_id":"first","name":"bash","arguments":"{\"command\":\"pwd\"}"}`)}
	for _, ending := range []map[string]any{nil, {"type": "response.failed"}, {"type": "response.incomplete"}} {
		events := []map[string]any{done}
		if ending != nil {
			events = append(events, ending)
		}
		provider := Provider{}
		turn, err := provider.Stream(strings.NewReader(itemStream(t, events...)), func(string) {})
		if err == nil || len(turn.Calls) != 0 || len(turn.Replay) != 0 {
			t.Fatal("incomplete stream produced executable output", err)
		}
	}
}

// TestStreamItemIndicesAndMissingOutput protects the refusal of empty output and of absurd or duplicate output indexes.
func TestStreamItemIndicesAndMissingOutput(t *testing.T) {
	item := json.RawMessage(`{"type":"message","content":[{"type":"output_text","text":"hello"}]}`)
	for _, events := range [][]map[string]any{
		{emptyEnvelope(t)},
		{{"type": "response.output_item.done", "output_index": 2147483647, "item": item}, emptyEnvelope(t)},
		{{"type": "response.output_item.done", "output_index": 0, "item": item}, {"type": "response.output_item.done", "output_index": 0, "item": item}, emptyEnvelope(t)},
	} {
		provider := Provider{}
		turn, err := provider.Stream(strings.NewReader(itemStream(t, events...)), func(string) {})
		if err == nil || len(turn.Calls) != 0 {
			t.Fatal("invalid completed output accepted", err)
		}
	}
}
