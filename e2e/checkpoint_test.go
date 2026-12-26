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

	"github.com/RedKenrok/uio-coding-agent/internal/summary"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// checkpointServer is a scripted Anthropic or OpenAI Responses endpoint that answers compaction requests with a compaction, summary requests with a valid uio summary, and other requests with a few tool-calling steps of filler and then a final answer. It records every request body with its compaction beta header.
type checkpointServer struct {
	server *httptest.Server
	mutex  sync.Mutex
	// requests and betas hold each request body and its anthropic-beta header; kinds names each request: "compaction", "summary" or "turn".
	requests []string
	betas    []string
	kinds    []string
	// refuseCompaction answers every compaction request with an error; rejectReplay refuses the first turn that replays the block. rejectEncrypted refuses that many requests that replay the encrypted item, with the error OpenAI also uses for rejected reasoning.
	refuseCompaction bool
	rejectReplay     bool
	rejected         bool
	rejectEncrypted  int
}

// newCheckpointServer starts the endpoint; it stops when the test ends.
func newCheckpointServer(t *testing.T) *checkpointServer {
	server := &checkpointServer{}
	server.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		content, _ := io.ReadAll(request.Body)
		var payload struct {
			Compaction json.RawMessage
			Messages   []struct{ Content json.RawMessage }
			Input      []struct {
				Type    string
				Content json.RawMessage
			}
		}
		_ = json.Unmarshal(content, &payload)
		anthropic := request.URL.Path == "/v1/messages"
		var last json.RawMessage
		kind, lastType := "turn", ""
		if anthropic && len(payload.Messages) > 0 {
			last = payload.Messages[len(payload.Messages)-1].Content
		}
		if !anthropic && len(payload.Input) > 0 {
			last, lastType = payload.Input[len(payload.Input)-1].Content, payload.Input[len(payload.Input)-1].Type
		}
		if events, ok := summary.ContinuationEvents(lastText(last)); ok {
			kind = "summary"
			document := summary.Reply{Document: summary.Document{Schema: 1, Objective: "Continue the scripted task.", Constraints: []string{}, Completed: []string{}, Decisions: []string{}, Pending: []string{}, Uncertainties: []string{}}, References: events}
			encoded, _ := textutil.EncodeJSON(document)
			last = encoded
		}
		if len(payload.Compaction) > 0 || lastType == "compaction_trigger" {
			kind = "compaction"
		}
		server.mutex.Lock()
		server.requests = append(server.requests, string(content))
		server.betas = append(server.betas, request.Header.Get("anthropic-beta"))
		server.kinds = append(server.kinds, kind)
		turns := 0
		for _, earlier := range server.kinds {
			if earlier == "turn" {
				turns++
			}
		}
		replayed := anthropic && strings.Contains(string(content), `"type":"compaction"`) || !anthropic && len(payload.Input) > 0 && payload.Input[0].Type == "compaction"
		reject := kind == "turn" && replayed && server.rejectReplay && !server.rejected
		server.rejected = server.rejected || reject
		refuse := kind == "compaction" && server.refuseCompaction
		encrypted := !anthropic && replayed && server.rejectEncrypted > 0
		if encrypted {
			server.rejectEncrypted--
		}
		server.mutex.Unlock()
		switch {
		case encrypted:
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(writer, `{"error":{"type":"invalid_request_error","code":"invalid_encrypted_content","message":"The encrypted content could not be verified."}}`)
			return
		case refuse:
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(writer, `{"type":"error","error":{"type":"invalid_request_error","message":"compaction is not supported"}}`)
			return
		case reject:
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(writer, `{"type":"error","error":{"type":"invalid_request_error","message":"bad block","details":{"error_code":"compaction_signature_invalid"}}}`)
			return
		}
		write := func(value any) {
			encoded, _ := textutil.EncodeJSON(value)
			_, _ = fmt.Fprintf(writer, "data: %s\n\n", encoded)
		}
		input := len(content) * 3 / 10
		text, call := "done after compaction", turns <= 4 && kind == "turn"
		if call {
			// Four of these pass the compaction threshold of the small window, with room to spare for a shorter first message.
			text = "step " + strings.Repeat("filler ", 1350)
		}
		if kind == "summary" {
			text = string(last)
		}
		// A request for a --schema answer gets one that matches the schema the tests use, whether the schema came in the request field or in the message.
		if strings.Contains(string(content), "final_answer") || strings.Contains(string(content), "matches this JSON Schema") {
			text, call = `{"answer":true}`, false
		}
		arguments, _ := textutil.EncodeJSON(map[string]any{"commands": []string{"true"}, "timeout_seconds": nil})
		if anthropic {
			write(map[string]any{"type": "message_start", "message": map[string]any{"id": "message", "usage": map[string]int{"input_tokens": input, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}}})
			if kind == "compaction" {
				write(map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]string{"type": "compaction", "content": "Provider summary: the scripted task runs steps.", "signature": "signed"}})
				write(map[string]any{"type": "content_block_stop", "index": 0})
				write(map[string]any{"type": "message_delta", "delta": map[string]string{"stop_reason": "compaction"}, "usage": map[string]any{"input_tokens": 0, "output_tokens": 0, "iterations": []any{map[string]any{"type": "compaction", "input_tokens": input, "output_tokens": 50}}}})
				write(map[string]string{"type": "message_stop"})
				return
			}
			write(map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]string{"type": "text", "text": text}})
			write(map[string]any{"type": "content_block_stop", "index": 0})
			stop := "end_turn"
			if call {
				write(map[string]any{"type": "content_block_start", "index": 1, "content_block": map[string]any{"type": "tool_use", "id": fmt.Sprintf("call-%d", turns), "name": "bash", "input": json.RawMessage(arguments)}})
				write(map[string]any{"type": "content_block_stop", "index": 1})
				stop = "tool_use"
			}
			write(map[string]any{"type": "message_delta", "delta": map[string]string{"stop_reason": stop}, "usage": map[string]int{"output_tokens": 10}})
			write(map[string]string{"type": "message_stop"})
			return
		}
		output := []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": text}}}}
		if kind == "compaction" {
			output = []any{map[string]any{"type": "compaction", "id": "cmp", "encrypted_content": "opaque"}}
		}
		if call {
			output = append(output, map[string]any{"type": "function_call", "call_id": fmt.Sprintf("call-%d", turns), "name": "bash", "arguments": string(arguments), "status": "completed"})
		}
		write(map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed", "output": output, "usage": map[string]int{"input_tokens": input, "output_tokens": 10}}})
	}))
	t.Cleanup(server.server.Close)
	return server
}

// lastText reads the text of a last message, whether its content is a string or a list of text blocks.
func lastText(content json.RawMessage) string {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return text
	}
	var blocks []struct{ Text string }
	_ = json.Unmarshal(content, &blocks)
	if len(blocks) == 0 {
		return ""
	}
	return blocks[len(blocks)-1].Text
}

// configure points the fixture at the server with one model of the given protocol that enables native compaction under a small window.
func (server *checkpointServer) configure(fixture *testFixture, protocol string) {
	writeConfig(fixture, fmt.Sprintf("model = \"local/model\"\n[providers.local]\nprotocol = %q\nbase_url = %q\napi_key_env = \"UIO_TEST_KEY\"\n[models.\"local/model\"]\ncontext_window = 20000\nmax_output_tokens = 1000\ntokenizer = \"o200k\"\nefforts = []\ncompaction = \"native\"\n", protocol, server.server.URL+"/v1"))
}

// snapshot returns copies of the recorded requests, beta headers and kinds.
func (server *checkpointServer) snapshot() ([]string, []string, []string) {
	server.mutex.Lock()
	defer server.mutex.Unlock()
	return append([]string(nil), server.requests...), append([]string(nil), server.betas...), append([]string(nil), server.kinds...)
}

// firstTurnAfter returns the index of the first turn request after the first request of the given kind, or -1.
func firstTurnAfter(kinds []string, kind string) int {
	seen := false
	for index, current := range kinds {
		seen = seen || current == kind
		if seen && current == "turn" {
			return index
		}
	}
	return -1
}

// On Anthropic a compaction is one request: the block's readable summary replaces uio's summary request, and every later request opens with the block under the beta header.
func TestAnthropicCheckpointIsTheOnlyCompactionRequest(t *testing.T) {
	fixture := setup(t)
	server := newCheckpointServer(t)
	server.configure(fixture, "anthropic")
	output, _ := fixture.runRealEnvironment(0, []string{"UIO_TEST_KEY=test"}, "--trust", "--json", "task")
	decoded := decodeEnvelope(t, output)
	requests, betas, kinds := server.snapshot()
	if decoded.Response != "done after compaction" || len(decoded.Compactions) == 0 || decoded.Compactions[0].CheckpointBytes == 0 || strings.Contains(strings.Join(kinds, " "), "summary") {
		t.Fatal(output, kinds)
	}
	next := firstTurnAfter(kinds, "compaction")
	if next < 0 || betas[next] != "compact-2026-09-04" || !strings.Contains(requests[next], `"messages":[{"role":"user","content":[{"content":"Provider summary: the scripted task runs steps."`) || strings.Contains(requests[next], "Continue the scripted task") {
		t.Fatal(next, betas, requests[next])
	}
	if betas[0] != "" {
		t.Fatal("a request before the compaction sent the beta header")
	}
	history, _ := fixture.runRealEnvironment(0, []string{"UIO_TEST_KEY=test"}, "history")
	if !strings.Contains(history, "with the provider's compaction]") {
		t.Fatal(history)
	}
}

// On OpenAI a compaction is one request too: the encrypted item is the whole summary, and the compacted epoch opens with it.
func TestResponsesCheckpointIsTheOnlyCompactionRequest(t *testing.T) {
	fixture := setup(t)
	server := newCheckpointServer(t)
	server.configure(fixture, "openai-responses")
	output, _ := fixture.runRealEnvironment(0, []string{"UIO_TEST_KEY=test"}, "--trust", "--json", "task")
	decoded := decodeEnvelope(t, output)
	requests, _, kinds := server.snapshot()
	if decoded.Response != "done after compaction" || len(decoded.Compactions) == 0 || decoded.Compactions[0].CheckpointBytes == 0 || strings.Contains(strings.Join(kinds, " "), "summary") {
		t.Fatal(output, kinds)
	}
	next := firstTurnAfter(kinds, "compaction")
	if next < 0 || !strings.Contains(requests[next], `"input":[{"encrypted_content":"opaque","id":"cmp","type":"compaction"},`) {
		t.Fatal(next, kinds)
	}
}

// A model that cannot read the encrypted item gets a readable summary instead: before the switch, the model that compacted writes uio's summary, and the new model starts from it without the item.
func TestModelSwitchSummarizesTheEncryptedCheckpoint(t *testing.T) {
	fixture := setup(t)
	server := newCheckpointServer(t)
	writeConfig(fixture, fmt.Sprintf("model = \"local/model\"\n[providers.local]\nprotocol = \"openai-responses\"\nbase_url = %q\napi_key_env = \"UIO_TEST_KEY\"\n[models.\"local/model\"]\ncontext_window = 20000\nmax_output_tokens = 1000\ntokenizer = \"o200k\"\nefforts = []\ncompaction = \"native\"\n[models.\"local/other\"]\ncontext_window = 20000\nmax_output_tokens = 1000\ntokenizer = \"o200k\"\nefforts = []\n", server.server.URL+"/v1"))
	fixture.runRealEnvironment(0, []string{"UIO_TEST_KEY=test"}, "--trust", "--json", "task")
	_, _, earlier := server.snapshot()
	before := len(earlier)
	output, notices := fixture.runRealEnvironment(0, []string{"UIO_TEST_KEY=test"}, "--trust", "--json", "--model", "local/other", "next task")
	requests, _, kinds := server.snapshot()
	requests, kinds = requests[before:], kinds[before:]
	if len(kinds) != 2 || decodeEnvelope(t, output).Response != "done after compaction" || !strings.Contains(notices, "another model cannot read the provider's encrypted compaction") || kinds[0] != "summary" || kinds[1] != "turn" {
		t.Fatal(output, notices, kinds)
	}
	if !strings.Contains(requests[0], `"model":"model"`) || !strings.Contains(requests[0], `"type":"compaction"`) {
		t.Fatal("the model that compacted must summarize its own item: ", requests[0])
	}
	if !strings.Contains(requests[1], `"model":"other"`) || strings.Contains(requests[1], `"type":"compaction"`) || !strings.Contains(requests[1], "Continue the scripted task") {
		t.Fatal(requests[1])
	}
	var cause string
	if err := fixture.database().QueryRow(`SELECT json_extract(payload_json,'$.cause') FROM events WHERE kind='context_compacted' ORDER BY id DESC LIMIT 1`).Scan(&cause); err != nil || cause != "switch" {
		t.Fatal(cause, err)
	}
}

// A refused compaction request leaves uio's summary to compact the history and names the reason; a provider that rejects its replayed block gets one retry on an epoch without it.
func TestCheckpointFailuresFallBackToTheSummary(t *testing.T) {
	fixture := setup(t)
	server := newCheckpointServer(t)
	server.refuseCompaction = true
	server.configure(fixture, "anthropic")
	output, _ := fixture.runRealEnvironment(0, []string{"UIO_TEST_KEY=test"}, "--trust", "--json", "task")
	decoded := decodeEnvelope(t, output)
	_, _, kinds := server.snapshot()
	if decoded.Response != "done after compaction" || len(decoded.Compactions) == 0 || decoded.Compactions[0].CheckpointReason != "failed" || decoded.Compactions[0].CheckpointBytes != 0 || !strings.Contains(strings.Join(kinds, " "), "compaction summary") {
		t.Fatal(output, kinds)
	}

	fixture = setup(t)
	server = newCheckpointServer(t)
	server.rejectReplay = true
	server.configure(fixture, "anthropic")
	output, _ = fixture.runRealEnvironment(0, []string{"UIO_TEST_KEY=test"}, "--trust", "--json", "task")
	decoded = decodeEnvelope(t, output)
	requests, betas, kinds := server.snapshot()
	last := len(requests) - 1
	if decoded.Response != "done after compaction" || !server.rejected || betas[last] != "" || strings.Contains(requests[last], `"type":"compaction"`) || !strings.Contains(requests[last], "Provider summary: the scripted task runs steps.") {
		t.Fatal(output, kinds, betas)
	}
	var cause string
	if err := fixture.database().QueryRow(`SELECT json_extract(payload_json,'$.cause') FROM events WHERE kind='projection_reset' ORDER BY id DESC LIMIT 1`).Scan(&cause); err != nil || cause != "rejected_checkpoint" {
		t.Fatal(cause, err)
	}
}

// OpenAI reports a rejected encrypted compaction like rejected reasoning. The run first retries without reasoning, then drops the compaction, compacts the history it replaced with uio's summary, and leaves the compaction out of later prompts too.
func TestRejectedEncryptedCheckpointGivesWayToTheSummary(t *testing.T) {
	fixture := setup(t)
	server := newCheckpointServer(t)
	server.rejectEncrypted = 2
	server.configure(fixture, "openai-responses")
	output, _ := fixture.runRealEnvironment(0, []string{"UIO_TEST_KEY=test"}, "--trust", "--json", "task")
	decoded := decodeEnvelope(t, output)
	requests, _, kinds := server.snapshot()
	last := len(requests) - 1
	if decoded.Response != "done after compaction" || server.rejectEncrypted != 0 || len(decoded.Compactions) != 2 || decoded.Compactions[0].CheckpointBytes == 0 || decoded.Compactions[1].CheckpointReason != "rejected" {
		t.Fatal(output, kinds)
	}
	if strings.Contains(requests[last], `"type":"compaction"`) || !strings.Contains(requests[last], "Continue the scripted task") {
		t.Fatal(kinds, requests[last])
	}
	causes, err := fixture.database().Query(`SELECT json_extract(payload_json,'$.cause') FROM events WHERE kind='projection_reset' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for causes.Next() {
		var cause string
		if err = causes.Scan(&cause); err != nil {
			t.Fatal(err)
		}
		found = append(found, cause)
	}
	if strings.Join(found, " ") != "rejected_reasoning rejected_checkpoint" {
		t.Fatal(found)
	}
	before := len(requests)
	fixture.runRealEnvironment(0, []string{"UIO_TEST_KEY=test"}, "--trust", "next task")
	if requests, _, _ = server.snapshot(); len(requests) == before || strings.Contains(requests[len(requests)-1], `"encrypted_content":"opaque"`) {
		t.Fatal("a later prompt replayed the rejected compaction")
	}
}

// A native --schema run in a conversation whose long history is still cached sends the schema in the message, so the provider can read that history from its cache; a run without such history sends the schema field.
func TestNativeSchemaKeepsTheWarmCache(t *testing.T) {
	fixture := setup(t)
	server := newCheckpointServer(t)
	writeConfig(fixture, fmt.Sprintf("model = \"local/model\"\n[providers.local]\nprotocol = \"openai-responses\"\nbase_url = %q\napi_key_env = \"UIO_TEST_KEY\"\n[models.\"local/model\"]\ncontext_window = 1000000\nmax_output_tokens = 1000\nefforts = []\nstructured_output = \"native\"\n", server.server.URL+"/v1"))
	environment := []string{"UIO_TEST_KEY=test"}
	fixture.runRealEnvironment(0, environment, "--trust", "task")
	stdout, stderr := fixture.runRealEnvironment(0, environment, "-v", "--schema", yesNoSchema, "is it done?")
	requests, _, _ := server.snapshot()
	last := requests[len(requests)-1]
	if stdout != "{\"answer\":true}\n" || strings.Contains(last, "final_answer") || !strings.Contains(last, "matches this JSON Schema") || !strings.Contains(stderr, "from its prompt cache") {
		t.Fatalf("%q %q %s", stdout, stderr, last)
	}
	fixture.runRealEnvironment(0, environment, "--new", "--trust", "--schema", yesNoSchema, "is it done?")
	requests, _, _ = server.snapshot()
	if last = requests[len(requests)-1]; !strings.Contains(last, "final_answer") || strings.Contains(last, "matches this JSON Schema") {
		t.Fatal("a conversation without history must keep the schema field: ", last)
	}
}
