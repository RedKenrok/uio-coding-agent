package e2e

import (
	"bytes"
	"cmp"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// protocolRecorder is a fake provider server for one wire protocol (chat, responses or native). It records every request and path and answers with either text or a scripted tool call, so tests can inspect exactly what uio sends.
type protocolRecorder struct {
	mutex    sync.Mutex
	requests [][]byte
	paths    []string
	command  string
	// verbatim is the call's verbatim argument; nil sends null, as models do by default.
	verbatim any
	rejectAt int
	partial  bool
	server   *httptest.Server
	// baseURL replaces the server's own URL in the settings that configure writes, such as a unix URL for the same handler on a socket.
	baseURL string
	// modelSettings is added to every model table that configure writes, such as a capability the test needs.
	modelSettings string
}

// snapshot returns a copy of the request bodies received so far, so tests can read them while the server keeps handling requests.
func (protocolRecorder *protocolRecorder) snapshot() [][]byte {
	protocolRecorder.mutex.Lock()
	defer protocolRecorder.mutex.Unlock()
	return append([][]byte(nil), protocolRecorder.requests...)
}

// newProtocolRecorder starts the fake provider server. The command is the shell command the scripted tool call asks the model to run, and an empty command makes the server answer with plain text. The server stops when the test ends.
func newProtocolRecorder(t *testing.T, command string) *protocolRecorder {
	fakeProvider := &protocolRecorder{command: command}
	fakeProvider.server = httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		content, _ := io.ReadAll(request.Body)
		fakeProvider.mutex.Lock()
		fakeProvider.requests = append(fakeProvider.requests, content)
		fakeProvider.paths = append(fakeProvider.paths, request.URL.Path)
		count := len(fakeProvider.requests)
		rejectAt, partial, verbatim, command := fakeProvider.rejectAt, fakeProvider.partial, fakeProvider.verbatim, fakeProvider.command
		fakeProvider.mutex.Unlock()
		if count == rejectAt {
			responseWriter.WriteHeader(http.StatusBadRequest)
			if _, err := io.WriteString(responseWriter, `{"error":{"code":"invalid_reasoning","message":"invalid thinking signature secret"}}`); err != nil {
				t.Fatal(err)
			}
			return
		}
		write := func(value any) {
			content, err := textutil.EncodeJSON(value)
			if err != nil {
				panic(err)
			}
			if _, err := fmt.Fprintf(responseWriter, "data: %s\n\n", content); err != nil {
				t.Fatal(err)
			}
		}
		call := command != "" && count == 1
		switch request.URL.Path {
		case "/chat/completions":
			delta := map[string]any{"role": "assistant", "content": "final <>&", "reasoning_details": []any{map[string]any{"type": "reasoning.encrypted", "data": "opaque-chat", "index": 0}}, "unlisted_debug": "keep raw only"}
			finish := "stop"
			if call {
				arguments, _ := textutil.EncodeJSON(map[string]any{"commands": []string{command}, "timeout_seconds": nil, "verbatim": verbatim})
				delta["content"] = nil
				delta["tool_calls"] = []any{map[string]any{"index": 0, "id": "wire-call", "type": "function", "function": map[string]string{"name": "bash", "arguments": string(arguments)}}}
				finish = "tool_calls"
			}
			write(map[string]any{"id": "chat-fixture", "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}}})
			if partial {
				return
			}
			write(map[string]any{"id": "chat-fixture", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}}})
			write(map[string]any{"choices": []any{}, "usage": map[string]int{"prompt_tokens": 100, "completion_tokens": 10}})
			if _, err := io.WriteString(responseWriter, "data: [DONE]\n\n"); err != nil {
				t.Fatal(err)
			}
		case "/messages":
			write(map[string]any{"type": "message_start", "message": map[string]any{"id": "message-fixture", "usage": map[string]int{"input_tokens": 50, "cache_read_input_tokens": 30, "cache_creation_input_tokens": 20}}})
			blocks := []any{map[string]string{"type": "thinking", "thinking": "inspect <>&", "signature": "signed-opaque"}, map[string]string{"type": "text", "text": "final <>&"}}
			stop := "end_turn"
			if call {
				arguments, _ := textutil.EncodeJSON(map[string]any{"commands": []string{command}, "timeout_seconds": nil, "verbatim": verbatim})
				blocks[1] = map[string]any{"type": "tool_use", "id": "wire-call", "name": "bash", "input": json.RawMessage(arguments)}
				stop = "tool_use"
			}
			for i, block := range blocks {
				if partial && i == 1 && !call {
					block = map[string]string{"type": "text", "text": ""}
				}
				write(map[string]any{"type": "content_block_start", "index": i, "content_block": block})
				if partial && i == 1 && !call {
					write(map[string]any{"type": "content_block_delta", "index": i, "delta": map[string]string{"type": "text_delta", "text": "partial"}})
				}
				write(map[string]any{"type": "content_block_stop", "index": i})
			}
			if partial {
				return
			}
			write(map[string]any{"type": "message_delta", "delta": map[string]string{"stop_reason": stop}, "usage": map[string]int{"output_tokens": 10}})
			write(map[string]string{"type": "message_stop"})
		case "/responses":
			if partial {
				write(map[string]any{"type": "response.output_text.delta", "delta": "partial"})
				return
			}
			output := []any{map[string]any{"type": "reasoning", "encrypted_content": "opaque-responses", "summary": []any{}}, map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": "final <>&"}}}}
			if call {
				arguments, _ := textutil.EncodeJSON(map[string]any{"commands": []string{command}, "timeout_seconds": nil, "verbatim": verbatim})
				output[1] = map[string]any{"type": "function_call", "id": "item-call", "call_id": "wire-call", "name": "bash", "arguments": string(arguments), "status": "completed"}
			}
			write(map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed", "output": output, "usage": map[string]int{"input_tokens": 100, "output_tokens": 10}}})
		default:
			responseWriter.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fakeProvider.server.Close)
	return fakeProvider
}

// configure writes settings that point the fixture at this server for the given protocol, and for all three protocols when the protocol is empty.
func (protocolRecorder *protocolRecorder) configure(fixture *testFixture, protocol string) {
	base := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio")
	if err := os.MkdirAll(base, 0700); err != nil {
		fixture.t.Fatal(err)
	}
	selected := map[string]string{"openai-chat": "chat", "anthropic": "native", "openai-responses": "responses"}[protocol]
	configuration := fmt.Sprintf("model = %q\neffort = \"\"\n", selected+"/fixture")
	for name, protocolName := range map[string]string{"chat": "openai-chat", "native": "anthropic", "responses": "openai-responses"} {
		configuration += fmt.Sprintf("[providers.%s]\nprotocol = %q\nbase_url = %q\napi_key_env = \"UIO_RECORDER_KEY\"\nreplay_fields = [\"reasoning_details\"]\n[models.%q]\ncontext_window = 1000000\nmax_output_tokens = 4096\nefforts = [\"low\"]\n%s", name, protocolName, cmp.Or(protocolRecorder.baseURL, protocolRecorder.server.URL), name+"/fixture", protocolRecorder.modelSettings)
	}
	if err := os.WriteFile(filepath.Join(base, "config.toml"), []byte(configuration), 0600); err != nil {
		fixture.t.Fatal(err)
	}
}

// requestItems returns the list of conversation items in a request body, whether the protocol calls it messages or input.
func requestItems(t *testing.T, content []byte) []json.RawMessage {
	t.Helper()
	var request map[string]json.RawMessage
	if err := json.Unmarshal(content, &request); err != nil {
		t.Fatal(err)
	}
	items := request["messages"]
	if len(items) == 0 {
		items = request["input"]
	}
	var elements []json.RawMessage
	if err := json.Unmarshal(items, &elements); err != nil {
		t.Fatal(err)
	}
	return elements
}

// assertPrefix fails the test unless every item of the earlier request appears unchanged at the start of the later one. Providers cache by prefix, so any change there costs money.
func assertPrefix(t *testing.T, before, after []byte) {
	t.Helper()
	beforeItems, afterItems := requestItems(t, before), requestItems(t, after)
	for i, item := range beforeItems {
		if i >= len(afterItems) || !bytes.Equal(item, afterItems[i]) {
			t.Fatalf("prefix changed at %d: %s / %s", i, item, afterItems)
		}
	}
}

// TestProviderCodingLoopAndPrefix runs a tool-using turn for every protocol. The tool must run, the follow-up request must keep the earlier request as its prefix, only listed fields are replayed, and reasoning is kept.
func TestProviderCodingLoopAndPrefix(t *testing.T) {
	for _, protocol := range []string{"openai-chat", "openai-responses", "anthropic"} {
		t.Run(protocol, func(t *testing.T) {
			fixture := setup(t)
			fakeProvider := newProtocolRecorder(t, "printf OK > provider-tool.txt")
			fakeProvider.configure(fixture, protocol)
			output, _ := fixture.runReal(0, "--trust", "read code")
			if output != "final <>&\n" {
				t.Fatal(output)
			}
			content, err := os.ReadFile(filepath.Join(fixture.workingDirectory, "provider-tool.txt"))
			if err != nil || string(content) != "OK" {
				t.Fatal("Bash did not run", err)
			}
			fixture.runReal(0, "follow up")
			fakeProvider.mutex.Lock()
			defer fakeProvider.mutex.Unlock()
			if len(fakeProvider.requests) != 3 {
				t.Fatal(len(fakeProvider.requests))
			}
			assertPrefix(t, fakeProvider.requests[0], fakeProvider.requests[1])
			assertPrefix(t, fakeProvider.requests[1], fakeProvider.requests[2])
			if bytes.Contains(fakeProvider.requests[1], []byte("unlisted_debug")) {
				t.Fatal("unlisted field replayed")
			}
			needle := "opaque-chat"
			switch protocol {
			case "anthropic":
				needle = "signed-opaque"
			case "openai-responses":
				needle = "opaque-responses"
			}
			if !bytes.Contains(fakeProvider.requests[2], []byte(needle)) {
				t.Fatal("reasoning lost")
			}
		})
	}
}

// TestProviderSwitchesAndReasoningReset protects reasoning replay across provider switches. Reasoning from another provider is never replayed after a switch back, a retry after rejected reasoning drops it, and each reset is stored durably.
func TestProviderSwitchesAndReasoningReset(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newProtocolRecorder(t, "")
	fakeProvider.configure(fixture, "openai-chat")
	fixture.runReal(0, "--tools=off", "first")
	fixture.runReal(0, "--tools=off", "--model", "native/fixture", "switch")
	fixture.runReal(0, "--tools=off", "--model", "chat/fixture", "back")
	if bytes.Contains(fakeProvider.snapshot()[2], []byte("opaque-chat")) || bytes.Contains(fakeProvider.snapshot()[2], []byte("signed-opaque")) {
		t.Fatal("old reasoning restored after provider switch")
	}
	fakeProvider.mutex.Lock()
	fakeProvider.rejectAt = 4
	fakeProvider.mutex.Unlock()
	fixture.runReal(0, "--tools=off", "retry rejected reasoning")
	if len(fakeProvider.snapshot()) != 5 || bytes.Contains(fakeProvider.snapshot()[4], []byte("opaque-chat")) {
		t.Fatal("retry did not drop reasoning")
	}
	fixture.runReal(0, "--tools=off", "next")
	assertPrefix(t, fakeProvider.snapshot()[4], fakeProvider.snapshot()[5])
	output, _ := fixture.runReal(0, "history", "--events", "--json")
	if strings.Count(output, "projection_reset") != 3 || !strings.Contains(output, "provider rejected replayed reasoning") {
		t.Fatal("resets not durable", output)
	}
}

// TestProviderPartialAndToolAccess protects the request prefix for every protocol. An interrupted response and switching tool access off and on both append to the prefix, so every request repeats the one before it and keeps the earlier prefix fields unchanged.
func TestProviderPartialAndToolAccess(t *testing.T) {
	for _, protocol := range []string{"openai-chat", "openai-responses", "anthropic"} {
		t.Run(protocol, func(t *testing.T) {
			fixture := setup(t)
			fakeProvider := newProtocolRecorder(t, "")
			fakeProvider.configure(fixture, protocol)
			fakeProvider.mutex.Lock()
			fakeProvider.partial = true
			fakeProvider.mutex.Unlock()
			// A run that fails at once ends before its first file snapshot is recorded, which must not cost it its undo.
			if _, stderr := fixture.runReal(core.ExitProviderRetry, "--trust", "first"); strings.Contains(stderr, "cannot be undone") {
				t.Fatal(stderr)
			}
			fakeProvider.mutex.Lock()
			fakeProvider.partial = false
			fakeProvider.mutex.Unlock()
			fixture.runReal(0, "recover")
			fixture.runReal(0, "--tools=off", "disabled")
			fixture.runReal(0, "--model", map[string]string{"openai-chat": "chat/fixture", "openai-responses": "responses/fixture", "anthropic": "native/fixture"}[protocol], "enabled")
			requests := fakeProvider.snapshot()
			var bodies []map[string]json.RawMessage
			for _, content := range requests {
				var body map[string]json.RawMessage
				if err := json.Unmarshal(content, &body); err != nil {
					t.Fatal(err)
				}
				if len(body["tools"]) == 0 {
					t.Fatal("tools not declared", string(content))
				}
				bodies = append(bodies, body)
			}
			for i := 1; i < len(bodies); i++ {
				assertPrefix(t, requests[i-1], requests[i])
				if !bytes.Equal(bodies[i]["tools"], bodies[0]["tools"]) || !bytes.Equal(bodies[i]["system"], bodies[0]["system"]) || !bytes.Equal(bodies[i]["prompt_cache_key"], bodies[0]["prompt_cache_key"]) {
					t.Fatal("request prefix fields changed with tool access", i)
				}
			}
			output, _ := fixture.runReal(0, "history", "--events", "--json")
			if strings.Count(output, "projection_reset") != 0 {
				t.Fatal(output)
			}
		})
	}
}

// TestInterruptKeepsPrefixAndReasoning protects the prompt cache after Ctrl+C on every protocol. The request after an interrupted answer starts with the interrupted request's bytes, including the reasoning replayed from the turn before, and ends with the partial notice and the new message. When the provider then rejects the replayed reasoning, one retry without it continues the run.
func TestInterruptKeepsPrefixAndReasoning(t *testing.T) {
	for protocol, reasoning := range map[string]string{"openai-chat": "opaque-chat", "openai-responses": "opaque-responses", "anthropic": "signed-opaque"} {
		t.Run(protocol, func(t *testing.T) {
			fixture := setup(t)
			fakeProvider := newProtocolRecorder(t, "")
			fakeProvider.configure(fixture, protocol)
			fixture.runReal(0, "--tools=off", "first")
			fakeProvider.mutex.Lock()
			fakeProvider.partial = true
			fakeProvider.mutex.Unlock()
			fixture.runReal(core.ExitProviderRetry, "--tools=off", "second")
			fakeProvider.mutex.Lock()
			fakeProvider.partial = false
			fakeProvider.rejectAt = 3
			fakeProvider.mutex.Unlock()
			fixture.runReal(0, "--tools=off", "third")
			requests := fakeProvider.snapshot()
			if len(requests) != 4 {
				t.Fatal(len(requests))
			}
			interrupted, next := requests[1], requests[2]
			if !bytes.Contains(interrupted, []byte(reasoning)) {
				t.Fatal("the interrupted request did not replay reasoning", string(interrupted))
			}
			assertPrefix(t, interrupted, next)
			items := requestItems(t, next)
			if len(items) != len(requestItems(t, interrupted))+2 || !bytes.Contains(items[len(items)-2], []byte("Incomplete earlier response")) || !bytes.Contains(items[len(items)-1], []byte("third")) {
				t.Fatal("the next request does not end with the partial notice and the new message", string(next))
			}
			if bytes.Contains(requests[3], []byte(reasoning)) || !bytes.Contains(requests[3], []byte("Incomplete earlier response")) {
				t.Fatal("the retry after rejected reasoning", string(requests[3]))
			}
			output, _ := fixture.runReal(0, "history", "--events", "--json")
			if strings.Count(output, "projection_reset") != 1 || !strings.Contains(output, "rejected_reasoning") {
				t.Fatal("only the rejected reasoning may reset the prefix", output)
			}
		})
	}
}

// A model profile without tool support declares no tools, so a conversation that moves to it replays earlier tool calls and results as text the endpoint accepts.
func TestHistoricalToolsBecomeTextWithoutToolSupport(t *testing.T) {
	for _, protocol := range []string{"openai-chat", "anthropic"} {
		t.Run(protocol, func(t *testing.T) {
			fixture := setup(t)
			fakeProvider := newProtocolRecorder(t, "printf hello")
			fakeProvider.configure(fixture, protocol)
			provider := map[string]string{"openai-chat": "chat", "anthropic": "native"}[protocol]
			path := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio", "config.toml")
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			content = append(content, fmt.Sprintf("[models.%q]\ntool_support = 'unsupported'\ncontext_window = 1000000\nmax_output_tokens = 4096\nefforts = [\"low\"]\n", provider+"/plain")...)
			if err = os.WriteFile(path, content, 0600); err != nil {
				t.Fatal(err)
			}
			fixture.runReal(0, "--trust", "use Bash")
			fixture.runReal(0, "--tools=off", "--model", provider+"/plain", "explain without tools")
			requests := fakeProvider.snapshot()
			if len(requests) != 3 {
				t.Fatal(len(requests))
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(requests[2], &body); err != nil || body["tools"] != nil {
				t.Fatal("tools declared without tool support", err)
			}
			for _, item := range requestItems(t, requests[2]) {
				var decoded map[string]json.RawMessage
				if err := json.Unmarshal(item, &decoded); err != nil {
					t.Fatal(err)
				}
				if len(decoded["tool_calls"]) > 0 || bytes.Contains(decoded["content"], []byte(`"type":"tool_use"`)) || bytes.Contains(decoded["content"], []byte(`"type":"tool_result"`)) {
					t.Fatal("historical tool blocks sent without tool support", string(item))
				}
			}
			if !bytes.Contains(requests[2], []byte("Earlier tool call bash")) {
				t.Fatal("historical activity was dropped")
			}
		})
	}
}

// TestReasoningResetEachProtocol checks, for every protocol, that a provider rejecting stored reasoning causes exactly one retry without it. The rebuilt prefix keeps the cache key and the reset is stored durably.
func TestReasoningResetEachProtocol(t *testing.T) {
	for _, protocol := range []string{"openai-responses", "openai-chat", "anthropic"} {
		t.Run(protocol, func(t *testing.T) {
			fixture := setup(t)
			fakeProvider := newProtocolRecorder(t, "")
			fakeProvider.configure(fixture, protocol)
			fixture.runReal(0, "--tools=off", "first")
			fakeProvider.mutex.Lock()
			fakeProvider.rejectAt = 2
			fakeProvider.mutex.Unlock()
			fixture.runReal(0, "--tools=off", "rejected reasoning")
			requests := fakeProvider.snapshot()
			if len(requests) != 3 {
				t.Fatal("reset retry count", len(requests))
			}
			for _, needle := range []string{"opaque-responses", "opaque-chat", "signed-opaque"} {
				if bytes.Contains(requests[2], []byte(needle)) {
					t.Fatal("rejected reasoning restored")
				}
			}
			if protocol == "openai-responses" {
				var before, after map[string]json.RawMessage
				if err := json.Unmarshal(requests[1], &before); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(requests[2], &after); err != nil {
					t.Fatal(err)
				}
				// The rebuilt epoch starts with the same system text, tools and project context, so it keeps the key that routes those bytes to their cache.
				if !bytes.Equal(before["prompt_cache_key"], after["prompt_cache_key"]) {
					t.Fatal("reset changed the cache key of an unchanged prefix")
				}
			}
			fixture.runReal(0, "--tools=off", "next")
			requests = fakeProvider.snapshot()
			assertPrefix(t, requests[2], requests[3])
			output, _ := fixture.runReal(0, "history", "--events", "--json")
			if strings.Count(output, "projection_reset") != 1 {
				t.Fatal("reset was not durable", output)
			}
		})
	}
}

// TestBashProgressFramesReachModelAsFinalFrame protects what the model reads from a command that prints progress frames: it receives the final frame, not all frames joined together.
func TestBashProgressFramesReachModelAsFinalFrame(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newProtocolRecorder(t, `printf 'get 10%%\rget 50%%\rget 100%%\ndone\n'`)
	fakeProvider.configure(fixture, "openai-chat")
	fixture.runReal(0, "--trust", "download")
	requests := fakeProvider.snapshot()
	if len(requests) != 2 {
		t.Fatal(len(requests))
	}
	// The tool result is plain text inside the JSON request, so its newline is escaped once. Joined frames would read "get 10%get 50%".
	if !bytes.Contains(requests[1], []byte(`get 100%\ndone`)) || bytes.Contains(requests[1], []byte("get 10%get")) {
		t.Fatal(string(requests[1]))
	}
	output, _ := fixture.runReal(0, "history", "--events", "--json")
	if !strings.Contains(output, `get 100%\ndone`) || strings.Contains(output, "get 10%get") {
		t.Fatal(output)
	}
}

// prettyItems is pretty-printed JSON above the minification floor, without single quotes, so a test can print it with printf '%s'.
func prettyItems() string {
	return "{\n  \"items\": [\n" + strings.Repeat("    {\n      \"name\": \"item\",\n      \"size\": 12\n    },\n", 30) + "    {}\n  ]\n}"
}

// TestBashMinifiesJSONForTheModel protects tool output. When a command prints JSON, the model receives a compact form while the stored output keeps the full text. The minification is recorded, and a fork replays the compact excerpt byte for byte.
func TestBashMinifiesJSONForTheModel(t *testing.T) {
	pretty := prettyItems()
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(pretty)); err != nil {
		t.Fatal(err)
	}
	print := "printf '%s\\n' '" + pretty + "'"
	type stored struct {
		Kind    string `json:"kind"`
		Payload struct {
			Result struct {
				Output      string `json:"output"`
				ModelOutput string `json:"model_output"`
			} `json:"result"`
			Commands []struct {
				Minified *struct {
					Transforms []struct {
						Name    string `json:"name"`
						Version int    `json:"version"`
					} `json:"transforms"`
					Bytes         int `json:"bytes"`
					MinifiedBytes int `json:"minified_bytes"`
				} `json:"minified"`
			} `json:"commands"`
		} `json:"payload"`
	}
	result := func(fixture *testFixture) stored {
		output, _ := fixture.runReal(0, "history", "--events", "--json")
		var events []stored
		if err := member(output, "events", &events); err != nil {
			t.Fatal(err, output)
		}
		for _, entry := range events {
			if entry.Kind == "tool_result" {
				return entry
			}
		}
		t.Fatal("no tool_result", output)
		return stored{}
	}
	for _, testCase := range []struct {
		name, command, config string
		verbatim              any
		minified              bool
	}{
		{name: "minified", command: print, minified: true},
		{name: "verbatim argument", command: print, verbatim: true},
		{name: "file viewer", command: "cat items.json"},
		{name: "setting off", command: print, config: "[tools]\nminify_output = false\n"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := setup(t)
			if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "items.json"), []byte(pretty+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			fakeProvider := newProtocolRecorder(t, testCase.command)
			fakeProvider.verbatim = testCase.verbatim
			fakeProvider.configure(fixture, "openai-chat")
			if testCase.config != "" {
				path := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio", "config.toml")
				content, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(path, append(content, testCase.config...), 0600); err != nil {
					t.Fatal(err)
				}
			}
			fixture.runReal(0, "--trust", "list items")
			entry := result(fixture)
			if !strings.Contains(entry.Payload.Result.Output, pretty) || len(entry.Payload.Commands) != 1 {
				t.Fatal("full output lost", entry.Payload.Result.Output)
			}
			minified := entry.Payload.Commands[0].Minified
			label := "(exit 0, "
			if !testCase.minified {
				if minified != nil || !strings.Contains(entry.Payload.Result.ModelOutput, pretty) || strings.Contains(entry.Payload.Result.ModelOutput, "minified") {
					t.Fatal("output was minified", entry.Payload.Result.ModelOutput)
				}
				return
			}
			if minified == nil || len(minified.Transforms) != 1 || minified.Transforms[0].Name != "json" || minified.Transforms[0].Version != 2 || minified.Bytes != len(pretty)+1 || minified.MinifiedBytes != compact.Len()+1 {
				t.Fatal("minification not recorded", minified)
			}
			model := entry.Payload.Result.ModelOutput
			if !strings.Contains(model, label) || !strings.Contains(model, "minified: json; ") || !strings.Contains(model, "verbatim: true for the exact output)\n"+compact.String()+"\n") {
				t.Fatal(model)
			}
			// The compacted excerpt reaches the provider, and a fork replays it byte for byte.
			requests := fakeProvider.snapshot()
			if len(requests) != 2 || !bytes.Contains(requests[1], []byte(`minified: json`)) {
				t.Fatal(len(requests))
			}
			fixture.runReal(0, "fork", "alt")
			fixture.runReal(0, "follow up")
			requests = fakeProvider.snapshot()
			if len(requests) != 3 {
				t.Fatal(len(requests))
			}
			assertPrefix(t, requests[1], requests[2])
		})
	}
}

// Over the model limit, the lossy fit steps run before the cut, so every record reaches the model without its links, while the stored output keeps them.
func TestBashFitsJSONUnderTheModelLimit(t *testing.T) {
	var items []string
	for i := 0; i < 60; i++ {
		items = append(items, fmt.Sprintf("  {\n    \"id\": %d,\n    \"url\": \"https://api.example.com/items/%d\"\n  }", i, i))
	}
	pretty := "[\n" + strings.Join(items, ",\n") + "\n]"
	fixture := setup(t)
	fakeProvider := newProtocolRecorder(t, "printf '%s\\n' '"+pretty+"'")
	fakeProvider.configure(fixture, "openai-chat")
	path := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio", "config.toml")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, append(content, "[tools]\noutput_tokens = 600\n"...), 0600); err != nil {
		t.Fatal(err)
	}
	fixture.runReal(0, "--trust", "list items")
	output, _ := fixture.runReal(0, "history", "--events", "--json")
	var events []struct {
		Kind    string `json:"kind"`
		Payload struct {
			Result struct {
				Output      string `json:"output"`
				ModelOutput string `json:"model_output"`
			} `json:"result"`
		} `json:"payload"`
	}
	if err := member(output, "events", &events); err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind != "tool_result" {
			continue
		}
		model := event.Payload.Result.ModelOutput
		if !strings.Contains(event.Payload.Result.Output, pretty) || !strings.Contains(model, "minified: json, urls; ") || strings.Contains(model, "https://") || strings.Contains(model, "bytes omitted") || strings.Contains(model, "iB omitted") {
			t.Fatal(model)
		}
		if !strings.Contains(model, "[{\"id\":0},{\"id\":1},") || !strings.Contains(model, ",{\"id\":59}]\n") {
			t.Fatalf("records missing: %q", model)
		}
		return
	}
	t.Fatal("no tool result", output)
}

// TestProviderRequestIDStoredShownWithVerboseAndInHistoryRuns protects provider request ID accounting: responses sending x-request-id, request-id or X-Request-Id store the ID on both completed and failed attempts, a response without the header stores NULL, a failed run prints the ID with -v, and history runs --json includes provider_request_ids.
func TestProviderRequestIDStoredShownWithVerboseAndInHistoryRuns(t *testing.T) {
	type responsePlan struct {
		headerName  string
		headerValue string
		statusCode  int
	}
	plans := []responsePlan{
		{"x-request-id", "req_openai_ok", http.StatusOK},
		{"request-id", "req_anthropic_ok", http.StatusOK},
		{"", "", http.StatusOK},
		{"X-Request-Id", "req_oiu_fail", http.StatusBadRequest},
		{"X-Request-Id", "req_oiu_quiet_fail", http.StatusBadRequest},
	}
	var mutex sync.Mutex
	index := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mutex.Lock()
		current := plans[min(index, len(plans)-1)]
		index++
		mutex.Unlock()
		if current.headerName != "" {
			writer.Header()[current.headerName] = []string{current.headerValue}
		}
		if current.statusCode != http.StatusOK {
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(current.statusCode)
			_, _ = io.WriteString(writer, `{"error":{"type":"invalid_request_error","message":"rejected"}}`)
			return
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(writer, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()

	fixture := setup(t)
	writeConfig(fixture, fmt.Sprintf("model = \"local/model\"\n[providers.local]\nprotocol = \"openai-chat\"\nbase_url = %q\n[models.\"local/model\"]\ncontext_window = 32768\nmax_output_tokens = 1024\n", server.URL+"/v1"))

	fixture.runReal(0, "--trust", "--tools=off", "first")
	fixture.runReal(0, "--tools=off", "second")
	fixture.runReal(0, "--tools=off", "third without header")
	_, verboseStderr := fixture.runReal(core.ExitFailure, "-v", "--tools=off", "fourth verbose fail")
	if !strings.Contains(verboseStderr, "req_oiu_fail") {
		t.Fatalf("failed run with -v must print provider request ID:\n%s", verboseStderr)
	}
	_, defaultStderr := fixture.runReal(core.ExitFailure, "--tools=off", "fifth default fail")
	if strings.Contains(defaultStderr, "req_oiu_quiet_fail") {
		t.Fatalf("failed run without -v should not append provider request ID:\n%s", defaultStderr)
	}

	rows, err := fixture.database().Query(`SELECT provider_request_id FROM provider_attempts ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var stored []string
	for rows.Next() {
		var value sql.NullString
		if err := rows.Scan(&value); err != nil {
			t.Fatal(err)
		}
		if value.Valid {
			stored = append(stored, value.String)
		} else {
			stored = append(stored, "<null>")
		}
	}
	wantStored := []string{"req_openai_ok", "req_anthropic_ok", "<null>", "req_oiu_fail", "req_oiu_quiet_fail"}
	if strings.Join(stored, ",") != strings.Join(wantStored, ",") {
		t.Fatalf("stored provider_request_id = %v, want %v", stored, wantStored)
	}

	runsJSON, _ := fixture.runReal(0, "history", "--runs", "--json")
	var conversations []struct {
		Runs []struct {
			ProviderRequestIDs []string `json:"provider_request_ids"`
		} `json:"runs"`
	}
	if err := member(runsJSON, "conversations", &conversations); err != nil || len(conversations) != 1 || len(conversations[0].Runs) != 5 {
		t.Fatalf("unexpected history runs JSON: %v\n%s", err, runsJSON)
	}
	got := conversations[0].Runs
	if strings.Join(got[0].ProviderRequestIDs, ",") != "req_openai_ok" ||
		strings.Join(got[1].ProviderRequestIDs, ",") != "req_anthropic_ok" ||
		len(got[2].ProviderRequestIDs) != 0 ||
		strings.Join(got[3].ProviderRequestIDs, ",") != "req_oiu_fail" ||
		strings.Join(got[4].ProviderRequestIDs, ",") != "req_oiu_quiet_fail" {
		t.Fatalf("unexpected provider_request_ids in history runs JSON: %+v", got)
	}
}

// TestServer500MessageStoredAndShownWithVerbose protects provider error message accounting: a 500 error stores its redacted message in provider_attempts and prints it with -v, while staying concise without -v.
func TestServer500MessageStoredAndShownWithVerbose(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Retry-After", "0")
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(writer, `{"error":{"type":"server_error","message":"backend overloaded right now"}}`)
	}))
	defer server.Close()
	fixture := setup(t)
	writeConfig(fixture, fmt.Sprintf("model = \"local/model\"\n[providers.local]\nprotocol = \"openai-chat\"\nbase_url = %q\n[models.\"local/model\"]\ncontext_window = 32768\nmax_output_tokens = 1024\n", server.URL+"/v1"))

	_, verboseStderr := fixture.runReal(core.ExitProviderRetry, "-v", "--trust", "--tools=off", "trigger 500")
	if !strings.Contains(verboseStderr, "backend overloaded right now") {
		t.Fatalf("500 with -v must show provider error message:\n%s", verboseStderr)
	}
	_, defaultStderr := fixture.runReal(core.ExitProviderRetry, "--new", "--tools=off", "trigger 500 quietly")
	if strings.Contains(defaultStderr, "backend overloaded right now") {
		t.Fatalf("500 without -v should stay concise:\n%s", defaultStderr)
	}
	var stored string
	if err := fixture.database().QueryRow(`SELECT error_message FROM provider_attempts WHERE http_status=500 ORDER BY id DESC LIMIT 1`).Scan(&stored); err != nil || stored != "backend overloaded right now" {
		t.Fatalf("stored error_message = %q (%v)", stored, err)
	}
}

// TestMemoryPressureRetriesAcrossAllThreeAPIs protects memory_pressure stream error handling across Chat Completions, Responses and Anthropic: a partial answer with a cut tool call followed by memory_pressure is discarded and retried without executing the partial tool call, and repeated memory_pressure events exit 9 with the memory message.
func TestMemoryPressureRetriesAcrossAllThreeAPIs(t *testing.T) {
	type protocolFixture struct {
		name           string
		protocol       string
		pressureStream string
		successStream  string
	}
	fixtures := []protocolFixture{
		{
			name:     "openai-chat",
			protocol: "openai-chat",
			pressureStream: "data: {\"id\":\"mp1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"partial \"}}]}\n\n" +
				"data: {\"id\":\"mp1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"bash\",\"arguments\":\"{\\\"commands\\\":[\\\"touch cut_tool\\\"]}\"}}]}}]}\n\n" +
				"data: {\"error\":{\"type\":\"server_error\",\"code\":\"memory_pressure\",\"message\":\"stopped due to memory pressure\"}}\n\n",
			successStream: "data: {\"id\":\"ok1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"recovered\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n",
		},
		{
			name:     "openai-responses",
			protocol: "openai-responses",
			pressureStream: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial \"}\n\n" +
				"data: {\"type\":\"error\",\"error\":{\"type\":\"server_error\",\"code\":\"memory_pressure\",\"message\":\"stopped due to memory pressure\"}}\n\n",
			successStream: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"recovered\"}\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_ok\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"recovered\"}]}],\"usage\":{\"input_tokens\":10,\"output_tokens\":2}}}\n\n",
		},
		{
			name:     "anthropic",
			protocol: "anthropic",
			pressureStream: "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_mp\",\"usage\":{\"input_tokens\":10,\"output_tokens\":0}}}\n\n" +
				"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
				"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"partial \"}}\n\n" +
				"data: {\"type\":\"error\",\"error\":{\"type\":\"server_error\",\"code\":\"memory_pressure\",\"message\":\"stopped due to memory pressure\"}}\n\n",
			successStream: "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_ok\",\"usage\":{\"input_tokens\":10,\"output_tokens\":0}}}\n\n" +
				"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
				"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"recovered\"}}\n\n" +
				"data: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
				"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n" +
				"data: {\"type\":\"message_stop\"}\n\n",
		},
	}
	for _, item := range fixtures {
		t.Run(item.name, func(t *testing.T) {
			var mutex sync.Mutex
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				mutex.Lock()
				calls++
				current := calls
				mutex.Unlock()
				writer.Header().Set("Content-Type", "text/event-stream")
				if current == 1 {
					_, _ = io.WriteString(writer, item.pressureStream)
					return
				}
				_, _ = io.WriteString(writer, item.successStream)
			}))
			defer server.Close()
			fixture := setup(t)
			writeConfig(fixture, fmt.Sprintf("model = \"local/model\"\n[providers.local]\nprotocol = %q\nbase_url = %q\napi_key_env = \"UIO_TEST_KEY\"\n[models.\"local/model\"]\ncontext_window = 32768\nmax_output_tokens = 1024\n", item.protocol, server.URL+"/v1"))
			stdout, _ := fixture.runRealEnvironment(0, []string{"UIO_TEST_KEY=test"}, "--trust", "answer me")
			if strings.TrimSpace(stdout) != "recovered" {
				t.Fatalf("%s: stdout = %q, want recovered", item.name, stdout)
			}
			if _, err := os.Stat(filepath.Join(fixture.workingDirectory, "cut_tool")); !os.IsNotExist(err) {
				t.Fatalf("%s: partial tool call executed before memory_pressure retry", item.name)
			}
			mutex.Lock()
			gotCalls := calls
			mutex.Unlock()
			if gotCalls != 2 {
				t.Fatalf("%s: calls = %d, want 2", item.name, gotCalls)
			}
		})
	}
	t.Run("repeated_exhausts_to_exit_9", func(t *testing.T) {
		var mutex sync.Mutex
		calls := 0
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			mutex.Lock()
			calls++
			mutex.Unlock()
			writer.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(writer, fixtures[0].pressureStream)
		}))
		defer server.Close()
		fixture := setup(t)
		writeConfig(fixture, fmt.Sprintf("model = \"local/model\"\n[providers.local]\nprotocol = \"openai-chat\"\nbase_url = %q\n[models.\"local/model\"]\ncontext_window = 32768\nmax_output_tokens = 1024\n", server.URL+"/v1"))
		_, stderr := fixture.runReal(core.ExitProviderRetry, "--trust", "--tools=off", "fail repeatedly")
		if !strings.Contains(stderr, "out of memory") || !strings.Contains(stderr, "memory_pressure") {
			t.Fatalf("expected memory message on exit 9:\n%s", stderr)
		}
		mutex.Lock()
		gotCalls := calls
		mutex.Unlock()
		if gotCalls != core.PhysicalAttempts {
			t.Fatalf("calls = %d, want %d", gotCalls, core.PhysicalAttempts)
		}
	})
}
