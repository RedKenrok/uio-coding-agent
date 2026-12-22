package transport

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// TestEncodeMatchesDecodedItems protects the prompt cache: the spliced body must be byte for byte what encoding the decoded items gives, for content the encoder could rewrite (HTML characters, line separators, escapes, unicode), around empty segments, and when a schema repeats the field name so the request falls back to decoding.
func TestEncodeMatchesDecodedItems(t *testing.T) {
	stored := func(items ...any) json.RawMessage {
		encoded, err := textutil.EncodeJSON(items)
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	segments := []core.Segment{
		{Role: core.SegmentSystem, JSON: json.RawMessage(`"system"`)},
		{Role: core.SegmentTools, JSON: json.RawMessage(`[{"name":"bash"}]`)},
		{Role: core.SegmentUser, JSON: stored(map[string]any{"role": "user", "content": "<b>&amp;</b> \u2028 \"quoted\" \\ caf\u00e9 \U0001F600"})},
		{Role: core.SegmentNotice, JSON: json.RawMessage(`[]`)},
		{Role: core.SegmentAssistant, JSON: stored(map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "a"}}}, map[string]any{"role": "user", "content": "b"})},
	}
	for _, schema := range []any{nil, map[string]any{"properties": map[string]any{"messages": []any{}}}} {
		parts, err := Split(segments)
		if err != nil {
			t.Fatal(err)
		}
		parts.Items.Prepend(json.RawMessage(`{"role":"system","content":"s"}`))
		request := func() map[string]any {
			fields := map[string]any{"model": "m", "max_tokens": 10, "tools": parts.Tools}
			if schema != nil {
				fields["response_format"] = schema
			}
			return fields
		}
		spliced, err := Encode(request(), "messages", parts.Items)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := parts.Items.decoded()
		if err != nil {
			t.Fatal(err)
		}
		expected := request()
		expected["messages"] = decoded
		want, err := textutil.EncodeJSON(expected)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(spliced, want) || len(decoded) != 4 {
			t.Fatalf("schema %v:\n got %s\nwant %s", schema, spliced, want)
		}
	}
}

// TestReplaceFirstKeepsOtherItems protects the Anthropic cache marker: changing the first item leaves every other item's bytes as they were.
func TestReplaceFirstKeepsOtherItems(t *testing.T) {
	parts, err := Split([]core.Segment{{Role: core.SegmentAssistant, JSON: json.RawMessage(`[{"n":1},{"n":2}]`)}, {Role: core.SegmentAssistant, JSON: json.RawMessage(`[{"n":3}]`)}})
	if err != nil {
		t.Fatal(err)
	}
	if err = parts.Items.ReplaceFirst(func(json.RawMessage) (json.RawMessage, error) { return json.RawMessage(`{"n":0}`), nil }); err != nil {
		t.Fatal(err)
	}
	body, err := Encode(map[string]any{}, "messages", parts.Items)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != `{"messages":[{"n":0},{"n":2},{"n":3}]}` {
		t.Fatalf("got %s", body)
	}
}
