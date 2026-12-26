package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// TestRequestStructureAndEffortMapping checks that Request produces Gemini's systemInstruction, contents, tools, thinkingConfig, structured output and merged parallel functionResponse turns deterministically.
func TestRequestStructureAndEffortMapping(t *testing.T) {
	renderer := projection.For(core.ProtocolGemini)
	system, _ := textutil.EncodeJSON("Be helpful.")
	tools, err := renderer.Tools([]byte(`[{"name":"bash","description":"Run commands.","parameters":{"type":"object","properties":{"commands":{"type":"array","items":{"type":"string"}}}}}]`), false)
	if err != nil {
		t.Fatal(err)
	}
	userPayload, _ := textutil.EncodeJSON(map[string]string{"text": "Check two things"})
	userRole, userJSON, err := renderer.Event(core.EventUserMessage, userPayload)
	if err != nil {
		t.Fatal(err)
	}
	turnPayload, _ := textutil.EncodeJSON(core.Turn{
		Text: "Running both.",
		Calls: []core.Call{
			{ProviderID: "c1", Name: "bash", Arguments: json.RawMessage(`{"commands":["echo 1"]}`)},
			{ProviderID: "c2", Name: "bash", Arguments: json.RawMessage(`{"commands":["echo 2"]}`)},
		},
	})
	assistantRole, assistantJSON, err := renderer.Event(core.EventAssistantTurn, turnPayload)
	if err != nil {
		t.Fatal(err)
	}
	result1Payload, _ := textutil.EncodeJSON(core.ToolResultEvent{CallID: "1", ProviderID: "c1", Result: core.Result{Status: core.ToolCompleted, Output: "1"}})
	result2Payload, _ := textutil.EncodeJSON(core.ToolResultEvent{CallID: "2", ProviderID: "c2", Result: core.Result{Status: core.ToolCompleted, Output: "2"}})
	toolRole, tool1JSON, err := renderer.Event(core.EventToolResult, result1Payload)
	if err != nil {
		t.Fatal(err)
	}
	_, tool2JSON, err := renderer.Event(core.EventToolResult, result2Payload)
	if err != nil {
		t.Fatal(err)
	}
	segments := []core.Segment{
		{Role: core.SegmentSystem, JSON: system},
		{Role: core.SegmentTools, JSON: tools},
		{Role: userRole, JSON: userJSON},
		{Role: assistantRole, JSON: assistantJSON},
		{Role: toolRole, JSON: tool1JSON},
		{Role: toolRole, JSON: tool2JSON},
	}

	provider := &Provider{
		Options: transport.Options{
			Model:     "gemini-4-neon",
			Effort:    "high",
			MaxOutput: 4096,
			Schema:    json.RawMessage(`{"additionalProperties":false,"properties":{"ok":{"type":"boolean"}},"required":["ok"],"type":"object"}`),
		},
		ReasoningSummary: true,
	}
	body, err := provider.Request(segments)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), `\u003c`) {
		t.Fatalf("HTML characters must not be escaped: %s", body)
	}
	var decoded struct {
		SystemInstruction struct {
			Parts []struct{ Text string } `json:"parts"`
		} `json:"systemInstruction"`
		Tools []struct {
			FunctionDeclarations []struct {
				Name                 string          `json:"name"`
				ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema"`
			} `json:"functionDeclarations"`
		} `json:"tools"`
		GenerationConfig struct {
			MaxOutputTokens    int             `json:"maxOutputTokens"`
			ResponseMimeType   string          `json:"responseMimeType"`
			ResponseJSONSchema json.RawMessage `json:"responseJsonSchema"`
			ThinkingConfig     struct {
				ThinkingLevel   string `json:"thinkingLevel"`
				ThinkingBudget  *int   `json:"thinkingBudget"`
				IncludeThoughts bool   `json:"includeThoughts"`
			} `json:"thinkingConfig"`
		} `json:"generationConfig"`
		Contents []struct {
			Role  string `json:"role"`
			Parts []struct {
				Text             string `json:"text"`
				ThoughtSignature string `json:"thoughtSignature"`
				FunctionCall     *struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"functionCall"`
				FunctionResponse *struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"functionResponse"`
			} `json:"parts"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err, string(body))
	}
	if len(decoded.SystemInstruction.Parts) != 1 || decoded.SystemInstruction.Parts[0].Text != "Be helpful." {
		t.Fatalf("systemInstruction: %+v", decoded.SystemInstruction)
	}
	if len(decoded.Tools) != 1 || len(decoded.Tools[0].FunctionDeclarations) != 1 || decoded.Tools[0].FunctionDeclarations[0].Name != "bash" {
		t.Fatalf("tools: %+v", decoded.Tools)
	}
	if decoded.GenerationConfig.MaxOutputTokens != 4096 || decoded.GenerationConfig.ResponseMimeType != "application/json" || len(decoded.GenerationConfig.ResponseJSONSchema) == 0 {
		t.Fatalf("generationConfig: %+v", decoded.GenerationConfig)
	}
	if decoded.GenerationConfig.ThinkingConfig.ThinkingLevel != "high" || decoded.GenerationConfig.ThinkingConfig.ThinkingBudget != nil || !decoded.GenerationConfig.ThinkingConfig.IncludeThoughts {
		t.Fatalf("thinkingConfig: %+v", decoded.GenerationConfig.ThinkingConfig)
	}
	// Two consecutive tool result segments must merge into one user content entry with two functionResponse parts.
	if len(decoded.Contents) != 3 {
		t.Fatalf("contents length = %d, want 3: %s", len(decoded.Contents), body)
	}
	if decoded.Contents[1].Role != "model" || decoded.Contents[1].Parts[1].ThoughtSignature != "skip_thought_signature_validator" {
		t.Fatalf("replayed cross-provider call missing skip signature: %+v", decoded.Contents[1])
	}
	if decoded.Contents[2].Role != "user" || len(decoded.Contents[2].Parts) != 2 || decoded.Contents[2].Parts[0].FunctionResponse == nil || decoded.Contents[2].Parts[1].FunctionResponse == nil {
		t.Fatalf("parallel tool results did not merge: %+v", decoded.Contents[2])
	}

	// Effort "none" must send thinkingBudget: 0 without thinkingLevel or includeThoughts.
	noneProvider := &Provider{Options: transport.Options{Model: "gemini-3.1-flash-lite", Effort: "none"}, ReasoningSummary: true}
	noneBody, err := noneProvider.Request(segments[:3])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(noneBody), `"thinkingBudget":0`) || strings.Contains(string(noneBody), `"thinkingLevel"`) || strings.Contains(string(noneBody), `"includeThoughts"`) {
		t.Fatalf("unexpected thinkingConfig for effort none: %s", noneBody)
	}
}

// TestStreamThoughtsCallsSignaturesAndUsage verifies SSE reassembly, thought summary separation, thoughtSignature replay preservation, output+thoughts token accounting and unreported zero cache reads.
func TestStreamThoughtsCallsSignaturesAndUsage(t *testing.T) {
	sseBody := strings.Join([]string{
		`data: {"responseId":"resp_1","candidates":[{"content":{"role":"model","parts":[{"text":"Checking ","thought":true},{"text":"repo.","thought":true,"thoughtSignature":"sig_thought"}]}}],"usageMetadata":{"promptTokenCount":120,"thoughtsTokenCount":15}}`,
		``,
		`data: {"responseId":"resp_1","candidates":[{"content":{"role":"model","parts":[{"text":"Let me "}]}}]}`,
		``,
		`data: {"responseId":"resp_1","candidates":[{"content":{"role":"model","parts":[{"text":"check.","thoughtSignature":"sig_text"},{"functionCall":{"name":"bash","args":{"commands":["ls"]}},"thoughtSignature":"sig_call"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":120,"candidatesTokenCount":30,"thoughtsTokenCount":15,"cachedContentTokenCount":80,"totalTokenCount":165}}`,
		``,
	}, "\n")

	provider := &Provider{Options: transport.Options{ProviderName: "gemini", Model: "gemini-4-neon", Effort: "medium"}}
	var streamed strings.Builder
	turn, err := provider.Stream(strings.NewReader(sseBody), func(text string) { streamed.WriteString(text) })
	if err != nil {
		t.Fatal(err)
	}
	if err := projection.For(core.ProtocolGemini).Validate(turn); err != nil {
		t.Fatalf("replay failed validation: %v", err)
	}
	if streamed.String() != "Let me check." || turn.Text != "Let me check." {
		t.Fatalf("text = %q (streamed %q), want %q", turn.Text, streamed.String(), "Let me check.")
	}
	if len(turn.Calls) != 1 || turn.Calls[0].Name != "bash" || turn.Calls[0].ProviderID != "call_1" || string(turn.Calls[0].Arguments) != `{"commands":["ls"]}` {
		t.Fatalf("calls = %+v", turn.Calls)
	}
	for _, signature := range []string{"sig_thought", "sig_text", "sig_call"} {
		if !strings.Contains(string(turn.Replay), signature) {
			t.Fatalf("replay dropped %s: %s", signature, turn.Replay)
		}
	}
	reasoning := projection.For(core.ProtocolGemini).Reasoning(turn)
	if reasoning.Text != "Checking repo." || reasoning.Tokens == nil || *reasoning.Tokens != 15 {
		t.Fatalf("reasoning = %+v", reasoning)
	}
	// Output must combine candidatesTokenCount (30) + thoughtsTokenCount (15) = 45.
	if turn.Usage.Input != 120 || turn.Usage.Output != 45 || turn.Usage.Cached == nil || *turn.Usage.Cached != 80 || turn.Usage.Uncached == nil || *turn.Usage.Uncached != 40 {
		t.Fatalf("usage = %+v", turn.Usage)
	}
}

// TestStreamErrorsAndLimits verifies MAX_TOKENS, SAFETY, memory_pressure, and incomplete stream handling.
func TestStreamErrorsAndLimits(t *testing.T) {
	provider := &Provider{Options: transport.Options{ProviderName: "gemini", Model: "gemini-4-neon"}}

	_, err := provider.Stream(strings.NewReader("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"cut\"}]},\"finishReason\":\"MAX_TOKENS\"}]}\n\n"), func(string) {})
	var limitErr *core.LimitError
	if !errors.As(err, &limitErr) || limitErr.Kind != core.LimitOutput {
		t.Fatalf("MAX_TOKENS: got %v, want LimitOutput", err)
	}

	_, err = provider.Stream(strings.NewReader("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[]},\"finishReason\":\"SAFETY\"}]}\n\n"), func(string) {})
	var providerErr *core.ProviderError
	if !errors.As(err, &providerErr) || providerErr.Cause != core.CauseProviderRejected || !strings.Contains(err.Error(), "SAFETY") {
		t.Fatalf("SAFETY: got %v, want CauseProviderRejected", err)
	}

	_, err = provider.Stream(strings.NewReader("data: {\"promptFeedback\":{\"blockReason\":\"PROHIBITED_CONTENT\"}}\n\n"), func(string) {})
	if !errors.As(err, &providerErr) || providerErr.Cause != core.CauseProviderRejected || !strings.Contains(err.Error(), "PROHIBITED_CONTENT") {
		t.Fatalf("blocked prompt: got %v, want CauseProviderRejected", err)
	}

	_, err = provider.Stream(strings.NewReader("data: {\"candidates\":[{\"finishReason\":\"MALFORMED_FUNCTION_CALL\"}]}\n\n"), func(string) {})
	if !errors.As(err, &providerErr) || !providerErr.Retryable() {
		t.Fatalf("malformed call: got %v, want a retryable failure", err)
	}

	_, err = provider.Stream(strings.NewReader("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"partial\"}]}}]}\n\n"), func(string) {})
	if !errors.As(err, &providerErr) || providerErr.Cause != core.CauseProviderUnavailable {
		t.Fatalf("incomplete stream: got %v, want CauseProviderUnavailable", err)
	}

	_, err = provider.Stream(strings.NewReader("data: {\"error\":{\"code\":503,\"status\":\"UNAVAILABLE\",\"message\":\"overloaded\"}}\n\n"), func(string) {})
	if !errors.As(err, &providerErr) || !strings.Contains(err.Error(), "UNAVAILABLE: overloaded") {
		t.Fatalf("stream error: got %v", err)
	}
}

// TestNextEndpointAndAuthHeader checks that Next posts to /models/{model}:streamGenerateContent?alt=sse with x-goog-api-key and maps a thought signature 400 rejection to ReasoningError.
func TestNextEndpointAndAuthHeader(t *testing.T) {
	var seenPath, seenQuery, seenKey, seenAuth string
	rejectSignature := false
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		seenPath = request.URL.Path
		seenQuery = request.URL.RawQuery
		seenKey = request.Header.Get("x-goog-api-key")
		seenAuth = request.Header.Get("Authorization")
		_, _ = io.ReadAll(request.Body)
		if rejectSignature {
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(writer, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Function call is missing a thought_signature in functionCall parts"}}`)
			return
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(writer, "data: {\"responseId\":\"r1\",\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":2}}\n\n")
	}))
	defer server.Close()

	renderer := projection.For(core.ProtocolGemini)
	segments, err := renderer.Request("System", "Hello")
	if err != nil {
		t.Fatal(err)
	}
	provider := &Provider{Options: transport.Options{URL: server.URL + "/v1beta", Key: "secret-key", KeyEnv: "GEMINI_API_KEY", ProviderName: "gemini", Model: "gemini-3.1-flash-lite", MaxOutput: 512}}
	turn, err := provider.Next(context.Background(), core.Request{Segments: segments}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if seenPath != "/v1beta/models/gemini-3.1-flash-lite:streamGenerateContent" || seenQuery != "alt=sse" {
		t.Fatalf("endpoint = %s?%s", seenPath, seenQuery)
	}
	if seenKey != "secret-key" || seenAuth != "" {
		t.Fatalf("headers: x-goog-api-key=%q Authorization=%q", seenKey, seenAuth)
	}
	if turn.Text != "ok" || turn.Usage.Cached == nil || *turn.Usage.Cached != 0 {
		t.Fatalf("turn = %+v", turn)
	}

	rejectSignature = true
	_, err = provider.Next(context.Background(), core.Request{Segments: segments}, func(string) {})
	var reasoningErr *core.ReasoningError
	if !errors.As(err, &reasoningErr) {
		t.Fatalf("thought_signature 400: got %v, want *core.ReasoningError", err)
	}
}

// FuzzStream checks that the Gemini SSE stream parser never panics on arbitrary input.
func FuzzStream(f *testing.F) {
	f.Add([]byte("data: {\"responseId\":\"r1\",\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\",\"thoughtSignature\":\"sig\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":10,\"candidatesTokenCount\":2}}\n\n"))
	f.Add([]byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"id\":\"c1\",\"name\":\"bash\",\"args\":{\"commands\":[\"pwd\"]}}}]},\"finishReason\":\"STOP\"}]}\n\n"))
	f.Add([]byte("data: {\"error\":{\"code\":503,\"status\":\"UNAVAILABLE\",\"message\":\"overloaded\"}}\n\n"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, content []byte) {
		provider := Provider{Options: transport.Options{ResponseBytes: 65536}}
		// Arbitrary fuzz input can be invalid; the property under test is that parsing does not panic.
		_, _ = provider.Stream(bytes.NewReader(content), func(string) {})
	})
}
