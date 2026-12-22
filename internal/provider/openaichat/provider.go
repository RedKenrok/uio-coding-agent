// Package openaichat implements stateless Chat Completions without a provider SDK.
package openaichat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// dialect describes the Chat Completions endpoint to the shared transport. Chat error usage counts cached and cache-write tokens inside prompt_tokens, so no counters need to be excluded from the input total.
var dialect = transport.Dialect{Path: "/chat/completions", Usage: transport.UsageFields{Input: "prompt_tokens", Output: "completion_tokens"}}

// errorMessage reads a streamed error, which compatible servers send either as an object with a message or as a bare string.
func errorMessage(raw json.RawMessage) string {
	var detail struct{ Message string }
	if json.Unmarshal(raw, &detail) == nil && detail.Message != "" {
		return detail.Message
	}
	var text string
	// Any other shape still fails the stream, only without the provider's wording.
	_ = json.Unmarshal(raw, &text)
	return text
}

// errorCode reads the error code of a Chat stream error object, or returns "" when none is present.
func errorCode(raw json.RawMessage) string {
	var detail struct {
		Code string
		Type string
	}
	if json.Unmarshal(raw, &detail) != nil {
		return ""
	}
	if detail.Code != "" {
		return detail.Code
	}
	return detail.Type
}

// Provider speaks the Chat Completions protocol. Compatible servers differ in which request fields they accept, so the fields that vary are configured per endpoint.
type Provider struct {
	transport.Options
	ParallelToolCalls *bool
	IncludeUsage      *bool
	ReplayFields      []string
	EffortParameter   string
	OutputTokenField  string
	CacheTTL          string
	CacheBreakpoints  bool
	// SendCacheKey is set for endpoints known to accept prompt_cache_key; others may reject the unknown field.
	SendCacheKey bool
	// GeminiUsage reads usage the way Gemini's OpenAI-compatible endpoint reports it, and is set by chat.unreported_cache = "zero", as the shipped gemini profile does. Gemini leaves prompt_tokens_details out when the request read nothing from the cache, so a missing count is zero; other servers leave it out when they do not count cache reads at all, and for them it stays unknown. Gemini also leaves its thinking out of completion_tokens but bills it, so the part of total_tokens that the prompt and completion do not explain is thinking; another server's total can hold other counts, so this inference is Gemini's only. The Gemini forms that any server may send are read for every Chat endpoint: a whole call without an index (toolFragments), a stop finish after calls (finishTurn), and an error body in a list of one (transport.parseProblem).
	GeminiUsage bool
	// DocumentPart is "image_url" for servers that read a PDF only from an image part; any other value sends the file part the projection renders.
	DocumentPart string
}

// outputField is the request field that carries the output token limit.
func (provider *Provider) outputField() string {
	if provider.OutputTokenField == "" {
		return "max_tokens"
	}
	return provider.OutputTokenField
}

// Request renders a request's projection segments and cache key as a Chat Completions request body. It refuses settings the endpoint profile cannot express, such as an effort for an endpoint without an effort field, instead of sending a request that would silently ignore them.
func (provider *Provider) Request(modelRequest core.Request) ([]byte, error) {
	segments := modelRequest.Segments
	if provider.outputField() != "max_tokens" && provider.outputField() != "max_completion_tokens" {
		return nil, errors.New("unsupported chat output token field")
	}
	if provider.EffortParameter != "" && provider.EffortParameter != "reasoning_effort" && provider.EffortParameter != "openrouter" && provider.EffortParameter != "disabled" {
		return nil, errors.New("unsupported chat effort parameter")
	}
	if provider.Effort != "" && provider.EffortParameter == "disabled" {
		return nil, errors.New("explicit effort is disabled for this endpoint")
	}
	// Folding comes first, so a note's text joins its tool message before the files move after the turn's tool messages.
	segments, err := projection.For(core.ProtocolChat).FoldNotes(segments)
	if err != nil {
		return nil, err
	}
	if segments, err = mediaAfterToolMessages(segments); err != nil {
		return nil, err
	}
	if segments, err = provider.adaptMessages(segments); err != nil {
		return nil, err
	}
	parts, err := transport.Split(segments)
	if err != nil {
		return nil, err
	}
	messages := parts.Items
	if parts.System != nil {
		var text string
		if err := json.Unmarshal(parts.System, &text); err != nil {
			return nil, err
		}
		system, err := textutil.EncodeJSON(map[string]string{"role": "system", "content": text})
		if err != nil {
			return nil, err
		}
		messages.Prepend(system)
	}
	maxOutput := provider.MaxOutput
	if modelRequest.MaxOutput > 0 {
		maxOutput = modelRequest.MaxOutput
	}
	request := map[string]any{"model": provider.Model, "stream": true, provider.outputField(): maxOutput, "stream_options": map[string]bool{"include_usage": provider.IncludeUsage == nil || *provider.IncludeUsage}}
	if len(parts.Tools) > 0 {
		request["tools"] = parts.Tools
		request["tool_choice"] = "auto"
		if provider.ParallelToolCalls != nil {
			request["parallel_tool_calls"] = *provider.ParallelToolCalls
		}
	}
	if provider.Effort != "" {
		if provider.EffortParameter == "openrouter" {
			request["reasoning"] = map[string]string{"effort": provider.EffortValue()}
		} else if provider.EffortParameter != "disabled" {
			request["reasoning_effort"] = provider.EffortValue()
		}
	}
	if provider.CacheBreakpoints {
		request["cache_control"] = transport.CacheControl(provider.CacheTTL)
	}
	if provider.SendCacheKey && modelRequest.CacheKey != "" {
		request["prompt_cache_key"] = modelRequest.CacheKey
	}
	// OpenRouter parses a PDF with a paid OCR engine when the model cannot read files itself, even with the user's own provider key. Naming the native engine makes a request either reach a model that reads the PDF or fail, never cost an OCR charge.
	if provider.EffortParameter == "openrouter" && holdsDocument(segments) {
		request["plugins"] = []any{map[string]any{"id": "file-parser", "pdf": map[string]string{"engine": "native"}}}
	}
	if len(provider.Schema) > 0 {
		request["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": transport.SchemaName, "schema": provider.Schema, "strict": true}}
	}
	return transport.Encode(request, "messages", messages)
}

// signatureFallback is the thought signature Google documents for a call that has none, such as a call another model made or one rendered again from history after the replay was reset. Gemini refuses a replayed call without a signature and accepts this value in its place.
var signatureFallback = json.RawMessage(`{"google":{"thought_signature":"skip_thought_signature_validator"}}`)

// adaptMessages changes rendered messages that the endpoint would refuse in their stored shape. An endpoint that replays extra_content is Gemini or speaks like it, so an assistant message whose calls carry no signature gets the fallback signature on its first call, where Gemini puts the signature of parallel calls. With DocumentPart "image_url", every PDF file part becomes an image part with the same reference, which the transport expands to a data URL. Stored segments keep their shape, so another endpoint or a later setting reads the history unchanged.
func (provider *Provider) adaptMessages(segments []core.Segment) ([]core.Segment, error) {
	signs := slices.Contains(provider.ReplayFields, "extra_content")
	documents := provider.DocumentPart == "image_url"
	if !signs && !documents {
		return segments, nil
	}
	adapted := slices.Clone(segments)
	for index, segment := range segments {
		// Decoding every segment of a long history on every request would cost milliseconds, so only a segment that can need a change is decoded.
		unsigned := signs && segment.Role == core.SegmentAssistant && bytes.Contains(segment.JSON, []byte(`"tool_calls"`)) && !bytes.Contains(segment.JSON, []byte(`"extra_content"`))
		document := documents && bytes.Contains(segment.JSON, []byte(`"file_data":"uio-media:`))
		if !unsigned && !document {
			continue
		}
		var messages []map[string]json.RawMessage
		if err := json.Unmarshal(segment.JSON, &messages); err != nil {
			return nil, err
		}
		for _, message := range messages {
			if unsigned {
				if err := signFirstCall(message); err != nil {
					return nil, err
				}
			}
			if document {
				if err := documentsAsImages(message); err != nil {
					return nil, err
				}
			}
		}
		encoded, err := textutil.EncodeJSON(messages)
		if err != nil {
			return nil, err
		}
		adapted[index].JSON = encoded
	}
	return adapted, nil
}

// signFirstCall gives the first tool call of an assistant message the fallback signature.
func signFirstCall(message map[string]json.RawMessage) error {
	var calls []map[string]json.RawMessage
	if err := json.Unmarshal(message["tool_calls"], &calls); err != nil || len(calls) == 0 {
		return err
	}
	calls[0]["extra_content"] = signatureFallback
	encoded, err := textutil.EncodeJSON(calls)
	message["tool_calls"] = encoded
	return err
}

// documentsAsImages turns the PDF file parts of a message into image parts that carry the same media reference.
func documentsAsImages(message map[string]json.RawMessage) error {
	var parts []map[string]json.RawMessage
	// Text content is a string rather than a list of parts and holds no document.
	if json.Unmarshal(message["content"], &parts) != nil {
		return nil //nolint:nilerr // string content holds no document to convert
	}
	for index, part := range parts {
		var kind string
		var document struct {
			Data string `json:"file_data"`
		}
		if json.Unmarshal(part["type"], &kind) != nil || kind != "file" || json.Unmarshal(part["file"], &document) != nil || document.Data == "" {
			continue
		}
		image, err := textutil.EncodeJSON(map[string]string{"url": document.Data})
		if err != nil {
			return err
		}
		parts[index] = map[string]json.RawMessage{"type": json.RawMessage(`"image_url"`), "image_url": image}
	}
	encoded, err := textutil.EncodeJSON(parts)
	message["content"] = encoded
	return err
}

// holdsDocument reports a request that sends a PDF.
func holdsDocument(segments []core.Segment) bool {
	for _, segment := range segments {
		if bytes.Contains(segment.JSON, []byte(`"file_data":"uio-media:`)) {
			return true
		}
	}
	return false
}

// mediaAfterToolMessages moves the user messages that carry a call's images and PDFs after the last tool message of the same turn. A tool message holds text only, so the projection puts each call's files in a user message right after its tool message, but the protocol requires every tool message to follow the assistant's calls without another message between them. A turn without such files keeps its segments as they are.
func mediaAfterToolMessages(segments []core.Segment) ([]core.Segment, error) {
	var arranged []core.Segment
	for start := 0; start < len(segments); {
		if segments[start].Role != core.SegmentToolResults {
			arranged = append(arranged, segments[start])
			start++
			continue
		}
		end, pictured := start, false
		for end < len(segments) && segments[end].Role == core.SegmentToolResults {
			// Decoding every result of a long history on every request would cost milliseconds, so only a turn that refers to a file is decoded.
			pictured = pictured || bytes.Contains(segments[end].JSON, []byte(`"uio-media:`))
			end++
		}
		if !pictured {
			arranged = append(arranged, segments[start:end]...)
			start = end
			continue
		}
		var tools, images []json.RawMessage
		for _, segment := range segments[start:end] {
			var messages []json.RawMessage
			if err := json.Unmarshal(segment.JSON, &messages); err != nil {
				return nil, err
			}
			if len(messages) > 0 {
				tools = append(tools, messages[0])
				images = append(images, messages[1:]...)
			}
		}
		if len(images) == 0 {
			arranged = append(arranged, segments[start:end]...)
		} else {
			combined, err := textutil.EncodeJSON(append(tools, images...))
			if err != nil {
				return nil, err
			}
			arranged = append(arranged, core.Segment{Role: core.SegmentToolResults, JSON: combined})
		}
		start = end
	}
	return arranged, nil
}

// Next sends the request and streams the answer, which the shared transport retries and accounts for.
func (provider *Provider) Next(ctx context.Context, request core.Request, delta func(string)) (core.Turn, error) {
	return provider.Run(ctx, dialect, request, func() ([]byte, error) { return provider.Request(request) }, delta, provider.Stream)
}

// Provider must satisfy the interfaces the agent loop calls.
var _ core.Provider = (*Provider)(nil)
