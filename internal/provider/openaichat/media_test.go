package openaichat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
)

// TestMediaAfterToolMessages protects the order Chat Completions requires: every tool message of a turn first, then the user messages that carry the images and PDFs of its calls. A turn without them keeps its segments untouched.
func TestMediaAfterToolMessages(t *testing.T) {
	segments := []core.Segment{
		{Role: core.SegmentAssistant, JSON: json.RawMessage(`[{"role":"assistant"}]`)},
		{Role: core.SegmentToolResults, JSON: json.RawMessage(`[{"role":"tool","tool_call_id":"a"},{"role":"user","content":[{"image_url":{"url":"uio-media:x"}}]}]`)},
		{Role: core.SegmentToolResults, JSON: json.RawMessage(`[{"role":"tool","tool_call_id":"b"}]`)},
		{Role: core.SegmentNotice, JSON: json.RawMessage(`[{"role":"user","content":"note"}]`)},
		{Role: core.SegmentToolResults, JSON: json.RawMessage(`[{"role":"tool","tool_call_id":"c"}]`)},
	}
	arranged, err := mediaAfterToolMessages(segments)
	if err != nil || len(arranged) != 4 {
		t.Fatal(arranged, err)
	}
	if string(arranged[1].JSON) != `[{"role":"tool","tool_call_id":"a"},{"role":"tool","tool_call_id":"b"},{"role":"user","content":[{"image_url":{"url":"uio-media:x"}}]}]` {
		t.Fatal(string(arranged[1].JSON))
	}
	if string(arranged[3].JSON) != string(segments[4].JSON) || string(arranged[2].JSON) != string(segments[3].JSON) {
		t.Fatal(arranged)
	}
}

// TestOpenRouterNativeDocuments protects the native PDF engine on OpenRouter: a request that sends a PDF names it, so OpenRouter never parses the document with a paid engine, and a request without a PDF or for another endpoint names no plugin.
func TestOpenRouterNativeDocuments(t *testing.T) {
	document := []core.Segment{{Role: core.SegmentUser, JSON: json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"read"},{"type":"file","file":{"filename":"a.pdf","file_data":"uio-media:x:1"}}]}]`)}}
	text := []core.Segment{{Role: core.SegmentUser, JSON: json.RawMessage(`[{"role":"user","content":"read"}]`)}}
	for _, testCase := range []struct {
		effortParameter string
		segments        []core.Segment
		plugin          bool
	}{{"openrouter", document, true}, {"openrouter", text, false}, {"", document, false}} {
		provider := Provider{Options: transport.Options{Model: "vendor/model", MaxOutput: 100}, EffortParameter: testCase.effortParameter}
		body, err := provider.Request(core.Request{Segments: testCase.segments})
		if err != nil || strings.Contains(string(body), `"plugins":[{"id":"file-parser","pdf":{"engine":"native"}}]`) != testCase.plugin {
			t.Errorf("%+v: %s %v", testCase, body, err)
		}
	}
}
