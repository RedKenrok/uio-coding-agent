package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// storedMessage is the part of a stored user message the projection reads.
type storedMessage struct {
	Text   string `json:"text"`
	Shared int    `json:"shared_context_bytes"`
}

// fragmented returns at most size bytes per Read, so a stream can be split at every position.
type fragmented struct {
	source io.Reader
	size   int
}

// Read passes through at most one chunk of the underlying data.
func (reader fragmented) Read(buffer []byte) (int, error) {
	return reader.source.Read(buffer[:min(len(buffer), reader.size)])
}

// TestSignedThinkingAndUsage protects the parsing of a recorded signed tool-use stream: the signed thinking block and its signature survive into the replay, usage adds up, the result is identical at every chunk boundary, the request carries the replay and the cache lifetime, and a tampered declaration is refused.
func TestSignedThinkingAndUsage(t *testing.T) {
	content, err := os.ReadFile("../../../testdata/anthropic/signed-call.sse")
	if err != nil {
		t.Fatal(err)
	}
	provider := Provider{Options: transport.Options{Model: "fixture", MaxOutput: 100, Effort: "low", Tools: true}, Thinking: "adaptive", ToolChoice: "auto", CacheBreakpoints: true}
	turn, err := provider.Stream(bytes.NewReader(content), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if turn.Usage.Input != 60 || turn.Usage.Output != 20 || turn.Usage.Billed() != 50 || len(turn.Calls) != 1 {
		t.Fatal(turn)
	}
	if err = projection.For(turn.Protocol).Validate(turn); err != nil {
		t.Fatal(err)
	}
	for chunk := 1; chunk <= len(content); chunk++ {
		got, err := provider.Stream(fragmented{bytes.NewReader(content), chunk}, func(string) {})
		if err != nil || !bytes.Equal(got.Replay, turn.Replay) {
			t.Fatalf("split %d: %v", chunk, err)
		}
	}
	tools, err := projection.For("anthropic").Tools([]byte(`[{"name":"bash","description":"Run Bash","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"],"additionalProperties":false}}]`), false)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := provider.Request([]core.Segment{{Role: "system", JSON: json.RawMessage(`"<>&"`)}, {Role: "tools", JSON: tools}, {Role: "user", JSON: json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"Run printf OK."}]}]`)}, {Role: "assistant", JSON: turn.Replay}, {Role: "tool_results", JSON: json.RawMessage(`[{"role":"user","content":[{"type":"tool_result","tool_use_id":"wire-call","content":"OK"}]}]`)}})
	if err != nil || !bytes.Contains(rendered, []byte("signed-opaque")) || bytes.Contains(rendered, []byte(`\u003c`)) || !bytes.Contains(rendered, []byte(`"ttl":"5m"`)) {
		t.Fatal(err, string(rendered))
	}
	turn.Calls[0].Name = "tampered"
	if projection.For(turn.Protocol).Validate(turn) == nil {
		t.Fatal("tampered declaration accepted")
	}
}

// TestCacheLifetimeCounters protects the cache lifetime breakdown of usage: a breakdown that agrees with the creation total is kept, and an inconsistent or negative one fails the turn.
func TestCacheLifetimeCounters(t *testing.T) {
	fixture, err := os.ReadFile("../../../testdata/anthropic/signed-call.sse")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		breakdown string
		valid     bool
	}{
		{`"cache_creation":{"ephemeral_5m_input_tokens":12,"ephemeral_1h_input_tokens":8},`, true},
		{`"cache_creation":{"ephemeral_5m_input_tokens":12,"ephemeral_1h_input_tokens":9},`, false},
		{`"cache_creation":{"ephemeral_5m_input_tokens":-1,"ephemeral_1h_input_tokens":21},`, false},
		{`"cache_creation":{"ephemeral_5m_input_tokens":12,"ephemeral_1h_input_tokens":null},`, true},
	} {
		payload := strings.Replace(string(fixture), `"cache_creation_input_tokens":20,`, `"cache_creation_input_tokens":20,`+test.breakdown, 1)
		provider := Provider{Options: transport.Options{Model: "fixture", Tools: true}}
		turn, err := provider.Stream(fragmented{strings.NewReader(payload), 1}, func(string) {})
		if (err == nil) != test.valid {
			t.Fatal(test.breakdown, err)
		}
		if test.valid && (turn.Usage.CacheWrite5m == nil || *turn.Usage.CacheWrite5m != 12) {
			t.Fatal(turn.Usage)
		}
	}
}

// TestIncompleteSignedCalls protects that damaged variants of a recorded stream (no stop event, empty signature, wrong stop reason, absurd content index) never produce a turn with calls.
func TestIncompleteSignedCalls(t *testing.T) {
	content, _ := os.ReadFile("../../../testdata/anthropic/signed-call.sse")
	for _, bad := range []string{strings.ReplaceAll(string(content), `{"type":"message_stop"}`, `{"type":"ping"}`), strings.ReplaceAll(string(content), `"signature":"signed-opaque"`, `"signature":""`), strings.ReplaceAll(string(content), `"stop_reason":"tool_use"`, `"stop_reason":"max_tokens"`), strings.ReplaceAll(string(content), `"index":1,"content_block"`, `"index":2147483647,"content_block"`)} {
		provider := Provider{}
		turn, err := provider.Stream(strings.NewReader(bad), func(string) {})
		if err == nil || len(turn.Calls) > 0 {
			t.Fatal("incomplete calls accepted", err)
		}
	}
}

// TestRefusalOutcome protects that a refusal without text becomes a visible message instead of an empty answer.
func TestRefusalOutcome(t *testing.T) {
	body := "data: {\"type\":\"message_start\",\"message\":{\"id\":\"refusal\",\"usage\":{}}}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"refusal\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n"
	provider := Provider{}
	turn, err := provider.Stream(strings.NewReader(body), func(string) {})
	if err != nil || turn.Text != "The provider refused this request." || len(turn.Calls) != 0 {
		t.Fatal(turn, err)
	}
}

// TestStopReasonsWithoutAnAnswer protects the stop reasons that end a stream without an answer to keep: a full context window is the context limit, which makes the run compact, and a paused turn or a failed schema enforcement is a provider failure a retry can fix.
func TestStopReasonsWithoutAnAnswer(t *testing.T) {
	stream := func(reason string) error {
		body := "data: {\"type\":\"message_start\",\"message\":{\"id\":\"stopped\",\"usage\":{}}}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"" + reason + "\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n"
		_, err := (&Provider{}).Stream(strings.NewReader(body), func(string) {})
		return err
	}
	var limit *core.LimitError
	if err := stream("model_context_window_exceeded"); !errors.As(err, &limit) || limit.Kind != core.LimitContext {
		t.Fatal(err)
	}
	for _, reason := range []string{"pause_turn", "schema_enforcement_failed"} {
		var failure *core.ProviderError
		if err := stream(reason); !errors.As(err, &failure) || !failure.Retryable() {
			t.Fatal(reason, err)
		}
	}
}

// FuzzStream checks that the stream parser never panics on arbitrary input.
func FuzzStream(f *testing.F) {
	content, _ := os.ReadFile("../../../testdata/anthropic/signed-call.sse")
	f.Add(content)
	f.Add([]byte("data: {\"type\":\"message_start\",\"message\":{\"id\":\"fixture\",\"usage\":{}}}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"refusal\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, content []byte) {
		provider := Provider{Options: transport.Options{ResponseBytes: 65536}}
		// Arbitrary fuzz input can be invalid; the property under test is that parsing does not panic.
		_, _ = provider.Stream(bytes.NewReader(content), func(string) {})
	})
}

// TestSyntheticSignedRequestGolden compares the request that replays a signed call with the golden file, so any change to the request bytes is deliberate.
func TestSyntheticSignedRequestGolden(t *testing.T) {
	stream, err := os.ReadFile("../../../testdata/anthropic/signed-call.sse")
	if err != nil {
		t.Fatal(err)
	}
	provider := Provider{Options: transport.Options{Model: "fixture", MaxOutput: 100, Effort: "low", Tools: true}, Thinking: "adaptive", ToolChoice: "auto", CacheBreakpoints: true}
	turn, err := provider.Stream(bytes.NewReader(stream), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	tools, err := projection.For("anthropic").Tools([]byte(`[{"name":"bash","description":"Run Bash","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"],"additionalProperties":false}}]`), false)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := provider.Request([]core.Segment{{Role: "system", JSON: json.RawMessage(`"<>&"`)}, {Role: "tools", JSON: tools}, {Role: "user", JSON: json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"Run printf OK."}]}]`)}, {Role: "assistant", JSON: turn.Replay}, {Role: "tool_results", JSON: json.RawMessage(`[{"role":"user","content":[{"type":"tool_result","tool_use_id":"wire-call","content":"OK"}]}]`)}})
	if err != nil {
		t.Fatal(err)
	}
	expected, err := os.ReadFile("../../../testdata/anthropic/signed-request.golden.json")
	if err != nil || !bytes.Equal(rendered, bytes.TrimSpace(expected)) {
		t.Fatal("signed golden changed", err, string(rendered))
	}
}

// TestUsageExtensionsAreNotTokenCounts protects that extra usage fields that look like counters (service tier, tool use, cache breakdown) are not added to the token totals.
func TestUsageExtensionsAreNotTokenCounts(t *testing.T) {
	content, _ := os.ReadFile("../../../testdata/anthropic/signed-call.sse")
	content = bytes.Replace(content, []byte(`"input_tokens":10`), []byte(`"service_tier":"standard","cache_creation":{"ephemeral_5m_input_tokens":20},"server_tool_use":null,"input_tokens":10`), 1)
	provider := Provider{}
	turn, err := provider.Stream(bytes.NewReader(content), func(string) {})
	if err != nil || turn.Usage.Input != 60 || turn.Usage.Billed() != 50 {
		t.Fatal(turn.Usage, err)
	}
}

// TestCapturedAnthropic protects the parsing of recorded Anthropic streams, with and without thinking, against golden replays at every chunk size, and the request rendering against the recorded requests, including the follow-up after a tool result.
func TestCapturedAnthropic(t *testing.T) {
	for _, label := range []string{"captured", "captured-thinking"} {
		for _, name := range []string{"01", "02"} {
			path := "../../../testdata/anthropic/" + label + "/" + name
			content, err := os.ReadFile(path + ".sse")
			if err != nil {
				t.Fatal(err)
			}
			provider := Provider{}
			turn, err := provider.Stream(bytes.NewReader(content), func(string) {})
			if err != nil {
				t.Fatal(err)
			}
			expected, err := os.ReadFile(path + ".replay.json")
			if err != nil || !bytes.Equal(turn.Replay, bytes.TrimSpace(expected)) {
				t.Fatal("captured replay changed", label, name, err)
			}
			if err = projection.For(turn.Protocol).Validate(turn); err != nil {
				t.Fatal(err)
			}
			if label == "captured-thinking" && name == "01" && !bytes.Contains(turn.Replay, []byte(`"type":"thinking"`)) {
				t.Fatal("signed thinking fixture lost its thinking block")
			}
			for chunk := 1; chunk <= 64; chunk++ {
				got, err := provider.Stream(fragmented{bytes.NewReader(content), chunk}, func(string) {})
				if err != nil || !bytes.Equal(got.Replay, turn.Replay) {
					t.Fatal("captured split", label, name, chunk, err)
				}
			}
			recordedBytes, err := os.ReadFile(path + ".request.json")
			if err != nil {
				t.Fatal(err)
			}
			var recorded struct {
				Model        string
				MaxTokens    int `json:"max_tokens"`
				System       json.RawMessage
				Messages     json.RawMessage
				Tools        json.RawMessage
				OutputConfig struct{ Effort string } `json:"output_config"`
			}
			if err = json.Unmarshal(recordedBytes, &recorded); err != nil {
				t.Fatal(err)
			}
			provider = Provider{Options: transport.Options{Model: recorded.Model, MaxOutput: recorded.MaxTokens, Tools: true, Effort: recorded.OutputConfig.Effort}, Thinking: "adaptive", ToolChoice: "auto", CacheBreakpoints: true}
			got, err := provider.Request([]core.Segment{{Role: "system", JSON: recorded.System}, {Role: "tools", JSON: recorded.Tools}, {Role: "user", JSON: recorded.Messages}})
			if err != nil || !bytes.Equal(got, bytes.TrimSpace(recordedBytes)) {
				t.Fatal("captured request differs", label, name, err)
			}
			if name == "01" {
				payload, _ := textutil.EncodeJSON(map[string]any{"provider_id": turn.Calls[0].ProviderID, "result": core.Result{Status: "completed", Output: "hello"}})
				_, result, err := projection.For("anthropic").Event("tool_result", payload)
				if err != nil {
					t.Fatal(err)
				}
				got, err = provider.Request([]core.Segment{{Role: "system", JSON: recorded.System}, {Role: "tools", JSON: recorded.Tools}, {Role: "user", JSON: recorded.Messages}, {Role: "assistant", JSON: turn.Replay}, {Role: "tool_results", JSON: result}})
				next, readErr := os.ReadFile("../../../testdata/anthropic/" + label + "/02.request.json")
				// Captured fixtures predate renderer v2 plain-text tool results.
				expectedNext := bytes.ReplaceAll(bytes.TrimSpace(next), []byte(`"{\"status\":\"completed\",\"output\":\"hello\",\"exit_code\":0}"`), []byte(`"hello"`))
				if err != nil || readErr != nil || !bytes.Equal(got, expectedNext) {
					t.Fatal("live tool round trip request differs", label, err, readErr)
				}
			}
		}
	}
}

// TestCacheTTLAndEffortMapping protects that the requested cache lifetime is sent and that the wire effort replaces the conversation's effort in the request.
func TestCacheTTLAndEffortMapping(t *testing.T) {
	provider := Provider{Options: transport.Options{Model: "fixture", Effort: "xhigh", WireEffort: "high"}, CacheBreakpoints: true, CacheTTL: "1h"}
	rendered, err := provider.Request([]core.Segment{{Role: "system", JSON: json.RawMessage(`"system"`)}, {Role: "user", JSON: json.RawMessage(`[{"role":"user","content":"hello"}]`)}})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(rendered, &fields); err != nil {
		t.Fatal(err)
	}
	want, _ := textutil.EncodeJSON(map[string]string{"type": "ephemeral", "ttl": "1h"})
	if !bytes.Equal(fields["cache_control"], want) || !bytes.Contains(fields["output_config"], []byte(`"effort":"high"`)) {
		t.Fatal(string(rendered))
	}
}

// TestSharedContextBreakpoint protects the cache breakpoint after the shared project context. The projection gives a first message's shared context its own block, and the request marks that block so another conversation can read it from the cache. Only the marker differs from the stored segment, and it carries the request-level lifetime.
func TestSharedContextBreakpoint(t *testing.T) {
	payload, _ := textutil.EncodeJSON(storedMessage{Text: "context\n---\nUser request\nhello", Shared: len("context\n")})
	_, first, err := projection.For("anthropic").Event("user_message", payload)
	if err != nil {
		t.Fatal(err)
	}
	segments := []core.Segment{{Role: "system", JSON: json.RawMessage(`"system"`)}, {Role: "user", JSON: first}, {Role: "user", JSON: json.RawMessage(`[{"role":"user","content":[{"type":"text","text":"later"}]}]`)}}
	for _, ttl := range []string{"", "1h"} {
		provider := Provider{Options: transport.Options{Model: "fixture"}, CacheBreakpoints: true, CacheTTL: ttl}
		rendered, err := provider.Request(segments)
		if err != nil {
			t.Fatal(err)
		}
		marker, _ := textutil.EncodeJSON(transport.CacheControl(ttl))
		want := `"messages":[{"content":[{"cache_control":` + string(marker) + `,"text":"context\n","type":"text"},{"text":"---\nUser request\nhello","type":"text"}],"role":"user"},{"role":"user","content":[{"type":"text","text":"later"}]}]`
		if !bytes.Contains(rendered, []byte(want)) {
			t.Fatal(string(rendered))
		}
		provider.CacheBreakpoints = false
		if rendered, _ = provider.Request(segments); bytes.Contains(rendered, []byte("cache_control")) {
			t.Fatal("breakpoint without cache support", string(rendered))
		}
	}
}

// TestDialectAuthenticatesWithKeyHeader protects that requests authenticate with the API key header and the version header instead of a bearer token, and that the key never reaches the error text.
func TestDialectAuthenticatesWithKeyHeader(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/messages" || request.Header.Get("x-api-key") != "secret" || request.Header.Get("Authorization") != "" || request.Header.Get("anthropic-version") != "2023-06-01" {
			t.Error("incorrect Anthropic request", request.URL.Path, request.Header)
		}
		writer.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	provider := Provider{Options: transport.Options{URL: server.URL, Key: "secret", KeyEnv: "TEST_KEY"}}
	if _, err := provider.Send(context.Background(), dialect(false), core.Request{}, []byte(`{}`)); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal(err)
	}
}

// TestStructuredOutputField protects the native form of --schema on the Messages protocol: the schema goes in output_config.format next to the effort, because both share one object.
func TestStructuredOutputField(t *testing.T) {
	provider := Provider{Options: transport.Options{Model: "fixture", Effort: "low", Schema: json.RawMessage(`{"additionalProperties":false,"properties":{"answer":{"type":"boolean"}},"required":["answer"],"type":"object"}`)}}
	content, err := provider.Request([]core.Segment{{Role: "system", JSON: json.RawMessage(`"system"`)}, {Role: "user", JSON: json.RawMessage(`[{"role":"user","content":"hello"}]`)}})
	want := `"output_config":{"effort":"low","format":{"schema":` + `{"additionalProperties":false,"properties":{"answer":{"type":"boolean"}},"required":["answer"],"type":"object"}` + `,"type":"json_schema"}}`
	if err != nil || !bytes.Contains(content, []byte(want)) {
		t.Fatal(string(content), err)
	}
}

// TestHiddenOutputIsReported protects long thinking and long tool input from the stall limit: each of their deltas is reported as output, without text to show, while a ping is not.
func TestHiddenOutputIsReported(t *testing.T) {
	var reported []string
	stream := "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n" +
		"data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"hm\"}}\n\n" +
		"data: {\"type\":\"ping\"}\n\n" +
		"data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"t\",\"name\":\"bash\",\"input\":{}}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\"}}\n\n"
	// The stream stops early, so only what was reported until then matters.
	_, _ = (&Provider{}).Stream(strings.NewReader(stream), func(text string) { reported = append(reported, text) })
	if len(reported) != 4 || strings.Join(reported, "") != "" {
		t.Fatalf("reported %q, want two block starts and two deltas without text", reported)
	}
}

// TestUnknownDeltaTypes protects answers from a newer API: a delta type uio does not know is ignored in a text block, so the answer completes, but refused in a tool block, whose input is what runs.
func TestUnknownDeltaTypes(t *testing.T) {
	start := "data: {\"type\":\"message_start\",\"message\":{\"id\":\"newer\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n"
	stop := "data: {\"type\":\"content_block_stop\",\"index\":0}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n"
	text := start + "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"done\"}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"citations_delta\",\"citation\":{}}}\n\n" + stop
	turn, err := (&Provider{}).Stream(strings.NewReader(text), func(string) {})
	if err != nil || turn.Text != "done" || !bytes.Contains(turn.Raw, []byte(`"ignored_deltas":["citations_delta"]`)) {
		t.Fatal(turn.Text, string(turn.Raw), err)
	}
	tool := start + "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call\",\"name\":\"bash\",\"input\":{}}}\n\n" +
		"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"future_delta\",\"value\":\"x\"}}\n\n" + stop
	if _, err := (&Provider{}).Stream(strings.NewReader(tool), func(string) {}); err == nil {
		t.Fatal("an unknown delta in a tool block was accepted")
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
		stream := "data: {\"type\":\"message_start\",\"message\":{\"id\":\"a\",\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"" + detail + "},\"usage\":{\"output_tokens\":50}}\n\ndata: {\"type\":\"message_stop\"}\n\n"
		_, err := provider.Stream(strings.NewReader(stream), func(string) {})
		var limit *core.LimitError
		if !errors.As(err, &limit) || limit.Kind != want || limit.Usage == nil || limit.Usage.Input != 10 || limit.Usage.Output != 50 {
			t.Errorf("%q: %v", detail, err)
		}
	}
}
