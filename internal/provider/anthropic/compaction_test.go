package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
)

// compactionStream is a streamed answer to a compaction request: the whole block in its start event, zero top-level usage and the real cost as a compaction iteration, as the compaction on demand documentation describes.
const compactionStream = `data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":0,"output_tokens":0}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"compaction","content":"The user is building a parser.","signature":"EuYB"}}

data: {"type":"ping"}

data: {"type":"content_block_stop","index":0}

data: {"type":"message_delta","delta":{"stop_reason":"compaction"},"usage":{"input_tokens":0,"output_tokens":0,"iterations":[{"type":"compaction","input_tokens":144,"output_tokens":276,"cache_read_input_tokens":1000}]}}

data: {"type":"message_stop"}

`

// replyStream is an ordinary text answer, which a compaction request must not accept as a compaction.
const replyStream = `data: {"type":"message_start","message":{"id":"msg_2","usage":{"input_tokens":5,"output_tokens":0}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}

data: {"type":"message_stop"}

`

// TestCompactionOnDemand protects the compaction request and answer: the request carries the compaction parameter and the beta header and leaves out tool_choice, the answer's block becomes the checkpoint and its summary the text, its usage comes from the iterations, and a reply without a block is no checkpoint.
func TestCompactionOnDemand(t *testing.T) {
	var bodies []map[string]json.RawMessage
	var betas []string
	answer := compactionStream
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		raw, _ := io.ReadAll(request.Body)
		var body map[string]json.RawMessage
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Error(err)
		}
		bodies, betas = append(bodies, body), append(betas, request.Header.Get("anthropic-beta"))
		writer.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(writer, answer)
	}))
	defer server.Close()
	provider := Provider{Options: transport.Options{URL: server.URL, Key: "key", Model: "claude-sonnet-5-5", MaxOutput: 8192, Tools: true}, ToolChoice: "auto"}
	segments := []core.Segment{{Role: core.SegmentSystem, JSON: json.RawMessage(`"system"`)}, {Role: core.SegmentTools, JSON: json.RawMessage(`[{"name":"bash","description":"Run","input_schema":{"type":"object"}}]`)}, {Role: core.SegmentUser, JSON: json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"Write a parser."}]}]`)}}
	turn, err := provider.Checkpoint(context.Background(), core.Request{Segments: segments})
	if err != nil {
		t.Fatal(err)
	}
	if string(bodies[0]["compaction"]) != `{"type":"summarize"}` || bodies[0]["tool_choice"] != nil || bodies[0]["tools"] == nil || betas[0] != compactionBeta {
		t.Fatal(bodies[0], betas[0])
	}
	if turn.Text != "The user is building a parser." || string(turn.Checkpoint) != `{"content":"The user is building a parser.","signature":"EuYB","type":"compaction"}` || turn.Usage.Input != 1144 || turn.Usage.Output != 276 || turn.Usage.Cached == nil || *turn.Usage.Cached != 1000 || !turn.Usage.Known() {
		t.Fatal(turn.Text, string(turn.Checkpoint), turn.Usage)
	}
	// The epoch the compaction starts opens with the block, so its requests carry the beta header; other requests do not.
	user, err := projection.For(core.ProtocolAnthropic).Checkpoint(segments[2].JSON, turn.Checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	answer = replyStream
	if _, err = provider.Next(context.Background(), core.Request{Segments: []core.Segment{segments[0], segments[1], {Role: core.SegmentUser, JSON: user}}}, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if _, err = provider.Next(context.Background(), core.Request{Segments: segments}, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if betas[1] != compactionBeta || betas[2] != "" || !strings.HasPrefix(string(bodies[1]["messages"]), `[{"role":"user","content":[{"content":"The user is building a parser."`) {
		t.Fatal(betas, string(bodies[1]["messages"]))
	}
	reply, err := provider.Checkpoint(context.Background(), core.Request{Segments: segments})
	if err != nil || reply.Checkpoint != nil || reply.Text != "Hello" {
		t.Fatal(err, reply)
	}
}

// TestCompactionAnswerNeedsOneBlock protects the validation of a compaction answer: a block without a signature is refused rather than replayed.
func TestCompactionAnswerNeedsOneBlock(t *testing.T) {
	provider := Provider{Options: transport.Options{Model: "fixture", MaxOutput: 100}}
	unsigned := strings.Replace(compactionStream, `,"signature":"EuYB"`, "", 1)
	if _, err := provider.Stream(strings.NewReader(unsigned), func(string) {}); err == nil {
		t.Fatal("unsigned compaction block accepted")
	}
}
