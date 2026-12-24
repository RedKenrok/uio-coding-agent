package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestDisabledToolsDoNotReserveToolOutput protects the context check: room for tool output is reserved only when tools are enabled, so a request that fits without tools is not refused.
func TestDisabledToolsDoNotReserveToolOutput(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests++
		_, _ = io.Copy(io.Discard, request.Body)
		_, _ = io.WriteString(writer, "ok")
	}))
	defer server.Close()
	body := []byte(`{}` + strings.Repeat(" ", 948))
	// The loop attaches its token estimate; 950 tokens leave room for the output ceiling of 20 but not for the 100 that tool output needs.
	request := core.Request{Estimate: 950}
	ctx := context.Background()
	options := Options{URL: server.URL, ContextWindow: 1000, MaxOutput: 20, Tools: true}
	_, err := options.Send(ctx, Dialect{Path: "/test"}, request, body)
	var limit *core.LimitError
	if !errors.As(err, &limit) || requests != 0 {
		t.Fatal("room for tool output was not reserved", requests, err)
	}
	options.Tools = false
	response, err := options.Send(ctx, Dialect{Path: "/test"}, request, body)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if requests != 1 {
		t.Fatal("tool-free request refused or repeated", requests)
	}
}

// TestRetryAuthAndRedaction protects the retry after a rate limit, the credential header of both dialect styles, and that an error body echoing the key never reaches the error text.
func TestRetryAuthAndRedaction(t *testing.T) {
	custom := func(header http.Header, key string) { header.Set("X-Key", key) }
	for _, testCase := range []struct {
		name      string
		authorize func(http.Header, string)
	}{{"bearer", nil}, {"custom", custom}} {
		t.Run(testCase.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				calls++
				if testCase.authorize != nil {
					if request.Header.Get("X-Key") != "secret" || request.Header.Get("Authorization") != "" {
						t.Error("incorrect custom credentials")
					}
				} else if request.Header.Get("Authorization") != "Bearer secret" {
					t.Error("incorrect bearer credentials")
				}
				if calls == 1 {
					writer.Header().Set("Retry-After", "0")
					writer.WriteHeader(http.StatusTooManyRequests)
					return
				}
				writer.WriteHeader(http.StatusBadRequest)
				if _, err := writer.Write([]byte(`{"error":{"message":"secret echoed"}}`)); err != nil {
					t.Fatal(err)
				}
			}))
			defer server.Close()
			options := Options{URL: server.URL, Key: "secret", KeyEnv: "TEST_KEY"}
			_, err := options.Send(context.Background(), Dialect{Path: "/test", Authorize: testCase.authorize}, core.Request{}, []byte(`{}`))
			if calls != 2 || err == nil || strings.Contains(err.Error(), "secret") {
				t.Fatal(calls, err)
			}
		})
	}
}

// TestMissingCredentialRemedy protects that a missing credential is reported with its remedy before the request is rendered.
func TestMissingCredentialRemedy(t *testing.T) {
	for _, testCase := range []struct {
		options Options
		dialect Dialect
		want    string
	}{
		{Options{KeyEnv: "TEST_KEY"}, Dialect{}, "set TEST_KEY"},
		{Options{}, Dialect{RequireKey: true}, "provider credentials unavailable"},
		{Options{KeyEnv: "TEST_KEY"}, Dialect{MissingKey: errors.New("sign in first")}, "sign in first"},
	} {
		rendered := false
		_, err := testCase.options.Run(context.Background(), testCase.dialect, core.Request{}, func() ([]byte, error) { rendered = true; return nil, nil }, nil, nil)
		if err == nil || !strings.Contains(err.Error(), testCase.want) || rendered {
			t.Fatal(testCase.want, err, rendered)
		}
	}
}

// TestTypedLimitsAndReasoningRejection protects the mapping of provider rejections to the typed context and reasoning errors that the run loop handles.
func TestTypedLimitsAndReasoningRejection(t *testing.T) {
	for _, code := range []string{"invalid_reasoning", "context_length_exceeded"} {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.WriteHeader(http.StatusBadRequest)
			if _, err := writer.Write([]byte(`{"error":{"code":"` + code + `"}}`)); err != nil {
				t.Fatal(err)
			}
		}))
		options := Options{URL: server.URL}
		_, err := options.Send(context.Background(), Dialect{Path: "/test"}, core.Request{}, []byte(`{}`))
		server.Close()
		var reasoning *core.ReasoningError
		var limit *core.LimitError
		if code == "invalid_reasoning" && !errors.As(err, &reasoning) || code == "context_length_exceeded" && !errors.As(err, &limit) {
			t.Fatal(code, err)
		}
	}
	// Anthropic reports a changed or misplaced compaction block in a nested details object.
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.WriteHeader(http.StatusBadRequest)
		_, _ = writer.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad block","details":{"error_code":"compaction_signature_invalid"}}}`))
	}))
	defer server.Close()
	_, err := Options{URL: server.URL}.Send(context.Background(), Dialect{Path: "/test"}, core.Request{}, []byte(`{}`))
	var rejected *core.ReasoningError
	if !errors.As(err, &rejected) || !rejected.Checkpoint {
		t.Fatal(err)
	}
}

// TestErrorTypeCodeAndMessage protects what a failed request reports from the error body: the provider's error type and code when they are short identifiers, nothing from a code that is long, odd or not a string, and the message on one line, redacted and cut short. Gemini's list-wrapped body with a status gives the status as the type.
func TestErrorTypeCodeAndMessage(t *testing.T) {
	for _, testCase := range []struct{ body, want string }{
		{`{"type":"error","error":{"type":"invalid_request_error","message":"unknown\nparameter"}}`, "provider HTTP 400 (invalid_request_error): unknown parameter"},
		{`{"error":{"message":"model gpt-x does not exist","type":"BadRequestError","param":null,"code":"model.not_found"}}`, "provider HTTP 400 (BadRequestError, model.not_found): model gpt-x does not exist"},
		{`{"error":{"message":"token=abcdefgh12345678 refused","type":"BadRequestError","code":400}}`, "provider HTTP 400 (BadRequestError): token=[redacted] refused"},
		{`{"error":{"message":"` + strings.Repeat("long ", 60) + `"}}`, "provider HTTP 400: " + strings.TrimSpace(strings.Repeat("long ", 48)) + "..."},
		{`{"error":{"type":"same","code":"same"}}`, "provider HTTP 400 (same)"},
		{`{"error":{"type":"has spaces in it","code":"` + strings.Repeat("a", 65) + `"}}`, "provider HTTP 400"},
		{`{"error":{"code":"quote\"d"}}`, "provider HTTP 400"},
		{`[{"error":{"code":400,"message":"x","status":"INVALID_ARGUMENT"}}]`, "provider HTTP 400 (INVALID_ARGUMENT): x"},
		{`not json at all`, "provider HTTP 400"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = writer.Write([]byte(testCase.body))
		}))
		_, err := (Options{URL: server.URL}).Send(context.Background(), Dialect{Path: "/test"}, core.Request{}, []byte(`{}`))
		server.Close()
		if err == nil || err.Error() != testCase.want {
			t.Errorf("%s: got %v, want %s", testCase.body, err, testCase.want)
		}
	}
}

// TestTransportFailurePreservesSanitizedCause protects that a transport error keeps its reason while the endpoint, credentials and query values are removed.
func TestTransportFailurePreservesSanitizedCause(t *testing.T) {
	options := Options{URL: "https://user:password@example.test/api?token=query-secret", Key: "key-secret"}
	cause := options.sanitizedCause(errors.New("dial failed for https://user:password@example.test/api?token=query-secret using key-secret"))
	if !strings.Contains(cause.Error(), "dial failed") {
		t.Fatal(cause)
	}
	for _, secret := range []string{"password", "query-secret", "key-secret", "example.test"} {
		if strings.Contains(cause.Error(), secret) {
			t.Fatalf("secret survived: %v", cause)
		}
	}
}

// TestRedirectDoesNotForwardPrompt protects the rule that a redirect is an error and never carries the credential or the conversation to another address.
func TestRedirectDoesNotForwardPrompt(t *testing.T) {
	forwarded := 0
	target := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) { forwarded++ }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Location", target.URL)
		writer.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	options := Options{URL: origin.URL, Key: "private"}
	if _, err := options.Send(context.Background(), Dialect{Path: "/test"}, core.Request{}, []byte(`{"prompt":"private"}`)); err == nil {
		t.Fatal("redirect accepted")
	}
	if forwarded != 0 {
		t.Fatal("forwarded conversation", forwarded)
	}
}

// TestLongRetryAfterFailsAtOnce protects a run from waiting out a long rate limit: a Retry-After above 30 seconds ends the request after one attempt as a rate limit, and the backoff without a Retry-After stays within its bounds.
func TestLongRetryAfterFailsAtOnce(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls++
		writer.Header().Set("Retry-After", "120")
		writer.WriteHeader(529)
	}))
	defer server.Close()
	_, err := (Options{URL: server.URL}).Send(context.Background(), Dialect{Path: "/test"}, core.Request{}, []byte(`{}`))
	var failure *core.ProviderError
	if !errors.As(err, &failure) || failure.Cause != core.CauseProviderRateLimit || calls != 1 || !strings.Contains(err.Error(), "2m0s") {
		t.Fatal(calls, err)
	}
	for attempt, bounds := range [][2]time.Duration{{3 * time.Second, 5 * time.Second}, {9 * time.Second, 15 * time.Second}} {
		for range 100 {
			if delay := backoff(attempt); delay < bounds[0] || delay >= bounds[1] {
				t.Fatal(attempt, delay)
			}
		}
	}
}

// TestInsufficientMemoryWithoutRetryAfterFailsAtOnce protects against blindly retrying a local GPU out-of-memory error while still retrying when Retry-After is present.
func TestInsufficientMemoryWithoutRetryAfterFailsAtOnce(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls++
		writer.WriteHeader(http.StatusServiceUnavailable)
		_, _ = writer.Write([]byte(`{"error":{"type":"server_error","code":"insufficient_memory","message":"GPU OOM"}}`))
	}))
	defer server.Close()
	_, err := (Options{URL: server.URL}).Send(context.Background(), Dialect{Path: "/test"}, core.Request{}, []byte(`{}`))
	if err == nil || calls != 1 || !strings.Contains(err.Error(), "insufficient_memory") {
		t.Fatalf("calls=%d err=%v, want 1 call with insufficient_memory error", calls, err)
	}

	retryCalls := 0
	retryServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		retryCalls++
		if retryCalls == 1 {
			writer.Header().Set("Retry-After", "0")
			writer.WriteHeader(http.StatusServiceUnavailable)
			_, _ = writer.Write([]byte(`{"error":{"type":"server_error","code":"insufficient_memory","message":"shedding caches"}}`))
			return
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer retryServer.Close()
	response, err := (Options{URL: retryServer.URL}).Send(context.Background(), Dialect{Path: "/test"}, core.Request{}, []byte(`{}`))
	if err != nil || retryCalls != 2 {
		t.Fatalf("retryCalls=%d err=%v, want 2 calls and success", retryCalls, err)
	}
	_ = response.Body.Close()
}

// TestPhysicalAttemptObserversPrecedeHTTPAndRetainKnownRetryUsage protects that every attempt is recorded before the HTTP call, that a refused record stops the request, and that usage reported by a failed attempt is kept.
func TestPhysicalAttemptObserversPrecedeHTTPAndRetainKnownRetryUsage(t *testing.T) {
	calls, started := 0, 0
	outcomes := []core.AttemptResult{}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls++
		if started != calls {
			t.Error("HTTP preceded durable admission")
		}
		if calls == 1 {
			writer.Header().Set("Retry-After", "0")
			writer.WriteHeader(http.StatusServiceUnavailable)
			_, _ = writer.Write([]byte(`{"usage":{"prompt_tokens":11,"completion_tokens":3}}`))
			return
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	journal := core.Request{Attempts: core.AttemptObserver{
		Begin: func(_ context.Context, ordinal int) (int64, error) { started++; return int64(ordinal), nil },
		End: func(_ context.Context, _ int64, result core.AttemptResult) error {
			outcomes = append(outcomes, result)
			return nil
		},
	}}
	response, err := (Options{URL: server.URL}).Send(context.Background(), Dialect{Path: "/test", Usage: UsageFields{Input: "prompt_tokens", Output: "completion_tokens"}}, journal, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if calls != 2 || len(outcomes) != 2 || outcomes[0].Status != "failed" || outcomes[0].Usage.Input != 11 || outcomes[0].Usage.Output != 3 || outcomes[1].Status != "awaiting_usage" || outcomes[1].Usage.Known() {
		t.Fatal(calls, outcomes)
	}
	refused := core.Request{Attempts: core.AttemptObserver{Begin: func(context.Context, int) (int64, error) { return 0, errors.New("refused") }, End: func(context.Context, int64, core.AttemptResult) error { return nil }}}
	if _, err := (Options{URL: server.URL}).Send(context.Background(), Dialect{Path: "/test"}, refused, nil); err == nil || calls != 2 {
		t.Fatal("refused request reached HTTP", calls, err)
	}
}

// TestStreamFailureKeepsProviderMessage protects the stream failure text: the provider's message survives as one bounded line with secrets removed.
func TestStreamFailureKeepsProviderMessage(t *testing.T) {
	options := Options{Key: "provider-secret", URL: "https://endpoint.test"}
	err := options.StreamFailure("test", "Overloaded:\n retry with provider-secret at https://endpoint.test "+strings.Repeat("x", 400))
	if !strings.HasPrefix(err.Error(), "test stream failed: Overloaded: retry with [redacted]") || strings.Contains(err.Error(), "endpoint.test") || len(err.Error()) > 340 {
		t.Fatal(err)
	}
	if options.StreamFailure("test", "").Error() != "test stream failed" {
		t.Fatal("empty message")
	}
}

// TestContextCheckEstimatesTokensFromBytes protects the fallback estimate. Without an estimate from the loop, the check estimates tokens from the request's bytes with the density of the model's tokenizer, three tenths for o200k. Comparing the bytes themselves with the window refused a 2,800-byte request for a 1,000-token window although it holds about 840 tokens.
func TestContextCheckEstimatesTokensFromBytes(t *testing.T) {
	options := Options{ContextWindow: 1000, Density: core.O200kTokens}
	if err := options.CheckContext(0, 2800); err != nil {
		t.Fatal("refused a request that fits", err)
	}
	var limit *core.LimitError
	if err := options.CheckContext(0, 3400); !errors.As(err, &limit) || limit.Kind != core.LimitContext {
		t.Fatal("accepted a request of about 1,020 tokens", err)
	}
	if err := options.CheckContext(1001, 10); !errors.As(err, &limit) {
		t.Fatal("ignored the loop's estimate", err)
	}
}

// TestContextOverflowFromEveryBackend protects overflow compaction for the servers that word the error their own way: each recorded error body in testdata/provider-errors/overflow ends the request with the context limit, which the run loop answers by compacting.
func TestContextOverflowFromEveryBackend(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "..", "..", "testdata", "provider-errors", "overflow", "*.json"))
	if err != nil || len(paths) < 5 {
		t.Fatal(paths, err)
	}
	for _, path := range paths {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = writer.Write(body)
		}))
		_, err = (Options{URL: server.URL}).Send(context.Background(), Dialect{Path: "/test"}, core.Request{}, []byte(`{}`))
		server.Close()
		var limit *core.LimitError
		if !errors.As(err, &limit) || limit.Kind != core.LimitContext {
			t.Errorf("%s: %v", filepath.Base(path), err)
		}
	}
}

// TestConnectionResetBeforeHeadersIsRetried protects a request whose connection breaks before the response starts, as a stale keep-alive connection does: the attempt is recorded as failed, the caller is told about the retry, and the next attempt completes.
func TestConnectionResetBeforeHeadersIsRetried(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			connection, _, err := writer.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			// A zero linger time makes the close send a reset instead of an orderly end.
			if tcp, ok := connection.(*net.TCPConn); ok {
				_ = tcp.SetLinger(0)
			}
			_ = connection.Close()
			return
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	var retries []string
	var statuses []string
	attempts := core.AttemptObserver{
		Begin: func(context.Context, int) (int64, error) { return int64(len(statuses) + 1), nil },
		End: func(_ context.Context, _ int64, result core.AttemptResult) error {
			statuses = append(statuses, result.Status)
			return nil
		},
	}
	options := Options{URL: server.URL, Retrying: func(reason string, _ time.Duration, next, total int) {
		retries = append(retries, fmt.Sprintf("%s %d/%d", reason, next, total))
	}}
	response, err := options.Send(context.Background(), Dialect{Path: "/test"}, core.Request{Attempts: attempts}, []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if calls != 2 || len(retries) != 1 || !strings.Contains(retries[0], "the connection to the provider failed") || !strings.HasSuffix(retries[0], "2/3") || len(statuses) != 2 || statuses[0] != "failed" {
		t.Fatal(calls, retries, statuses)
	}
}

// TestRequestIDCapturedOnCompletedAndFailedAttempts protects extraction of provider request IDs across OpenAI (x-request-id), Anthropic (request-id), oiu (X-Request-Id) and ChatGPT (x-oai-request-id) headers, ignoring unsafe or absent values.
func TestRequestIDCapturedOnCompletedAndFailedAttempts(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		headerName string
		value      string
		statusCode int
		wantID     string
	}{
		{"openai lowercase header on success", "x-request-id", "req_openai_1", http.StatusOK, "req_openai_1"},
		{"anthropic header on success", "request-id", "req_anthropic_2", http.StatusOK, "req_anthropic_2"},
		{"oiu canonical header on failure", "X-Request-Id", "req_oiu_3", http.StatusBadRequest, "req_oiu_3"},
		{"chatgpt subscription header on failure", "x-oai-request-id", "req_oai_4", http.StatusBadRequest, "req_oai_4"},
		{"missing header stores nothing", "", "", http.StatusOK, ""},
		{"unsafe header value is ignored", "X-Request-Id", "bad value\nwith newline", http.StatusBadRequest, ""},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if testCase.headerName != "" {
					writer.Header()[testCase.headerName] = []string{testCase.value}
				}
				writer.WriteHeader(testCase.statusCode)
				if testCase.statusCode != http.StatusOK {
					_, _ = writer.Write([]byte(`{"error":{"type":"invalid_request_error","message":"bad request"}}`))
				}
			}))
			defer server.Close()
			var recorded core.AttemptResult
			request := core.Request{Attempts: core.AttemptObserver{
				Begin: func(context.Context, int) (int64, error) { return 1, nil },
				End: func(_ context.Context, _ int64, result core.AttemptResult) error {
					recorded = result
					return nil
				},
			}}
			options := Options{Client: server.Client(), URL: server.URL}
			response, err := options.Send(context.Background(), Dialect{Path: "/v1/responses"}, request, []byte(`{}`))
			if response != nil {
				_ = response.Body.Close()
			}
			if recorded.ProviderRequestID != testCase.wantID {
				t.Fatalf("recorded provider request ID %q, want %q", recorded.ProviderRequestID, testCase.wantID)
			}
			if testCase.statusCode != http.StatusOK {
				var providerError *core.ProviderError
				if !errors.As(err, &providerError) || providerError.RequestID != testCase.wantID {
					t.Fatalf("provider error request ID: err=%v, want %q", err, testCase.wantID)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestMemoryPressureRetriesAfterPartialOutputAndExhaustsToExit9 protects retries on memory_pressure stream errors: even after partial output has arrived, transport retries up to core.PhysicalAttempts with backoff and exits with CauseProviderUnavailable (exit 9) once attempts are exhausted.
func TestMemoryPressureRetriesAfterPartialOutputAndExhaustsToExit9(t *testing.T) {
	savedBackoff := retryBackoff
	retryBackoff = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { retryBackoff = savedBackoff })

	for _, failAll := range []bool{false, true} {
		attempts := 0
		var recordedStatuses []string
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			attempts++
			writer.WriteHeader(http.StatusOK)
			_, _ = writer.Write([]byte("ok"))
		}))
		defer server.Close()
		options := Options{Client: server.Client(), URL: server.URL}
		request := core.Request{Attempts: core.AttemptObserver{
			Begin: func(context.Context, int) (int64, error) { return int64(attempts + 1), nil },
			End: func(_ context.Context, _ int64, result core.AttemptResult) error {
				recordedStatuses = append(recordedStatuses, result.Status)
				return nil
			},
		}}
		turn, err := options.Run(context.Background(), Dialect{Path: "/v1/chat/completions"}, request, func() ([]byte, error) { return []byte(`{}`), nil }, func(string) {}, func(body io.Reader, delta func(string)) (core.Turn, error) {
			delta("partial answer")
			if failAll || attempts == 1 {
				return core.Turn{}, MemoryPressureError()
			}
			return core.Turn{Text: "final answer"}, nil
		})
		if failAll {
			var providerError *core.ProviderError
			if !errors.As(err, &providerError) || providerError.Cause != core.CauseProviderUnavailable || providerError.ExitCode() != core.ExitProviderRetry || attempts != core.PhysicalAttempts {
				t.Fatalf("expected exit 9 after %d attempts: err=%v attempts=%d", core.PhysicalAttempts, err, attempts)
			}
		} else if err != nil || turn.Text != "final answer" || attempts != 2 {
			t.Fatalf("expected recovery on attempt 2: turn=%+v err=%v attempts=%d statuses=%v", turn, err, attempts, recordedStatuses)
		}
	}
}
