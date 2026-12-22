// Package gemini implements Google's native Gemini generateContent streaming protocol.
package gemini

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// Provider speaks Google's native Gemini REST protocol (:streamGenerateContent?alt=sse), preserving thought signatures, thinking levels, inlineData media and structured JSON Schema outputs directly.
type Provider struct {
	transport.Options
	ReasoningSummary bool
}

// dialect authenticates with Google's x-goog-api-key header and targets the model's SSE streaming endpoint.
func (provider *Provider) dialect() transport.Dialect {
	return transport.Dialect{
		Path: "/models/" + url.PathEscape(provider.Model) + ":streamGenerateContent?alt=sse",
		Authorize: func(header http.Header, key string) {
			if key != "" {
				header.Set("x-goog-api-key", key)
			}
		},
		Usage: transport.UsageFields{Input: "promptTokenCount", Output: "candidatesTokenCount"},
	}
}

// Request renders the projection segments as a native Gemini generateContent request body.
func (provider *Provider) Request(segments []core.Segment) ([]byte, error) {
	return provider.request(segments, 0)
}

// request renders a native Gemini request body, folding late-result notes and merging parallel functionResponse segments into one user turn so Gemini's function-call pairing holds.
func (provider *Provider) request(segments []core.Segment, maxOutput int) ([]byte, error) {
	segments, err := projection.For(core.ProtocolGemini).FoldNotes(segments)
	if err != nil {
		return nil, err
	}
	segments, err = mergeToolResults(segments)
	if err != nil {
		return nil, err
	}
	parts, err := transport.Split(segments)
	if err != nil {
		return nil, err
	}
	if maxOutput <= 0 {
		maxOutput = provider.MaxOutput
	}
	request := map[string]any{}
	if len(parts.System) > 0 {
		var systemText string
		if err := json.Unmarshal(parts.System, &systemText); err != nil {
			return nil, err
		}
		if systemText != "" {
			request["systemInstruction"] = map[string]any{"parts": []any{map[string]string{"text": systemText}}}
		}
	}
	if len(parts.Tools) > 0 {
		request["tools"] = parts.Tools
	}
	generationConfig := map[string]any{}
	if maxOutput > 0 {
		generationConfig["maxOutputTokens"] = maxOutput
	}
	thinkingConfig := provider.thinkingConfig()
	if len(thinkingConfig) > 0 {
		generationConfig["thinkingConfig"] = thinkingConfig
	}
	if len(provider.Schema) > 0 {
		generationConfig["responseMimeType"] = "application/json"
		generationConfig["responseJsonSchema"] = provider.Schema
	}
	if len(generationConfig) > 0 {
		request["generationConfig"] = generationConfig
	}
	return transport.Encode(request, "contents", parts.Items)
}

// thinkingConfig builds Gemini's thinkingConfig from the run's effort and reasoning summary preference. "none" maps to thinkingBudget 0, while named levels map to thinkingLevel because the two fields are mutually exclusive on the REST API.
func (provider *Provider) thinkingConfig() map[string]any {
	config := map[string]any{}
	effort := provider.EffortValue()
	switch effort {
	case "":
	case "none", "0":
		config["thinkingBudget"] = 0
	default:
		config["thinkingLevel"] = effort
	}
	if provider.ReasoningSummary && effort != "none" && effort != "0" {
		config["includeThoughts"] = true
	}
	return config
}

// Next sends the request and streams the answer through the shared transport retry and accounting loop.
func (provider *Provider) Next(ctx context.Context, request core.Request, delta func(string)) (core.Turn, error) {
	return provider.Run(ctx, provider.dialect(), request, func() ([]byte, error) { return provider.request(request.Segments, request.MaxOutput) }, delta, provider.Stream)
}

// mergeToolResults combines adjacent SegmentToolResults segments whose items are user functionResponse entries into a single user content entry so parallel function calls receive all responses in one turn.
func mergeToolResults(segments []core.Segment) ([]core.Segment, error) {
	needsMerge := false
	for index := 1; index < len(segments); index++ {
		if segments[index].Role == core.SegmentToolResults && segments[index-1].Role == core.SegmentToolResults {
			needsMerge = true
			break
		}
	}
	if !needsMerge {
		return segments, nil
	}
	merged := make([]core.Segment, 0, len(segments))
	for _, segment := range segments {
		if segment.Role != core.SegmentToolResults || len(merged) == 0 || merged[len(merged)-1].Role != core.SegmentToolResults {
			merged = append(merged, segment)
			continue
		}
		combined, ok, err := mergeFunctionResponseItems(merged[len(merged)-1].JSON, segment.JSON)
		if err != nil {
			return nil, err
		}
		if !ok {
			merged = append(merged, segment)
			continue
		}
		merged[len(merged)-1].JSON = combined
	}
	return merged, nil
}

// mergeFunctionResponseItems appends the parts of next's leading user functionResponse content entry onto previous's trailing user functionResponse content entry when both are pure functionResponse user turns.
func mergeFunctionResponseItems(previous, next []byte) ([]byte, bool, error) {
	var left, right []map[string]any
	if err := json.Unmarshal(previous, &left); err != nil {
		return nil, false, err
	}
	if err := json.Unmarshal(next, &right); err != nil {
		return nil, false, err
	}
	if len(left) == 0 || len(right) == 0 {
		return nil, false, nil
	}
	lastLeft := left[len(left)-1]
	firstRight := right[0]
	if !isFunctionResponseTurn(lastLeft) || !isFunctionResponseTurn(firstRight) {
		return nil, false, nil
	}
	leftParts, _ := lastLeft["parts"].([]any)
	rightParts, _ := firstRight["parts"].([]any)
	lastLeft["parts"] = append(leftParts, rightParts...)
	combined := append(left, right[1:]...)
	encoded, err := textutil.EncodeJSON(combined)
	return encoded, true, err
}

// isFunctionResponseTurn reports whether an item is a user content entry containing at least one functionResponse part and no non-functionResponse parts.
func isFunctionResponseTurn(item map[string]any) bool {
	if item["role"] != "user" {
		return false
	}
	parts, ok := item["parts"].([]any)
	if !ok || len(parts) == 0 {
		return false
	}
	for _, rawPart := range parts {
		part, ok := rawPart.(map[string]any)
		if !ok {
			return false
		}
		if _, hasResponse := part["functionResponse"]; !hasResponse {
			return false
		}
	}
	return true
}

// Provider must satisfy core.Provider.
var _ core.Provider = (*Provider)(nil)
