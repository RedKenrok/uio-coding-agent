package openaichat

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
)

// gemini is the adapter as the shipped gemini provider configures it.
func gemini() Provider {
	return Provider{Options: transport.Options{Model: "gemini-3.1-flash-lite", MaxOutput: 100, Tools: true}, ReplayFields: []string{"extra_content"}, DocumentPart: "image_url", GeminiUsage: true}
}

// TestCapturedGemini protects the parsing of recorded Gemini streams: calls without an index become separate calls, a stop finish completes a turn with calls, the thought signatures are replayed where they arrived (on the call and on the message) and sent back unchanged, and the thinking that completion_tokens leaves out is billed as output.
func TestCapturedGemini(t *testing.T) {
	provider := gemini()
	content, err := os.ReadFile("../../../testdata/openai-chat/captured-gemini/01.sse")
	if err != nil {
		t.Fatal(err)
	}
	turn, err := provider.Stream(bytes.NewReader(content), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if len(turn.Calls) != 2 || string(turn.Calls[0].Arguments) != `{"path":"a.txt"}` || string(turn.Calls[1].Arguments) != `{"path":"b.txt"}` {
		t.Fatal(turn.Calls)
	}
	if err = projection.For(turn.Protocol).Validate(turn); err != nil {
		t.Fatal(err)
	}
	var replay []struct {
		ToolCalls []struct {
			ExtraContent json.RawMessage `json:"extra_content"`
		} `json:"tool_calls"`
	}
	if err = json.Unmarshal(turn.Replay, &replay); err != nil || !bytes.Contains(replay[0].ToolCalls[0].ExtraContent, []byte("thought_signature")) || replay[0].ToolCalls[1].ExtraContent != nil {
		t.Fatal("call signature not replayed", string(turn.Replay))
	}
	// The last usage chunk reports 72 prompt, 32 completion and 233 total tokens, so 129 thinking tokens are billed as output too, and the missing cache count means nothing was read.
	if turn.Usage.Input != 72 || turn.Usage.Output != 161 || turn.Usage.Reasoning == nil || *turn.Usage.Reasoning != 129 || turn.Usage.Cached == nil || *turn.Usage.Cached != 0 {
		t.Fatalf("%+v", turn.Usage)
	}
	// Another server's usage is read as reported: its total may hold other counts, and a missing cache count is unknown.
	other := provider
	other.GeminiUsage = false
	if plain, err := other.Stream(bytes.NewReader(content), func(string) {}); err != nil || plain.Usage.Output != 32 || plain.Usage.Reasoning != nil || plain.Usage.Cached != nil {
		t.Fatalf("%+v %v", plain.Usage, err)
	}
	for chunk := 1; chunk <= 64; chunk++ {
		split, err := provider.Stream(fragmented{bytes.NewReader(content), chunk}, func(string) {})
		if err != nil || !bytes.Equal(split.Replay, turn.Replay) {
			t.Fatal("captured split", chunk, err)
		}
	}
	body, err := provider.Request(core.Request{Segments: []core.Segment{{Role: core.SegmentUser, JSON: json.RawMessage(`[{"role":"user","content":"read"}]`)}, {Role: core.SegmentAssistant, JSON: turn.Replay}}})
	if err != nil || !bytes.Contains(body, replay[0].ToolCalls[0].ExtraContent) || bytes.Contains(body, signatureFallback) {
		t.Fatal("signature not sent back unchanged", err)
	}

	content, err = os.ReadFile("../../../testdata/openai-chat/captured-gemini/02.sse")
	if err != nil {
		t.Fatal(err)
	}
	if turn, err = provider.Stream(bytes.NewReader(content), func(string) {}); err != nil {
		t.Fatal(err)
	}
	if turn.Text != "Rivers flow endlessly toward the sea." || !bytes.Contains(turn.Replay, []byte(`"extra_content":{"google":{"thought_signature":"`)) {
		t.Fatal("message signature not replayed", string(turn.Replay))
	}
}

// TestGeminiRequestShapes protects the changes a Gemini request needs over the stored history: calls without a signature, such as those of another model, get Google's documented fallback signature on the first call only, and a PDF file part becomes an image part with the same media reference. Another endpoint gets the history unchanged.
func TestGeminiRequestShapes(t *testing.T) {
	segments := []core.Segment{
		{Role: core.SegmentUser, JSON: json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"read"},{"type":"file","file":{"filename":"a.pdf","file_data":"uio-media:x:1"}}]}]`)},
		{Role: core.SegmentAssistant, JSON: json.RawMessage(`[{"role":"assistant","content":"","tool_calls":[{"id":"1","type":"function","function":{"name":"bash","arguments":"{}"}},{"id":"2","type":"function","function":{"name":"bash","arguments":"{}"}}]}]`)},
	}
	provider := gemini()
	body, err := provider.Request(core.Request{Segments: segments})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(body), string(signatureFallback)) != 1 || !strings.Contains(string(body), `{"image_url":{"url":"uio-media:x:1"},"type":"image_url"}`) || strings.Contains(string(body), `"file_data"`) {
		t.Fatal(string(body))
	}
	plain := Provider{Options: transport.Options{Model: "model", MaxOutput: 100}}
	if body, err = plain.Request(core.Request{Segments: segments}); err != nil || strings.Contains(string(body), "extra_content") || !strings.Contains(string(body), `"file_data":"uio-media:x:1"`) {
		t.Fatal(string(body), err)
	}
}
