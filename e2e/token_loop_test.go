package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// loopedText is what a scripted response repeats before the server stops it.
const loopedText = "round and round and round"

// loopNotice is the start of the message that tells the model its response was discarded.
const loopNotice = "Your previous response was stopped because it repeated itself."

// The replies a loopServer can script. loopReply is stopped by the loop detector after visible text, silentLoopReply before any text, toolReply calls Bash and answerReply ends the run.
const (
	loopReply       = "loop"
	silentLoopReply = "silent-loop"
	toolReply       = "tool"
	answerReply     = "answer"
)

// loopServer is a scripted server that speaks one protocol and reports token loops as oiu does. Every response costs 10 input and 50 output tokens.
type loopServer struct {
	mutex    sync.Mutex
	requests []string
}

// newLoopServer starts a server that answers with the replies in order and points the fixture at it. A request after the last reply fails the test.
func newLoopServer(t *testing.T, fixture *testFixture, protocol core.Protocol, replies ...string) *loopServer {
	t.Helper()
	recorded := &loopServer{}
	server := httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		content, _ := io.ReadAll(request.Body)
		crossProcessBoundary()
		recorded.mutex.Lock()
		recorded.requests = append(recorded.requests, string(content))
		count := len(recorded.requests)
		recorded.mutex.Unlock()
		if count > len(replies) {
			t.Errorf("unexpected request %d", count)
			responseWriter.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, event := range loopEvents(protocol, replies[count-1], count) {
			encoded, _ := textutil.EncodeJSON(event)
			_, _ = fmt.Fprintf(responseWriter, "data: %s\n\n", encoded)
		}
		if protocol == core.ProtocolChat {
			_, _ = io.WriteString(responseWriter, "data: [DONE]\n\n")
		}
	}))
	t.Cleanup(server.Close)
	writeConfig(fixture, fmt.Sprintf("model = \"local/model\"\n[providers.local]\nprotocol = %q\nbase_url = %q\napi_key_env = \"UIO_RECORDER_KEY\"\n[models.\"local/model\"]\ncontext_window = 100000\nmax_output_tokens = 1000\nefforts = []\n", protocol, server.URL+"/v1"))
	return recorded
}

// snapshot returns the request bodies received so far.
func (server *loopServer) snapshot() []string {
	server.mutex.Lock()
	defer server.mutex.Unlock()
	return append([]string(nil), server.requests...)
}

// loopEvents renders one scripted reply as the stream events of the protocol.
func loopEvents(protocol core.Protocol, reply string, count int) []any {
	type object = map[string]any
	text := map[string]string{loopReply: loopedText, answerReply: "done"}[reply]
	looped := reply == loopReply || reply == silentLoopReply
	arguments := `{"commands":["echo own-output; touch changed"],"timeout_seconds":null}`
	callID := fmt.Sprintf("call-%d", count)
	var events []any
	switch protocol {
	case core.ProtocolChat:
		choice := object{"index": 0, "delta": object{}, "finish_reason": "stop"}
		if text != "" {
			events = append(events, object{"id": "a", "choices": []any{object{"index": 0, "delta": object{"content": text}}}})
		}
		if reply == toolReply {
			events = append(events, object{"id": "a", "choices": []any{object{"index": 0, "delta": object{"tool_calls": []any{object{"index": 0, "id": callID, "type": "function", "function": object{"name": "bash", "arguments": arguments}}}}}}})
			choice["finish_reason"] = "tool_calls"
		}
		if looped {
			choice["finish_reason"], choice["oiu_stop_detail"] = "length", "loop"
		}
		return append(events, object{"id": "a", "choices": []any{choice}}, object{"id": "a", "choices": []any{}, "usage": object{"prompt_tokens": 10, "completion_tokens": 50}})
	case core.ProtocolResponses:
		usage := object{"input_tokens": 10, "output_tokens": 50}
		if text != "" {
			events = append(events, object{"type": "response.output_text.delta", "delta": text})
		}
		if looped {
			return append(events, object{"type": "response.incomplete", "response": object{"incomplete_details": object{"reason": "max_output_tokens", "oiu_stop_detail": "loop"}, "usage": usage}})
		}
		item := object{"type": "message", "role": "assistant", "content": []any{object{"type": "output_text", "text": text}}}
		if reply == toolReply {
			item = object{"type": "function_call", "call_id": callID, "name": "bash", "arguments": arguments}
		}
		return append(events, object{"type": "response.completed", "response": object{"id": "a", "status": "completed", "output": []any{item}, "usage": usage}})
	default:
		events = append(events, object{"type": "message_start", "message": object{"id": "a", "usage": object{"input_tokens": 10, "output_tokens": 1}}})
		if text != "" {
			events = append(events, object{"type": "content_block_start", "index": 0, "content_block": object{"type": "text", "text": ""}}, object{"type": "content_block_delta", "index": 0, "delta": object{"type": "text_delta", "text": text}}, object{"type": "content_block_stop", "index": 0})
		}
		delta := object{"stop_reason": "end_turn"}
		if reply == toolReply {
			events = append(events, object{"type": "content_block_start", "index": 0, "content_block": object{"type": "tool_use", "id": callID, "name": "bash", "input": object{}}}, object{"type": "content_block_delta", "index": 0, "delta": object{"type": "input_json_delta", "partial_json": arguments}}, object{"type": "content_block_stop", "index": 0})
			delta["stop_reason"] = "tool_use"
		}
		if looped {
			delta["stop_reason"], delta["oiu_stop_detail"] = "max_tokens", "loop"
		}
		return append(events, object{"type": "message_delta", "delta": delta, "usage": object{"output_tokens": 50}}, object{"type": "message_stop"})
	}
}

// lastItem returns the last message or input item of a request body, encoded again as JSON.
func lastItem(t *testing.T, body string) string {
	t.Helper()
	var request struct{ Messages, Input []json.RawMessage }
	if err := json.Unmarshal([]byte(body), &request); err != nil {
		t.Fatal(err)
	}
	items := append(request.Messages, request.Input...)
	if len(items) == 0 {
		t.Fatal("no messages in", body)
	}
	return string(items[len(items)-1])
}

// loopProtocols are the protocols oiu speaks.
var loopProtocols = []core.Protocol{core.ProtocolChat, core.ProtocolResponses, core.ProtocolAnthropic}

// TestTokenLoopIsAskedAgain protects the retry of a response that repeated itself: the next request ends with the notice, inside the tool result when it follows one, and never holds the repeated text. The discarded response is billed, and it does not count toward the step limit, which here allows only the two completed turns.
func TestTokenLoopIsAskedAgain(t *testing.T) {
	for _, protocol := range loopProtocols {
		t.Run(string(protocol), func(t *testing.T) {
			fixture := setup(t)
			server := newLoopServer(t, fixture, protocol, loopReply, toolReply, loopReply, answerReply)
			stdout, _ := fixture.runReal(0, "--trust", "--json", "--max-steps", "2", "task")
			var result struct {
				Response string
				Usage    struct {
					Billed int `json:"billed_tokens"`
				}
			}
			if err := json.Unmarshal([]byte(stdout), &result); err != nil || result.Response != "done" || result.Usage.Billed != 240 {
				t.Fatal(err, stdout)
			}
			requests := server.snapshot()
			if len(requests) != 4 || countNotices(fixture, core.NoticeResponseLoop) != 2 || countNotices(fixture, core.NoticeAssistantPartial) != 0 {
				t.Fatal("requests or notices", len(requests))
			}
			for _, request := range requests {
				if strings.Contains(request, loopedText) {
					t.Error("the repeated text was sent back:", request)
				}
			}
			// The first response of a run follows the user's message, so its notice is a message of its own.
			if first := lastItem(t, requests[1]); !strings.Contains(first, loopNotice) || !strings.Contains(first, `"role":"user"`) || strings.Contains(first, "User request") {
				t.Error("notice after the user's message:", first)
			}
			if folded := lastItem(t, requests[3]); !strings.Contains(folded, loopNotice) || !strings.Contains(folded, "own-output") {
				t.Error("the notice must end the tool result:", folded)
			}
		})
	}
}

// TestTokenLoopEndsTheRun protects both bounds of the retry: a second repeating response in a row ends the run, and so does a fourth one spread over a run whose other turns completed. The ending has its own cause, and every response is billed.
func TestTokenLoopEndsTheRun(t *testing.T) {
	for _, test := range []struct {
		name    string
		replies []string
		notices int
	}{
		{"two in a row", []string{loopReply, loopReply}, 2},
		{"without visible text", []string{silentLoopReply, silentLoopReply}, 2},
		{"four in one run", []string{loopReply, toolReply, loopReply, toolReply, loopReply, toolReply, loopReply}, 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := setup(t)
			server := newLoopServer(t, fixture, core.ProtocolChat, test.replies...)
			stdout, stderr := fixture.runReal(core.ExitLimit, "--trust", "--json", "task")
			decoded := decodeEnvelope(t, stdout)
			if decoded.Status != "stopped" || decoded.Cause != "limit.loop" || decoded.Response != "" || !strings.Contains(stdout, fmt.Sprintf(`"billed_tokens":%d`, 60*len(test.replies))) {
				t.Error(stdout)
			}
			if !strings.Contains(stderr, "the model repeated itself and was stopped") {
				t.Error(stderr)
			}
			if len(server.snapshot()) != len(test.replies) || countNotices(fixture, core.NoticeResponseLoop) != test.notices || countNotices(fixture, core.NoticeAssistantPartial) != 0 {
				t.Error("requests or notices", len(server.snapshot()))
			}
			if history, _ := fixture.run(0, "history"); strings.Count(history, "[loop: the response repeated itself and was discarded]") != test.notices {
				t.Error(history)
			}
		})
	}
}

// TestTokenLoopTextIsProgress protects that repeated text is never taken for the answer: plain output keeps it off stdout, --json leaves it out of the response, and --json-stream marks its turn as not final.
func TestTokenLoopTextIsProgress(t *testing.T) {
	fixture := setup(t)
	newLoopServer(t, fixture, core.ProtocolChat, loopReply, answerReply)
	stdout, stderr := fixture.runReal(0, "--trust", "task")
	if stdout != "done\n" || !strings.Contains(stderr, loopedText) {
		t.Errorf("plain output: %q %q", stdout, stderr)
	}
	newLoopServer(t, fixture, core.ProtocolChat, loopReply, answerReply)
	stdout, _ = fixture.runReal(0, "--trust", "--json-stream", "task")
	turns := ofType(parseStream(t, stdout), "turn.finished")
	if len(turns) != 2 || turns[0].Final || *turns[0].Text != loopedText || !turns[1].Final || *turns[1].Text != "done" {
		t.Error(stdout)
	}
	newLoopServer(t, fixture, core.ProtocolChat, loopReply, loopReply)
	if stdout, _ = fixture.runReal(core.ExitLimit, "--trust", "task"); stdout != "" {
		t.Errorf("a run without an answer printed one: %q", stdout)
	}
}

// TestChecksAfterTokenLoop protects the report on unfinished work: a run that changed files and then ended with a repeating response runs the project checks once.
func TestChecksAfterTokenLoop(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"state.txt": "fixed\n", ".agents/uio.toml": "[checks]\ncommands = [\"test ! -e changed\"]\n"})
	newLoopServer(t, fixture, core.ProtocolChat, toolReply, loopReply, loopReply)
	stdout, _ := fixture.runReal(core.ExitLimit, "--trust", "--json", "task")
	if !strings.Contains(stdout, `"cause":"limit.loop"`) || !strings.Contains(stdout, `"limit_check":{"passed":false,"command":"test ! -e changed"`) {
		t.Error("the checks did not report on the unfinished work:", stdout)
	}
}
