package e2e

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/summary"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// fidelityServer speaks openai-chat, openai-responses or anthropic so compaction fidelity tests can verify exact wire bytes across all three protocols.
type fidelityServer struct {
	server    *httptest.Server
	protocol  string
	mutex     sync.Mutex
	requests  []string
	failNext  int
	overflowN int
	turnCount int
}

// newFidelityServer starts a recording HTTP endpoint for the requested protocol. Summary requests return a fixed summary document that never quotes attachments.
func newFidelityServer(t *testing.T, protocol string) *fidelityServer {
	t.Helper()
	endpoint := &fidelityServer{protocol: protocol}
	endpoint.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		raw := string(body)
		endpoint.mutex.Lock()
		endpoint.requests = append(endpoint.requests, raw)
		failStatus := endpoint.failNext
		if failStatus != 0 {
			endpoint.failNext = 0
		}
		shouldOverflow := false
		if events, ok := findContinuationEvents(raw); ok {
			endpoint.mutex.Unlock()
			document := summary.Reply{
				Document: summary.Document{
					Schema:        1,
					Objective:     "Fixed summary without quoting attachments.",
					Constraints:   []string{},
					Completed:     []string{},
					Decisions:     []string{},
					Pending:       []string{},
					Uncertainties: []string{},
				},
				References: events,
			}
			encoded, _ := textutil.EncodeJSON(document)
			writeProtocolReply(writer, protocol, string(encoded), len(body)*3/10, 40)
			return
		}
		if failStatus == 0 {
			endpoint.turnCount++
			if endpoint.overflowN > 0 && endpoint.turnCount == endpoint.overflowN {
				shouldOverflow = true
				endpoint.overflowN = 0
			}
		}
		endpoint.mutex.Unlock()
		if failStatus != 0 {
			writer.WriteHeader(failStatus)
			_, _ = io.WriteString(writer, `{"error":{"type":"authentication_error","message":"temporary auth error"}}`)
			return
		}
		if shouldOverflow {
			writer.WriteHeader(http.StatusBadRequest)
			switch protocol {
			case "anthropic":
				_, _ = io.WriteString(writer, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 90000 tokens > 64000 maximum"}}`)
			default:
				_, _ = io.WriteString(writer, `{"error":{"code":"context_length_exceeded","message":"maximum context length exceeded"}}`)
			}
			return
		}
		writeProtocolReply(writer, protocol, "ok", len(body)*3/10, 12)
	}))
	t.Cleanup(endpoint.server.Close)
	return endpoint
}

// findContinuationEvents extracts the supplied event numbers from a summary request body regardless of protocol JSON wrapping.
func findContinuationEvents(body string) ([]int64, bool) {
	var parsed any
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		return nil, false
	}
	var found []int64
	var walk func(any) bool
	walk = func(node any) bool {
		switch typed := node.(type) {
		case string:
			if events, ok := summary.ContinuationEvents(typed); ok {
				found = events
				return true
			}
		case []any:
			for _, item := range typed {
				if walk(item) {
					return true
				}
			}
		case map[string]any:
			for _, value := range typed {
				if walk(value) {
					return true
				}
			}
		}
		return false
	}
	if walk(parsed) {
		return found, true
	}
	return nil, false
}

// writeProtocolReply emits a minimal valid streaming response for openai-chat, openai-responses or anthropic.
func writeProtocolReply(writer http.ResponseWriter, protocol, text string, inputTokens, outputTokens int) {
	writer.Header().Set("Content-Type", "text/event-stream")
	switch protocol {
	case "openai-chat":
		for _, event := range []any{
			map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": text}, "finish_reason": nil}}},
			map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}},
			map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": inputTokens, "completion_tokens": outputTokens}},
		} {
			encoded, _ := textutil.EncodeJSON(event)
			_, _ = fmt.Fprintf(writer, "data: %s\n\n", encoded)
		}
		_, _ = io.WriteString(writer, "data: [DONE]\n\n")
	case "openai-responses":
		item := map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "status": "completed", "content": []any{map[string]any{"type": "output_text", "text": text}}}
		events := []struct {
			name string
			body any
		}{
			{"response.output_text.delta", map[string]any{"type": "response.output_text.delta", "delta": text}},
			{"response.completed", map[string]any{"type": "response.completed", "response": map[string]any{"id": "resp_1", "status": "completed", "output": []any{item}, "usage": map[string]any{"input_tokens": inputTokens, "output_tokens": outputTokens}}}},
		}
		for _, event := range events {
			encoded, _ := textutil.EncodeJSON(event.body)
			_, _ = fmt.Fprintf(writer, "event: %s\ndata: %s\n\n", event.name, encoded)
		}
	case "anthropic":
		events := []struct {
			name string
			body any
		}{
			{"message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_1", "usage": map[string]any{"input_tokens": inputTokens}}}},
			{"content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}},
			{"content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": text}}},
			{"content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}},
			{"message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn"}, "usage": map[string]any{"output_tokens": outputTokens}}},
			{"message_stop", map[string]any{"type": "message_stop"}},
		}
		for _, event := range events {
			encoded, _ := textutil.EncodeJSON(event.body)
			_, _ = fmt.Fprintf(writer, "event: %s\ndata: %s\n\n", event.name, encoded)
		}
	}
}

// snapshot returns all request bodies recorded by the server so far.
func (endpoint *fidelityServer) snapshot() []string {
	endpoint.mutex.Lock()
	defer endpoint.mutex.Unlock()
	return append([]string(nil), endpoint.requests...)
}

// configure writes user settings targeting endpoint with image and PDF support enabled.
func (endpoint *fidelityServer) configure(fixture *testFixture) {
	writeConfig(fixture, fmt.Sprintf(`model = "local/test"
[providers.local]
protocol = %q
base_url = %q
api_key_env = "UIO_TEST_KEY"
[models."local/test"]
context_window = 64000
max_output_tokens = 2048
image_input = "supported"
pdf_input = "supported"
efforts = []
`, endpoint.protocol, endpoint.server.URL+"/v1"))
}

// TestLatestMediaSurvivesCompactionAndContextReport verifies Items 1 and 3: latest PNG and PDF survive manual and automatic compaction exactly once on all three protocols, across a fork, a second compaction and a retry, while an older image drops out, and uio context --files --json matches what the next request contains with each attachment's state.
func TestLatestMediaSurvivesCompactionAndContextReport(t *testing.T) {
	oldPNG := markedPNG(t, "OLD-COMPACTION-IMAGE")
	latestPNG := markedPNG(t, "LATEST-COMPACTION-IMAGE")
	latestPDF := onePagePDF("LATEST-COMPACTION-PDF")
	oldPNG64 := base64.StdEncoding.EncodeToString(oldPNG)
	latestPNG64 := base64.StdEncoding.EncodeToString(latestPNG)
	latestPDF64 := base64.StdEncoding.EncodeToString(latestPDF)

	for _, protocol := range []string{"openai-chat", "openai-responses", "anthropic"} {
		t.Run(protocol, func(t *testing.T) {
			fixture := setup(t)
			env := []string{"UIO_TEST_KEY=test-key"}
			endpoint := newFidelityServer(t, protocol)
			endpoint.configure(fixture)
			if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "old.png"), oldPNG, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "latest.png"), latestPNG, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "latest.pdf"), latestPDF, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "note.txt"), []byte("important note text\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			// Turn 1 attaches an older image, Turn 2 attaches the latest PNG, PDF and text file.
			fixture.runRealEnvironment(0, env, "--trust", "--tools=off", "-f", "old.png", "turn one")
			fixture.runRealEnvironment(0, env, "--tools=off", "-f", "latest.png", "-f", "latest.pdf", "-f", "note.txt", "turn two")

			// Before compaction, status --files --json lists all four files as whole.
			beforeCtx, _ := fixture.runRealEnvironment(0, env, "status", "--files", "--json")
			var beforeEnvelope struct {
				Conversation struct {
					Context struct {
						Files       []string `json:"files"`
						Attachments []struct {
							Name  string `json:"name"`
							Kind  string `json:"kind"`
							State string `json:"state"`
						} `json:"attachments"`
					} `json:"context"`
				} `json:"conversation"`
			}
			if err := json.Unmarshal([]byte(beforeCtx), &beforeEnvelope); err != nil {
				t.Fatal(err, beforeCtx)
			}
			beforeReport := beforeEnvelope.Conversation.Context
			if !slices.Equal(beforeReport.Files, []string{"latest.pdf", "latest.png", "note.txt", "old.png"}) {
				t.Fatalf("before compaction files=%v", beforeReport.Files)
			}
			for _, item := range beforeReport.Attachments {
				if item.State != "whole" {
					t.Fatalf("before compaction expected state=whole for %+v", item)
				}
			}

			// Manual compaction.
			fixture.runRealEnvironment(0, env, "compact")

			// After compaction, status --files --json lists only the retained files in files, and reports each attachment's state.
			afterCtx, _ := fixture.runRealEnvironment(0, env, "status", "--files", "--json")
			var afterEnvelope struct {
				Conversation struct {
					Context struct {
						Files       []string `json:"files"`
						Attachments []struct {
							Name  string `json:"name"`
							Kind  string `json:"kind"`
							State string `json:"state"`
						} `json:"attachments"`
					} `json:"context"`
				} `json:"conversation"`
			}
			if err := json.Unmarshal([]byte(afterCtx), &afterEnvelope); err != nil {
				t.Fatal(err, afterCtx)
			}
			afterReport := afterEnvelope.Conversation.Context
			if !slices.Equal(afterReport.Files, []string{"latest.pdf", "latest.png", "note.txt"}) {
				t.Fatalf("after compaction files=%v, want [latest.pdf latest.png note.txt]", afterReport.Files)
			}
			states := map[string]string{}
			for _, item := range afterReport.Attachments {
				states[item.Name] = item.State
			}
			if states["old.png"] != "absent" || states["latest.png"] != "whole" || states["latest.pdf"] != "whole" || states["note.txt"] != "whole" {
				t.Fatalf("unexpected attachment states after compaction: %v", states)
			}

			// Fork -> second compaction -> failed prompt -> uio retry.
			fixture.runRealEnvironment(0, env, "fork", "branch")
			fixture.runRealEnvironment(0, env, "compact")
			endpoint.mutex.Lock()
			endpoint.failNext = http.StatusUnauthorized
			endpoint.mutex.Unlock()
			fixture.runRealEnvironment(10, env, "--tools=off", "follow up after second compaction")
			beforeRetry := len(endpoint.snapshot())
			fixture.runRealEnvironment(0, env, "retry")
			requests := endpoint.snapshot()
			retriedRequest := requests[beforeRetry]
			if strings.Count(retriedRequest, latestPNG64) != 1 {
				t.Fatalf("%s: expected latest PNG once after manual compaction+fork+second compaction+retry, got %d", protocol, strings.Count(retriedRequest, latestPNG64))
			}
			if strings.Count(retriedRequest, latestPDF64) != 1 {
				t.Fatalf("%s: expected latest PDF once after manual compaction+fork+second compaction+retry, got %d", protocol, strings.Count(retriedRequest, latestPDF64))
			}
			if strings.Contains(retriedRequest, oldPNG64) {
				t.Fatalf("%s: older image must drop out after compaction", protocol)
			}

			// Automatic compaction on overflow keeps latest PNG and PDF once and drops the older image.
			fixture.runRealEnvironment(0, env, "clear")
			fixture.runRealEnvironment(0, env, "--trust", "--tools=off", "-f", "old.png", "auto turn one "+strings.Repeat("earlier context ", 2000))
			fixture.runRealEnvironment(0, env, "--tools=off", "auto turn two "+strings.Repeat("middle context ", 2000))
			beforeAuto := len(endpoint.snapshot())
			// Set overflowN=1 on the next prompt which carries latest.png and latest.pdf; cutting before auto turn two keeps the prefix below 70% of estimate so overflow compaction succeeds.
			endpoint.mutex.Lock()
			endpoint.turnCount = 0
			endpoint.overflowN = 1
			endpoint.mutex.Unlock()
			fixture.runRealEnvironment(0, env, "--tools=off", "-f", "latest.png", "-f", "latest.pdf", "auto turn three")
			autoRequests := endpoint.snapshot()[beforeAuto:]
			if len(autoRequests) < 3 {
				t.Fatalf("%s: expected overflow + summary + retried turn, got %d requests", protocol, len(autoRequests))
			}
			afterAuto := autoRequests[len(autoRequests)-1]
			if strings.Count(afterAuto, latestPNG64) != 1 || strings.Count(afterAuto, latestPDF64) != 1 {
				t.Fatalf("%s: expected latest PNG and PDF once after automatic compaction (png=%d pdf=%d)", protocol, strings.Count(afterAuto, latestPNG64), strings.Count(afterAuto, latestPDF64))
			}
			if strings.Contains(afterAuto, oldPNG64) {
				t.Fatalf("%s: older image must drop out after automatic compaction", protocol)
			}
		})
	}
}

// TestLargeLatestTextAttachmentRefusalNamesFile verifies Item 2: when the latest message carries a large text attachment that prevents compaction from fitting half the context window, compaction refuses with a message naming the file and its size.
func TestLargeLatestTextAttachmentRefusalNamesFile(t *testing.T) {
	fixture := setup(t)
	server := newChatServer(t, func(int, string, string) chatReply { return chatReply{text: "ok"} })
	// 80,000-token window: Turn 1 learns 300 tokens/1000B, so the ~147 KiB log (~45,000 tokens) fits the 80,000-token window for Turn 1 and the summary request, then fails the 50% (40,000-token) compacted start check.
	server.configure(fixture, fmt.Sprintf(localModels, 80000))
	largeLog := strings.Repeat("error line from build output 0123456789abcdef\n", 3200) // ~147 KiB
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "huge-build.log"), []byte(largeLog), 0o600); err != nil {
		t.Fatal(err)
	}
	// First short prompt establishes the learned ratio (300 tokens/1000B) so the large log fits the 80,000-token window on the second prompt.
	fixture.runReal(0, "--trust", "--tools=off", "warmup")
	fixture.runReal(0, "--tools=off", "-f", "huge-build.log", "inspect the log")
	_, diagnostic := fixture.runReal(4, "compact")
	if !strings.Contains(diagnostic, "huge-build.log") || !strings.Contains(diagnostic, "KiB") {
		t.Fatalf("expected refusal naming huge-build.log and its size, got: %s", diagnostic)
	}
}

// TestSmallTokenBudgetLowersOutputCeiling verifies Item 4: --max-tokens 5000 with a 4,096-token output ceiling lowers the request's output ceiling to fit the remaining budget, sends that lowered ceiling, and reports it on stderr.
func TestSmallTokenBudgetLowersOutputCeiling(t *testing.T) {
	fixture := setup(t)
	server := newChatServer(t, func(int, string, string) chatReply { return chatReply{text: "short answer"} })
	server.configure(fixture, "[models.\"local/parent\"]\ncontext_window = 64000\nmax_output_tokens = 4096\nefforts = []\n")
	// Add enough prompt text that input estimate + 4096 exceeds 5000, while leaving well above 256 tokens for output.
	prompt := "Summarize: " + strings.Repeat("word ", 500)
	_, stderr := fixture.runReal(0, "--trust", "--tools=off", "--max-tokens", "5000", prompt)
	if !strings.Contains(stderr, "lowered output ceiling from 4096 to ") {
		t.Fatalf("expected stderr to report lowered output ceiling, got:\n%s", stderr)
	}
	requests := server.snapshot()
	if len(requests) != 1 {
		t.Fatalf("expected 1 request, got %d", len(requests))
	}
	var body struct {
		MaxTokens int `json:"max_tokens"`
	}
	if err := json.Unmarshal([]byte(requests[0]), &body); err != nil {
		t.Fatal(err, requests[0])
	}
	if body.MaxTokens >= 4096 || body.MaxTokens < 256 {
		t.Fatalf("expected lowered max_tokens in [256, 4096), got %d", body.MaxTokens)
	}
}

// TestSummaryUsesNativeStructuredOutput verifies Item 5: when a model supports native structured output, the summary request carries the summary JSON Schema.
func TestSummaryUsesNativeStructuredOutput(t *testing.T) {
	fixture := setup(t)
	server := newChatServer(t, func(int, string, string) chatReply { return chatReply{text: "ok"} })
	server.configure(fixture, "[models.\"local/parent\"]\ncontext_window = 64000\nmax_output_tokens = 2048\nstructured_output = \"native\"\nefforts = []\n")
	fixture.runReal(0, "--trust", "--tools=off", "first turn")
	fixture.runReal(0, "compact")
	requests := server.snapshot()
	if len(requests) != 2 {
		t.Fatalf("expected 2 requests (turn + summary), got %d", len(requests))
	}
	var summaryReq struct {
		ResponseFormat struct {
			Type       string `json:"type"`
			JSONSchema struct {
				Name   string         `json:"name"`
				Strict bool           `json:"strict"`
				Schema map[string]any `json:"schema"`
			} `json:"json_schema"`
		} `json:"response_format"`
	}
	if err := json.Unmarshal([]byte(requests[1]), &summaryReq); err != nil {
		t.Fatal(err, requests[1])
	}
	if summaryReq.ResponseFormat.Type != "json_schema" || !summaryReq.ResponseFormat.JSONSchema.Strict {
		t.Fatalf("expected native json_schema response_format on summary request, got: %s", requests[1])
	}
	properties, _ := summaryReq.ResponseFormat.JSONSchema.Schema["properties"].(map[string]any)
	for _, field := range []string{"schema_version", "objective", "constraints", "completed", "decisions", "pending", "uncertainties", "references"} {
		if _, ok := properties[field]; !ok {
			t.Fatalf("summary schema missing property %q: %s", field, requests[1])
		}
	}
}

// TestUnknownTokenizerLearnsTokenRatio verifies Item 6: against a local endpoint without a known tokenizer that reports usage, the estimate for the second request is within 10 percent of reported prompt tokens, while unknown usage keeps the cautious estimate.
func TestUnknownTokenizerLearnsTokenRatio(t *testing.T) {
	fixture := setup(t)
	// Endpoint reports exact 250 tokens per 1,000 request bytes (0.25 tokens/byte, half of DenseTokens' 0.50 + 256).
	var reported []int
	var mutex sync.Mutex
	omitUsage := false
	endpoint := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		promptTokens := len(body) / 4
		mutex.Lock()
		omit := omitUsage
		if !omit {
			reported = append(reported, promptTokens)
		}
		mutex.Unlock()
		writer.Header().Set("Content-Type", "text/event-stream")
		events := []any{
			map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": nil}}},
			map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}},
		}
		if !omit {
			events = append(events, map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": promptTokens, "completion_tokens": 8}})
		}
		for _, event := range events {
			encoded, _ := textutil.EncodeJSON(event)
			_, _ = fmt.Fprintf(writer, "data: %s\n\n", encoded)
		}
		_, _ = io.WriteString(writer, "data: [DONE]\n\n")
	}))
	t.Cleanup(endpoint.Close)

	writeConfig(fixture, fmt.Sprintf(`model = "local/unknown"
[providers.local]
protocol = "openai-chat"
base_url = %q
api_key_env = ""
[providers.local.chat]
include_usage = false
[models."local/unknown"]
context_window = 64000
max_output_tokens = 1024
efforts = []
`, endpoint.URL+"/v1"))

	// When usage is unknown, the cautious estimate (500 tokens per 1000 bytes) stays in place.
	mutex.Lock()
	omitUsage = true
	mutex.Unlock()
	fixture.runReal(0, "--trust", "--tools=off", "probe without usage "+strings.Repeat("x ", 400))
	ctxWithoutUsage, _ := fixture.runReal(0, "status", "--json")
	var methodEnvelope struct {
		Conversation struct {
			Context struct {
				EstimatedInput int64 `json:"estimated_input_tokens"`
				Estimate       struct {
					TokensPerThousandBytes int64 `json:"tokens_per_thousand_bytes"`
				} `json:"estimate"`
			} `json:"context"`
		} `json:"conversation"`
	}
	if err := json.Unmarshal([]byte(ctxWithoutUsage), &methodEnvelope); err != nil {
		t.Fatal(err, ctxWithoutUsage)
	}
	methodCheck := methodEnvelope.Conversation.Context
	if methodCheck.Estimate.TokensPerThousandBytes != 500 {
		t.Fatalf("expected cautious 500 tokens/1000B when usage is unknown, got %d", methodCheck.Estimate.TokensPerThousandBytes)
	}

	// Re-enable usage reporting, send request 1, then send request 2 in a fresh conversation (no base.Input) and verify the estimate is within 10% of reported prompt tokens.
	writeConfig(fixture, fmt.Sprintf(`model = "local/unknown"
[providers.local]
protocol = "openai-chat"
base_url = %q
api_key_env = ""
[models."local/unknown"]
context_window = 64000
max_output_tokens = 1024
efforts = []
`, endpoint.URL+"/v1"))
	mutex.Lock()
	omitUsage = false
	mutex.Unlock()
	fixture.runReal(0, "--new", "--tools=off", "first reported turn "+strings.Repeat("alpha beta gamma ", 300))

	// Request 2 in a new conversation learns the ratio from request 1.
	fixture.runReal(0, "--new", "--tools=off", "second reported turn "+strings.Repeat("delta epsilon zeta ", 400))
	ctxAfterSecond, _ := fixture.runReal(0, "status", "--json")
	var afterEnvelope struct {
		Conversation struct {
			Context struct {
				EstimatedInput int64 `json:"estimated_input_tokens"`
				Estimate       struct {
					TokensPerThousandBytes int64 `json:"tokens_per_thousand_bytes"`
				} `json:"estimate"`
			} `json:"context"`
		} `json:"conversation"`
	}
	if err := json.Unmarshal([]byte(ctxAfterSecond), &afterEnvelope); err != nil {
		t.Fatal(err, ctxAfterSecond)
	}
	afterSecond := afterEnvelope.Conversation.Context
	mutex.Lock()
	secondReported := reported[len(reported)-1]
	mutex.Unlock()
	// Check the learned density itself (used on a fresh conversation with no reported base):
	// Estimate from learned density on the second request's bytes should be within 10% of reported prompt tokens.
	ratio := float64(afterSecond.Estimate.TokensPerThousandBytes) / 250.0
	if math.Abs(ratio-1.0) > 0.10 {
		t.Fatalf("expected learned density within 10%% of 250 tokens/1000B (second reported=%d), got %d (ratio=%.3f)", secondReported, afterSecond.Estimate.TokensPerThousandBytes, ratio)
	}
}
