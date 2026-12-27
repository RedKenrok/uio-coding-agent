package openairesponses

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/openaiauth"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// TestCapturedStreams protects the parsing of recorded provider streams: the replay equals the stored golden replay, validates, reports usage, and is identical however the stream is split into chunks.
func TestCapturedStreams(t *testing.T) {
	for _, name := range []string{"01-call", "02-result"} {
		content, err := os.ReadFile("../../../testdata/openai-responses/" + name + ".sse")
		if err != nil {
			t.Fatal(err)
		}
		provider := Provider{Options: transport.Options{Model: "gpt-6-sol", ResponseBytes: 8 << 20}}
		turn, err := provider.Stream(bytes.NewReader(content), func(string) {})
		if err != nil {
			t.Fatal(err)
		}
		if err = projection.For(core.ProtocolResponses).Validate(turn); err != nil {
			t.Fatal(err)
		}
		expected, err := os.ReadFile("../../../testdata/openai-responses/" + name + ".replay.json")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(turn.Replay, bytes.TrimSpace(expected)) {
			t.Fatal("captured replay changed")
		}
		if turn.Usage.Input <= 0 || turn.Usage.Cached == nil {
			t.Fatal("usage absent")
		}
		for chunk := 1; chunk <= 64; chunk++ {
			split, err := provider.Stream(fragmented{bytes.NewReader(content), chunk}, func(string) {})
			if err != nil || !bytes.Equal(split.Replay, turn.Replay) {
				t.Fatalf("captured stream chunk %d: %v", chunk, err)
			}
		}
	}
}

// fragmented returns at most size bytes per Read, so a stream can be split at every position.
type fragmented struct {
	source io.Reader
	size   int
}

// TestMissingCredentialsIdentifyAuthentication protects that a missing credential names the right remedy for the selected provider: an API key variable, or a ChatGPT sign-in, and never the other one.
func TestMissingCredentialsIdentifyAuthentication(t *testing.T) {
	for _, testCase := range []struct {
		name         string
		provider     Provider
		want         string
		mustNotRefer string
	}{
		{"api", Provider{Options: transport.Options{ProviderName: "openai", URL: "https://api.openai.com/v1", KeyEnv: "OPENAI_API_KEY"}}, "select --model chatgpt/MODEL_ID", "run uio login"},
		{"subscription", Provider{Subscription: true}, "chatgpt credentials unavailable: not signed in", "OPENAI_API_KEY"},
		{"custom", Provider{Options: transport.Options{ProviderName: "custom", KeyEnv: "CUSTOM_API_KEY"}}, "set CUSTOM_API_KEY", "chatgpt"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := testCase.provider.Next(context.Background(), core.Request{}, func(string) {})
			if err == nil || !strings.Contains(err.Error(), testCase.want) || strings.Contains(err.Error(), testCase.mustNotRefer) {
				t.Fatalf("unexpected credential remedy: %v", err)
			}
		})
	}
}

// Read passes through at most one chunk of the underlying data.
func (reader fragmented) Read(buffer []byte) (int, error) {
	return reader.source.Read(buffer[:min(len(buffer), reader.size)])
}

// TestCancelledCapturedStream protects that a stream cut off before completion is refused instead of producing a partial turn.
func TestCancelledCapturedStream(t *testing.T) {
	content, _ := os.ReadFile("../../../testdata/openai-responses/03-cancel.sse")
	provider := Provider{}
	if _, err := provider.Stream(bytes.NewReader(content), func(string) {}); err == nil {
		t.Fatal("accepted incomplete response")
	}
}

// TestRequestFrozenBytes protects the request bytes: HTML characters are not escaped, nothing is stored server-side, encrypted reasoning is requested, and the subscription endpoint receives no output limit.
func TestRequestFrozenBytes(t *testing.T) {
	provider := Provider{Options: transport.Options{Model: "gpt-6-sol", MaxOutput: 1024, Tools: true}}
	segments := []core.Segment{{Role: "system", JSON: json.RawMessage(`{"system":"<>&"}`)}, {Role: "user", JSON: json.RawMessage(`[{"role":"user","content":"<>&"}]`)}}
	content, err := provider.Request(core.Request{Segments: segments, CacheKey: "uio:abc:1"})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(content, []byte(`\u003c`)) {
		t.Fatal("HTML escaped")
	}
	if !bytes.Contains(content, []byte(`"store":false`)) || !bytes.Contains(content, []byte(`reasoning.encrypted_content`)) {
		t.Fatal(string(content))
	}
	provider.Subscription = true
	content, err = provider.Request(core.Request{Segments: segments})
	if err != nil || bytes.Contains(content, []byte("max_output_tokens")) {
		t.Fatal("unsupported subscription parameter")
	}
}

// TestEffortMappingKeepsConversationChoice protects that the wire effort is sent while the conversation's own effort choice is left unchanged.
func TestEffortMappingKeepsConversationChoice(t *testing.T) {
	provider := Provider{Options: transport.Options{Model: "fixture", Effort: "xhigh", WireEffort: "high"}}
	content, err := provider.Request(core.Request{Segments: []core.Segment{{Role: "system", JSON: json.RawMessage(`"system"`)}, {Role: "user", JSON: json.RawMessage(`[{"role":"user","content":"hello"}]`)}}})
	if err != nil || !bytes.Contains(content, []byte(`"effort":"high"`)) || provider.Effort != "xhigh" {
		t.Fatal(string(content), err)
	}
}

// TestRetryAndSecretErrors protects the retry after a rate limit and that an error body echoing the key never reaches the error text.
func TestRetryAndSecretErrors(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls++
		if calls == 1 {
			writer.Header().Set("Retry-After", "0")
			writer.WriteHeader(http.StatusTooManyRequests)
			return
		}
		content, _ := textutil.EncodeJSON(map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed", "output": []any{map[string]any{"type": "message", "content": []any{map[string]string{"type": "output_text", "text": "hello"}}}}, "usage": map[string]int{"input_tokens": 1, "output_tokens": 2}}})
		if _, err := writer.Write(append(append([]byte("data: "), content...), []byte("\n\n")...)); err != nil {
			t.Fatal(err)
		}
	}))
	defer server.Close()
	provider := Provider{Options: transport.Options{URL: server.URL, Key: "secret", MaxOutput: 10}}
	if _, err := provider.Next(context.Background(), core.Request{}, func(string) {}); err != nil || calls != 2 {
		t.Fatal(err, calls)
	}
	server.Config.Handler = http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusBadRequest)
		if _, err := writer.Write([]byte(`{"error":{"message":"secret"}}`)); err != nil {
			t.Fatal(err)
		}
	})
	if _, err := provider.Next(context.Background(), core.Request{}, func(string) {}); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal(err)
	}
}

// TestPlanUsageErrors protects OpenAI's recovery rules for ChatGPT plan usage: a usage limit stops after one request instead of being retried, keeps the request ID support asks for, and is recognized when it arrives inside a stream, as the recorded real limit did. An API key run keeps the ordinary rate-limit retry for the same status.
func TestPlanUsageErrors(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls++
		writer.Header().Set("Retry-After", "0")
		writer.Header().Set("X-Request-Id", "req_123")
		writer.WriteHeader(http.StatusTooManyRequests)
		if _, err := writer.Write([]byte(`{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"limit"}}`)); err != nil {
			t.Fatal(err)
		}
	}))
	defer server.Close()
	provider := Provider{Options: transport.Options{URL: server.URL, Key: "token"}, Subscription: true}
	_, err := provider.Next(context.Background(), core.Request{}, func(string) {})
	if !errors.Is(err, openaiauth.ErrPlanUsageLimit) || calls != 1 || !strings.Contains(err.Error(), "request req_123") {
		t.Fatal(err, calls)
	}
	calls = 0
	apiKey := Provider{Options: transport.Options{URL: server.URL, Key: "key", MaxOutput: 10}}
	if _, err = apiKey.Next(context.Background(), core.Request{}, func(string) {}); errors.Is(err, openaiauth.ErrPlanUsageLimit) || calls != 3 {
		t.Fatal("API key run lost its rate-limit retries", err, calls)
	}
	// A real limit arrived as an error event inside a successful stream, with the request ID only in the response headers.
	body, err := os.ReadFile("../../../testdata/openai-responses/subscription-usage-limit.sse")
	if err != nil {
		t.Fatal(err)
	}
	headersFile, err := os.ReadFile("../../../testdata/openai-responses/subscription-usage-limit.headers.json")
	if err != nil {
		t.Fatal(err)
	}
	var recorded struct{ Headers http.Header }
	if err = json.Unmarshal(headersFile, &recorded); err != nil {
		t.Fatal(err)
	}
	server.Config.Handler = http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		maps.Copy(writer.Header(), recorded.Headers)
		if _, err := writer.Write(body); err != nil {
			t.Fatal(err)
		}
	})
	if _, err = provider.Next(context.Background(), core.Request{}, func(string) {}); !errors.Is(err, openaiauth.ErrPlanUsageLimit) || !strings.Contains(err.Error(), "request req_0123456789abcdef0123456789abcdef") {
		t.Fatal("recorded stream failure not recognized", err)
	}
}

// TestFailureAfterDeltaDoesNotRetry protects that a failure after visible text was streamed is not retried, since a retry would repeat output the user already saw.
func TestFailureAfterDeltaDoesNotRetry(t *testing.T) {
	requestCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requestCount++
		if _, err := writer.Write([]byte("data: {\"type\":\"response.output_text.delta\",\"delta\":\"visible\"}\n\ndata: {\"type\":\"response.failed\"}\n\n")); err != nil {
			t.Fatal(err)
		}
	}))
	defer server.Close()
	provider := Provider{Options: transport.Options{URL: server.URL, Key: "key"}}
	text := ""
	_, err := provider.Next(context.Background(), core.Request{}, func(fragment string) { text += fragment })
	if err == nil || requestCount != 1 || text != "visible" {
		t.Fatal(err, requestCount, text)
	}
}

// TestContextLimit protects that a request larger than the context window is refused before anything is sent.
func TestContextLimit(t *testing.T) {
	provider := Provider{Options: transport.Options{Key: "key", MaxOutput: 20, ContextWindow: 30}}
	_, err := provider.Next(context.Background(), core.Request{}, func(string) {})
	var limit *core.LimitError
	if !errors.As(err, &limit) {
		t.Fatal(err)
	}
}

// TestGoldenRequest compares the rendered request with the golden file, so any change to the request bytes is deliberate.
func TestGoldenRequest(t *testing.T) {
	provider := Provider{Options: transport.Options{Model: "gpt-6-sol", MaxOutput: 1024, Tools: true}}
	segments := []core.Segment{{Role: "system", JSON: json.RawMessage(`{"system":"<>&"}`)}, {Role: "user", JSON: json.RawMessage(`[{"role":"user","content":"<>&"}]`)}}
	got, err := provider.Request(core.Request{Segments: segments, CacheKey: "uio:abc:1"})
	if err != nil {
		t.Fatal(err)
	}
	expected, err := os.ReadFile("../../../testdata/openai-responses/request.golden.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, bytes.TrimSpace(expected)) {
		t.Fatalf("golden request differs: %s", got)
	}
}

// TestCacheKeyRoutesRequests protects where the cache key is sent: the subscription endpoint gets it as a session header and a body field, the API only in the body, and a request without a conversation sends none.
func TestCacheKeyRoutesRequests(t *testing.T) {
	var sessions []string
	var bodies [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		sessions = append(sessions, request.Header.Get("session_id"))
		content, _ := io.ReadAll(request.Body)
		bodies = append(bodies, content)
		event, _ := textutil.EncodeJSON(map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed", "output": []any{map[string]any{"type": "message", "content": []any{map[string]string{"type": "output_text", "text": "hello"}}}}, "usage": map[string]int{"input_tokens": 1, "output_tokens": 2}}})
		_, _ = writer.Write(append(append([]byte("data: "), event...), []byte("\n\n")...))
	}))
	defer server.Close()
	segments := []core.Segment{{Role: "system", JSON: json.RawMessage(`"system"`)}, {Role: "user", JSON: json.RawMessage(`[{"role":"user","content":"hello"}]`)}}
	for _, testCase := range []struct {
		provider Provider
		key      string
	}{
		{Provider{Options: transport.Options{URL: server.URL, Key: "token", MaxOutput: 10}, Subscription: true}, "uio:abc:1"},
		{Provider{Options: transport.Options{URL: server.URL, Key: "key", MaxOutput: 10}}, "uio:abc:1"},
		{Provider{Options: transport.Options{URL: server.URL, Key: "token", MaxOutput: 10}, Subscription: true}, ""},
	} {
		if _, err := testCase.provider.Next(context.Background(), core.Request{Segments: segments, CacheKey: testCase.key}, func(string) {}); err != nil {
			t.Fatal(err)
		}
	}
	if sessions[0] != "uio:abc:1" || sessions[1] != "" || sessions[2] != "" {
		t.Fatalf("session headers %q", sessions)
	}
	if !bytes.Contains(bodies[0], []byte(`"prompt_cache_key":"uio:abc:1"`)) || !bytes.Contains(bodies[1], []byte(`"prompt_cache_key":"uio:abc:1"`)) || bytes.Contains(bodies[2], []byte("prompt_cache_key")) {
		t.Fatal("a request without a conversation must not send a cache key")
	}
}

// FuzzStream checks that the OpenAI Responses SSE stream parser never panics on arbitrary input.
func FuzzStream(f *testing.F) {
	content, _ := os.ReadFile("../../../testdata/openai-responses/01-text.sse")
	f.Add(content)
	f.Add([]byte("data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":1,\"output_tokens\":2}}}\n\n"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, content []byte) {
		provider := Provider{Options: transport.Options{ResponseBytes: 65536}}
		// Arbitrary fuzz input can be invalid; the property under test is that parsing does not panic.
		_, _ = provider.Stream(bytes.NewReader(content), func(string) {})
	})
}

// TestStructuredOutputField protects the native form of --schema on the Responses protocol: the schema goes in text.format as a strict json_schema, and a request without a schema has no text field.
func TestStructuredOutputField(t *testing.T) {
	provider := Provider{Options: transport.Options{Model: "fixture", Schema: json.RawMessage(`{"additionalProperties":false,"properties":{"answer":{"type":"boolean"}},"required":["answer"],"type":"object"}`)}}
	segments := []core.Segment{{Role: "system", JSON: json.RawMessage(`"system"`)}, {Role: "user", JSON: json.RawMessage(`[{"role":"user","content":"hello"}]`)}}
	content, err := provider.Request(core.Request{Segments: segments})
	want := `"text":{"format":{"name":"final_answer","schema":` + `{"additionalProperties":false,"properties":{"answer":{"type":"boolean"}},"required":["answer"],"type":"object"}` + `,"strict":true,"type":"json_schema"}}`
	if err != nil || !bytes.Contains(content, []byte(want)) {
		t.Fatal(string(content), err)
	}
	provider.Schema = nil
	if content, err = provider.Request(core.Request{Segments: segments}); err != nil || bytes.Contains(content, []byte(`"text":`)) {
		t.Fatal(string(content), err)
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
		stream := "data: {\"type\":\"response.incomplete\",\"response\":{\"incomplete_details\":{\"reason\":\"max_output_tokens\"" + detail + "},\"usage\":{\"input_tokens\":10,\"output_tokens\":50}}}\n\n"
		_, err := provider.Stream(strings.NewReader(stream), func(string) {})
		var limit *core.LimitError
		if !errors.As(err, &limit) || limit.Kind != want || limit.Usage == nil || limit.Usage.Input != 10 || limit.Usage.Output != 50 {
			t.Errorf("%q: %v", detail, err)
		}
	}
	// Next to another reason, the field says nothing about a full output.
	provider := Provider{}
	_, err := provider.Stream(strings.NewReader("data: {\"type\":\"response.incomplete\",\"response\":{\"incomplete_details\":{\"reason\":\"content_filter\",\"oiu_stop_detail\":\"loop\"}}}\n\n"), func(string) {})
	var limit *core.LimitError
	if err == nil || errors.As(err, &limit) {
		t.Error(err)
	}
}
