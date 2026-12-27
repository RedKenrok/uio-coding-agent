package openaichat

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// fragmented returns at most size bytes per Read, so a stream can be split at every position.
type fragmented struct {
	source io.Reader
	size   int
}

// Read passes through at most one chunk of the underlying data.
func (reader fragmented) Read(buffer []byte) (int, error) {
	return reader.source.Read(buffer[:min(len(buffer), reader.size)])
}

// TestFragmentedCallsAndReplay protects the assembly of tool calls and replay from a recorded stream: fragments join into complete calls, fields outside the replay profile stay in the raw record only, usage is billed, the result is identical at every chunk boundary, and a tampered declaration is refused.
func TestFragmentedCallsAndReplay(t *testing.T) {
	content, err := os.ReadFile("../../../testdata/openai-chat/fragments.sse")
	if err != nil {
		t.Fatal(err)
	}
	provider := Provider{Options: transport.Options{Model: "fixture", MaxOutput: 100, Tools: true}, ReplayFields: []string{"reasoning_details"}}
	turn, err := provider.Stream(bytes.NewReader(content), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if len(turn.Calls) != 2 || turn.Calls[0].ProviderID != "call-0" || string(turn.Calls[0].Arguments) != `{"command":"printf A"}` || turn.Calls[1].ProviderID != "call-1" {
		t.Fatal(turn.Calls)
	}
	if bytes.Contains(turn.Replay, []byte("unlisted_debug")) || !bytes.Contains(turn.Replay, []byte("opaque<>&")) {
		t.Fatal("replay profile violated")
	}
	if err = projection.For(turn.Protocol).Validate(turn); err != nil {
		t.Fatal(err)
	}
	if turn.Usage.Billed() != 80 {
		t.Fatal(turn.Usage)
	}
	for chunk := 1; chunk <= len(content); chunk++ {
		got, err := provider.Stream(fragmented{bytes.NewReader(content), chunk}, func(string) {})
		if err != nil || !bytes.Equal(got.Replay, turn.Replay) {
			t.Fatalf("split %d: %v", chunk, err)
		}
	}
	rendered, err := provider.Request(core.Request{Segments: []core.Segment{{Role: "system", JSON: json.RawMessage(`"<>&"`)}, {Role: "assistant", JSON: turn.Replay}}})
	if err != nil || bytes.Contains(rendered, []byte(`\u003c`)) {
		t.Fatal(err, string(rendered))
	}
	turn.Text = "tampered"
	if projection.For(turn.Protocol).Validate(turn) == nil {
		t.Fatal("tampered declaration accepted")
	}
}

// TestIncompleteCallsNeverComplete protects that damaged variants of a recorded stream (no end marker, wrong finish reason, absurd or negative call index, unknown call type) never produce a turn with calls.
func TestIncompleteCallsNeverComplete(t *testing.T) {
	content, _ := os.ReadFile("../../../testdata/openai-chat/fragments.sse")
	for _, bad := range []string{strings.ReplaceAll(string(content), "data: [DONE]", ":"), strings.ReplaceAll(string(content), `"finish_reason":"tool_calls"`, `"finish_reason":"length"`), strings.ReplaceAll(string(content), `"index":1,"id"`, `"index":2147483647,"id"`), strings.ReplaceAll(string(content), `"type":"function"`, `"type":"unknown"`), strings.ReplaceAll(string(content), `"index":1,"id"`, `"index":-1,"id"`)} {
		provider := Provider{}
		turn, err := provider.Stream(strings.NewReader(bad), func(string) {})
		if err == nil || len(turn.Calls) > 0 {
			t.Fatal("incomplete calls accepted", err)
		}
	}
}

// FuzzStream checks that the stream parser never panics on arbitrary input.
func FuzzStream(f *testing.F) {
	content, _ := os.ReadFile("../../../testdata/openai-chat/fragments.sse")
	f.Add(content)
	f.Add([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, content []byte) {
		provider := Provider{Options: transport.Options{ResponseBytes: 65536}}
		// Arbitrary fuzz input can be invalid; the property under test is that parsing does not panic.
		_, _ = provider.Stream(bytes.NewReader(content), func(string) {})
	})
}

// TestReasoningFragments protects how streamed reasoning fragments merge: text and summary fragments join, encrypted items stay separate, and later metadata fills only empty fields.
func TestReasoningFragments(t *testing.T) {
	var streamed reasoningDetails
	for _, item := range []string{`{"type":"reasoning.summary","summary":"Look ","index":0}`, `{"type":"reasoning.summary","summary":"closely","index":0}`, `{"type":"reasoning.encrypted","data":"one","id":"rs1","index":0}`, `{"type":"reasoning.encrypted","data":"two","id":"rs2","index":0}`, `{"type":"reasoning.text","text":"inspect ","signature":null,"index":0}`, `{"type":"reasoning.text","text":"this","index":0}`, `{"type":"reasoning.text","signature":"opaque-signature","index":0}`} {
		if err := streamed.add(json.RawMessage(item)); err != nil {
			t.Fatal(err)
		}
	}
	details, err := streamed.encode()
	if err != nil || len(details) != 4 || !bytes.Contains(details[0], []byte(`"summary":"Look closely"`)) || !bytes.Contains(details[3], []byte(`"text":"inspect this"`)) || !bytes.Contains(details[3], []byte("opaque-signature")) {
		t.Fatal(details)
	}
}

// TestCapturedOpenRouter protects the parsing of recorded OpenRouter streams against their golden replays, at every chunk size.
func TestCapturedOpenRouter(t *testing.T) {
	provider := Provider{ReplayFields: []string{"reasoning_details"}}
	for _, name := range []string{"captured/01", "captured/02", "captured-nemotron/01", "captured-nemotron/02"} {
		content, err := os.ReadFile("../../../testdata/openai-chat/" + name + ".sse")
		if err != nil {
			t.Fatal(err)
		}
		turn, err := provider.Stream(bytes.NewReader(content), func(string) {})
		if err != nil {
			t.Fatal(err)
		}
		expected, err := os.ReadFile("../../../testdata/openai-chat/" + name + ".replay.json")
		if err != nil || !bytes.Equal(turn.Replay, bytes.TrimSpace(expected)) {
			t.Fatal("captured replay changed", err)
		}
		if err = projection.For(turn.Protocol).Validate(turn); err != nil {
			t.Fatal(err)
		}
		for chunk := 1; chunk <= 64; chunk++ {
			split, err := provider.Stream(fragmented{bytes.NewReader(content), chunk}, func(string) {})
			if err != nil || !bytes.Equal(split.Replay, turn.Replay) {
				t.Fatal("captured split", chunk, err)
			}
		}
	}
}

// TestCapturedRequestGoldens protects the request bytes: rendering the recorded conversation gives exactly the recorded request, including the follow-up request after a tool result.
func TestCapturedRequestGoldens(t *testing.T) {
	for _, name := range []string{"captured/01", "captured/02", "captured-nemotron/01", "captured-nemotron/02"} {
		expected, err := os.ReadFile("../../../testdata/openai-chat/" + name + ".request.json")
		if err != nil {
			t.Fatal(err)
		}
		var recorded struct {
			Model     string
			MaxTokens int `json:"max_tokens"`
			Messages  []json.RawMessage
			Tools     json.RawMessage
		}
		if err = json.Unmarshal(expected, &recorded); err != nil {
			t.Fatal(err)
		}
		var system struct{ Content string }
		if err := json.Unmarshal(recorded.Messages[0], &system); err != nil {
			t.Fatal(err)
		}
		systemJSON, _ := textutil.EncodeJSON(system.Content)
		messagesJSON, _ := textutil.EncodeJSON(recorded.Messages[1:])
		provider := Provider{Options: transport.Options{Model: recorded.Model, MaxOutput: recorded.MaxTokens, Tools: true}, EffortParameter: "openrouter"}
		got, err := provider.Request(core.Request{Segments: []core.Segment{{Role: "system", JSON: systemJSON}, {Role: "tools", JSON: recorded.Tools}, {Role: "user", JSON: messagesJSON}}})
		if err != nil || !bytes.Equal(got, bytes.TrimSpace(expected)) {
			t.Fatal("captured request differs", name, err, string(got))
		}
		if strings.HasSuffix(name, "/01") {
			stream, err := os.ReadFile("../../../testdata/openai-chat/" + name + ".sse")
			if err != nil {
				t.Fatal(err)
			}
			provider.ReplayFields = []string{"reasoning_details"}
			turn, err := provider.Stream(bytes.NewReader(stream), func(string) {})
			if err != nil || len(turn.Calls) != 1 {
				t.Fatal("captured call missing", name, err)
			}
			payload, _ := textutil.EncodeJSON(map[string]any{"provider_id": turn.Calls[0].ProviderID, "result": core.Result{Status: "completed", Output: "hello"}})
			_, result, err := projection.For("openai-chat").Event("tool_result", payload)
			if err != nil {
				t.Fatal(err)
			}
			got, err = provider.Request(core.Request{Segments: []core.Segment{{Role: "system", JSON: systemJSON}, {Role: "tools", JSON: recorded.Tools}, {Role: "user", JSON: messagesJSON}, {Role: "assistant", JSON: turn.Replay}, {Role: "tool_results", JSON: result}}})
			next, readErr := os.ReadFile("../../../testdata/openai-chat/" + strings.TrimSuffix(name, "01") + "02.request.json")
			// Captured fixtures predate renderer v2 plain-text tool results.
			expectedNext := bytes.ReplaceAll(bytes.TrimSpace(next), []byte(`"{\"status\":\"completed\",\"output\":\"hello\",\"exit_code\":0}"`), []byte(`"hello"`))
			if err != nil || readErr != nil || !bytes.Equal(got, expectedNext) {
				t.Fatal("live tool round trip request differs", name, err, readErr)
			}
		}
	}
}

// TestExplicitChatCompatibilityOptions protects the per-endpoint request options: the configured output field and effort parameter are used, and settings the endpoint cannot express are refused instead of silently dropped.
func TestExplicitChatCompatibilityOptions(t *testing.T) {
	provider := Provider{Options: transport.Options{Model: "namespace/model:tag", MaxOutput: 123, Effort: "low"}, OutputTokenField: "max_completion_tokens", EffortParameter: "openrouter"}
	content, err := provider.Request(core.Request{})
	if err != nil {
		t.Fatal(err)
	}
	var request map[string]json.RawMessage
	if err = json.Unmarshal(content, &request); err != nil {
		t.Fatal(err)
	}
	if string(request["model"]) != `"namespace/model:tag"` || string(request["max_completion_tokens"]) != "123" || request["max_tokens"] != nil || request["reasoning_effort"] != nil || string(request["reasoning"]) != `{"effort":"low"}` {
		t.Fatal(string(content))
	}
	provider.EffortParameter = "disabled"
	if _, err = provider.Request(core.Request{}); err == nil {
		t.Fatal("silently omitted explicit effort")
	}
	provider.Effort = ""
	if content, err = provider.Request(core.Request{}); err != nil || bytes.Contains(content, []byte("reasoning")) {
		t.Fatal(string(content), err)
	}
	provider.OutputTokenField = "unbounded"
	if _, err = provider.Request(core.Request{}); err == nil {
		t.Fatal("accepted arbitrary token field")
	}
}

// TestMissingUsageRemainsUnknown protects that usage stays unknown when the server reports none, and that the usage request option can be turned off.
func TestMissingUsageRemainsUnknown(t *testing.T) {
	for _, usage := range []string{"", `data: {"usage":{"prompt_tokens":0,"completion_tokens":0}}` + "\n\n"} {
		stream := "data: {\"id\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\n" + usage + "data: [DONE]\n\n"
		provider := Provider{}
		turn, err := provider.Stream(strings.NewReader(stream), func(string) {})
		if err != nil || turn.Usage.Known() != (usage != "") {
			t.Fatal(err, turn.Usage)
		}
	}
	disabled := false
	provider := Provider{IncludeUsage: &disabled}
	content, err := provider.Request(core.Request{})
	if err != nil || !bytes.Contains(content, []byte(`"include_usage":false`)) {
		t.Fatal(err, string(content))
	}
}

// Tool fields follow the declared tools segment, never tool access, so revoking access keeps the request bytes, and a request without declared tools carries none of them.
func TestParallelToolCallsFollowDeclaredTools(t *testing.T) {
	for _, value := range []*bool{nil, new(bool), func() *bool { enabled := true; return &enabled }()} {
		provider := Provider{Options: transport.Options{Model: "fixture", Tools: true, MaxOutput: 64}, ParallelToolCalls: value}
		segments := []core.Segment{{Role: core.SegmentTools, JSON: json.RawMessage(`[{"type":"function","function":{"name":"bash","parameters":{"type":"object"}}}]`)}}
		request, err := provider.Request(core.Request{Segments: segments})
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(request, &body); err != nil {
			t.Fatal(err)
		}
		if value == nil {
			if body["parallel_tool_calls"] != nil {
				t.Fatal(string(request))
			}
		} else {
			var got bool
			if json.Unmarshal(body["parallel_tool_calls"], &got) != nil || got != *value {
				t.Fatal(string(request))
			}
		}
		provider.Tools = false
		revoked, err := provider.Request(core.Request{Segments: segments})
		if err != nil || !bytes.Equal(revoked, request) {
			t.Fatal(err, string(revoked))
		}
		undeclared, err := provider.Request(core.Request{})
		if err != nil {
			t.Fatal(err)
		}
		var plain map[string]json.RawMessage
		if json.Unmarshal(undeclared, &plain) != nil || plain["parallel_tool_calls"] != nil || plain["tools"] != nil || plain["tool_choice"] != nil {
			t.Fatal(string(undeclared))
		}
	}
}

// TestCapturedLocalServerCallsAndUsage protects the parsing of streams recorded from Ollama and llama.cpp: calls, usage and acknowledged tool results, one byte at a time.
func TestCapturedLocalServerCallsAndUsage(t *testing.T) {
	for _, deployment := range []string{"local-ollama", "local-llama"} {
		t.Run(deployment, func(t *testing.T) {
			for _, sample := range []struct {
				file  string
				calls int
			}{{"01", 0}, {"02", 1}, {"03", 0}, {"04", 2}, {"05", 0}} {
				stream, err := os.ReadFile("../../../testdata/openai-chat/" + deployment + "/" + sample.file + ".sse")
				if err != nil {
					t.Fatal(err)
				}
				provider := Provider{Options: transport.Options{Model: "uio-qwen3-0.6b", Tools: true, MaxOutput: 512}}
				turn, err := provider.Stream(fragmented{source: bytes.NewReader(stream), size: 1}, func(string) {})
				if err != nil || len(turn.Calls) != sample.calls || !turn.Usage.Known() {
					t.Fatal(sample.file, turn, err)
				}
				if err := projection.For(turn.Protocol).Validate(turn); err != nil {
					t.Fatal(err)
				}
				if sample.file == "03" || sample.file == "05" {
					if !strings.Contains(strings.ToLower(turn.Text), "hello") {
						t.Fatal("tool results not acknowledged", turn.Text)
					}
				}
				for _, call := range turn.Calls {
					var arguments struct {
						Command string `json:"command"`
					}
					if json.Unmarshal(call.Arguments, &arguments) != nil || call.Name != "bash" || (arguments.Command != "printf hello" && arguments.Command != "printf world") {
						t.Fatal(call)
					}
				}
			}
		})
	}
}

// Only an endpoint configured to accept prompt_cache_key receives it, and a standalone request without a conversation key sends none even there.
func TestCacheKeyOnlyForEnabledEndpoints(t *testing.T) {
	segments := []core.Segment{{Role: "system", JSON: json.RawMessage(`"system"`)}, {Role: "user", JSON: json.RawMessage(`[{"role":"user","content":"hello"}]`)}}
	for _, testCase := range []struct {
		provider Provider
		key      string
		want     string
	}{
		{Provider{SendCacheKey: true}, "uio:abc", `"uio:abc"`},
		{Provider{}, "uio:abc", ""},
		{Provider{SendCacheKey: true}, "", ""},
	} {
		content, err := testCase.provider.Request(core.Request{Segments: segments, CacheKey: testCase.key})
		if err != nil {
			t.Fatal(err)
		}
		var request map[string]json.RawMessage
		if err = json.Unmarshal(content, &request); err != nil {
			t.Fatal(err)
		}
		if string(request["prompt_cache_key"]) != testCase.want {
			t.Fatalf("prompt_cache_key %s, want %q", request["prompt_cache_key"], testCase.want)
		}
	}
}

// TestStructuredOutputField protects the native form of --schema on the Chat protocol: the schema goes in response_format as a strict json_schema, and a request without a schema has no response_format.
func TestStructuredOutputField(t *testing.T) {
	provider := Provider{Options: transport.Options{Model: "fixture", Schema: json.RawMessage(`{"additionalProperties":false,"properties":{"answer":{"type":"boolean"}},"required":["answer"],"type":"object"}`)}}
	segments := []core.Segment{{Role: "system", JSON: json.RawMessage(`"system"`)}, {Role: "user", JSON: json.RawMessage(`[{"role":"user","content":"hello"}]`)}}
	content, err := provider.Request(core.Request{Segments: segments})
	want := `"response_format":{"json_schema":{"name":"final_answer","schema":` + `{"additionalProperties":false,"properties":{"answer":{"type":"boolean"}},"required":["answer"],"type":"object"}` + `,"strict":true},"type":"json_schema"}`
	if err != nil || !bytes.Contains(content, []byte(want)) {
		t.Fatal(string(content), err)
	}
	provider.Schema = nil
	if content, err = provider.Request(core.Request{Segments: segments}); err != nil || bytes.Contains(content, []byte("response_format")) {
		t.Fatal(string(content), err)
	}
}

// TestStreamDifferencesOfOtherServers protects streams that differ from OpenAI's in ways that change nothing: a role repeated as null or an empty string on later chunks, and an ID that changes from chunk to chunk, where the first ID names the response.
func TestStreamDifferencesOfOtherServers(t *testing.T) {
	stream := "data: {\"id\":\"first\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"do\"}}]}\n\n" +
		"data: {\"id\":\"second\",\"choices\":[{\"index\":0,\"delta\":{\"role\":null,\"content\":\"n\"}}]}\n\n" +
		"data: {\"id\":\"third\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"\",\"content\":\"e\"},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: [DONE]\n\n"
	turn, err := (&Provider{}).Stream(strings.NewReader(stream), func(string) {})
	if err != nil || turn.Text != "done" {
		t.Fatal(turn.Text, err)
	}
}

// TestLoopDetail protects how a full output is told apart: only the known value of oiu next to the finish reason for a full output is a token loop, and both kinds keep the usage. A missing value or one this build does not know, of any type, is a normal output limit.
func TestLoopDetail(t *testing.T) {
	for detail, want := range map[string]core.LimitKind{
		"":                            core.LimitOutput,
		`,"oiu_stop_detail":"loop"`:   core.LimitLoop,
		`,"oiu_stop_detail":"later"`:  core.LimitOutput,
		`,"oiu_stop_detail":null`:     core.LimitOutput,
		`,"oiu_stop_detail":{"a":[]}`: core.LimitOutput,
	} {
		provider := Provider{}
		stream := "data: {\"id\":\"a\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"cut\"},\"finish_reason\":\"length\"" + detail + "}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":50}}\n\ndata: [DONE]\n\n"
		_, err := provider.Stream(strings.NewReader(stream), func(string) {})
		var limit *core.LimitError
		if !errors.As(err, &limit) || limit.Kind != want || limit.Usage == nil || limit.Usage.Input != 10 || limit.Usage.Output != 50 {
			t.Errorf("%q: %v", detail, err)
		}
	}
	// Next to another finish reason, the field says nothing about a full output.
	provider := Provider{}
	turn, err := provider.Stream(strings.NewReader("data: {\"id\":\"a\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\",\"oiu_stop_detail\":\"loop\"}]}\n\ndata: [DONE]\n\n"), func(string) {})
	if err != nil || turn.Text != "done" {
		t.Error(turn.Text, err)
	}
}
