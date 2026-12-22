package openairesponses

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
)

// TestCompactionTrigger protects the checkpoint request: a compaction_trigger item follows the history as the last input item, an answer with one compaction item becomes the checkpoint, replayed first in front of the next message, and an answer with a message is no checkpoint.
func TestCompactionTrigger(t *testing.T) {
	var inputs []json.RawMessage
	output := `[{"type":"compaction","id":"cmp_1","encrypted_content":"opaque"}]`
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		raw, _ := io.ReadAll(request.Body)
		var body struct{ Input json.RawMessage }
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Error(err)
		}
		inputs = append(inputs, body.Input)
		writer.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(writer, itemStream(t, map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp_1", "status": "completed", "output": json.RawMessage(output), "usage": map[string]any{"input_tokens": 1000, "output_tokens": 50, "input_tokens_details": map[string]any{"cached_tokens": 900}}}}))
	}))
	defer server.Close()
	provider := Provider{Options: transport.Options{URL: server.URL, Key: "key", Model: "gpt-6-sol", MaxOutput: 8192}}
	segments := []core.Segment{{Role: core.SegmentSystem, JSON: json.RawMessage(`"system"`)}, {Role: core.SegmentUser, JSON: json.RawMessage(`[{"role":"user","content":"Write a parser."}]`)}}
	turn, err := provider.Checkpoint(context.Background(), core.Request{Segments: segments})
	if err != nil {
		t.Fatal(err)
	}
	if string(inputs[0]) != `[{"role":"user","content":"Write a parser."},{"type":"compaction_trigger"}]` || string(turn.Checkpoint) != output || turn.Text != "" || turn.Usage.Input != 1000 {
		t.Fatal(string(inputs[0]), string(turn.Checkpoint), turn)
	}
	start, err := projection.For(core.ProtocolResponses).Checkpoint(json.RawMessage(`[{"role":"user","content":"start"}]`), turn.Checkpoint)
	if err != nil || string(start) != `[{"type":"compaction","id":"cmp_1","encrypted_content":"opaque"},{"role":"user","content":"start"}]` {
		t.Fatal(err, string(start))
	}
	output = `[{"type":"message","content":[{"type":"output_text","text":"Hello"}]}]`
	reply, err := provider.Checkpoint(context.Background(), core.Request{Segments: segments})
	if err != nil || reply.Checkpoint != nil {
		t.Fatal(err, string(reply.Checkpoint))
	}
}
