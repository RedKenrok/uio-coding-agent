package gemini

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/sse"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// streamChunk is one SSE event from Gemini's streamGenerateContent?alt=sse endpoint.
type streamChunk struct {
	ResponseID string `json:"responseId"`
	Candidates []struct {
		Content struct {
			Role  string       `json:"role"`
			Parts []streamPart `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	UsageMetadata *streamUsage `json:"usageMetadata"`
	Error         *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

// streamPart is one part inside a candidate's content array. Thought signatures may arrive on text, thought, functionCall or signature-only parts and must be replayed unchanged.
type streamPart struct {
	Text             string `json:"text"`
	Thought          bool   `json:"thought"`
	ThoughtSignature string `json:"thoughtSignature"`
	FunctionCall     *struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"functionCall"`
}

// streamUsage holds the cumulative token counters Gemini repeats in usageMetadata.
type streamUsage struct {
	PromptTokens     *int64 `json:"promptTokenCount"`
	CandidatesTokens *int64 `json:"candidatesTokenCount"`
	ThoughtsTokens   *int64 `json:"thoughtsTokenCount"`
	CachedTokens     *int64 `json:"cachedContentTokenCount"`
	TotalTokens      *int64 `json:"totalTokenCount"`
}

// builtPart accumulates either a text/thought fragment using a linear-time builder or a complete functionCall part, together with any thoughtSignature attached to it.
type builtPart struct {
	isText           bool
	thought          bool
	text             strings.Builder
	thoughtSignature string
	functionCall     map[string]any
}

// geminiStream holds the state of one streaming response while SSE chunks arrive.
type geminiStream struct {
	provider     *Provider
	delta        func(string)
	parts        []*builtPart
	usage        core.Usage
	id           string
	finishReason string
	callCount    int
}

// Stream reads a Gemini SSE stream into a validated core.Turn, merging consecutive text deltas linearly and keeping thought signatures intact for replay.
func (provider *Provider) Stream(body io.Reader, delta func(string)) (core.Turn, error) {
	stream := &geminiStream{provider: provider, delta: delta, usage: core.ReportedUsage(nil, nil)}
	if err := sse.Read(body, provider.Limit(), stream.handle); err != nil {
		return core.Turn{}, err
	}
	return stream.finish()
}

// handle decodes one SSE data payload and updates the accumulated parts, finish reason and usage.
func (stream *geminiStream) handle(data []byte) error {
	if !utf8.Valid(data) || !json.Valid(data) {
		return errors.New("malformed Gemini event")
	}
	var chunk streamChunk
	if err := json.Unmarshal(data, &chunk); err != nil {
		return err
	}
	if chunk.Error != nil {
		if strings.EqualFold(chunk.Error.Status, "memory_pressure") || strings.Contains(strings.ToLower(chunk.Error.Message), "memory_pressure") {
			return transport.MemoryPressureError()
		}
		message := chunk.Error.Message
		if chunk.Error.Status != "" && message != "" {
			message = chunk.Error.Status + ": " + message
		} else if chunk.Error.Status != "" {
			message = chunk.Error.Status
		}
		return stream.provider.StreamFailure("gemini", message)
	}
	if chunk.ResponseID != "" {
		stream.id = chunk.ResponseID
	}
	if chunk.UsageMetadata != nil {
		if err := stream.setUsage(chunk.UsageMetadata); err != nil {
			return err
		}
	}
	if reason := chunk.PromptFeedback.BlockReason; reason != "" {
		return stream.provider.StreamRejection("gemini", "the prompt was blocked: "+reason)
	}
	if len(chunk.Candidates) == 0 {
		return nil
	}
	candidate := chunk.Candidates[0]
	for _, part := range candidate.Content.Parts {
		if err := stream.addPart(part); err != nil {
			return err
		}
	}
	if candidate.FinishReason != "" {
		stream.finishReason = candidate.FinishReason
	}
	return nil
}

// addPart merges a streamed part into the accumulated model turn while preserving exact thought signatures and emitting visible text deltas.
func (stream *geminiStream) addPart(part streamPart) error {
	if part.FunctionCall != nil {
		call := part.FunctionCall
		if call.Name == "" {
			return errors.New("gemini functionCall missing name")
		}
		args := call.Args
		if len(args) == 0 || string(args) == "null" {
			args = json.RawMessage(`{}`)
		}
		if !json.Valid(args) || args[0] != '{' {
			return errors.New("invalid Gemini functionCall args")
		}
		stream.callCount++
		id := call.ID
		if id == "" {
			id = fmt.Sprintf("call_%d", stream.callCount)
		}
		encodedArgs, err := canonicalJSON(args)
		if err != nil {
			return err
		}
		stream.parts = append(stream.parts, &builtPart{
			thoughtSignature: part.ThoughtSignature,
			functionCall: map[string]any{
				"args": encodedArgs,
				"id":   id,
				"name": call.Name,
			},
		})
		// A tool call is output even when no prose precedes it, so signal first output timing.
		stream.delta("")
		return nil
	}
	if part.Text != "" {
		var target *builtPart
		if len(stream.parts) > 0 {
			last := stream.parts[len(stream.parts)-1]
			// Merge consecutive text parts of the same kind unless the previous part already closed with a thoughtSignature.
			if last.isText && last.thought == part.Thought && last.thoughtSignature == "" {
				target = last
			}
		}
		if target == nil {
			target = &builtPart{isText: true, thought: part.Thought}
			stream.parts = append(stream.parts, target)
		}
		target.text.WriteString(part.Text)
		if part.ThoughtSignature != "" {
			target.thoughtSignature = part.ThoughtSignature
		}
		if part.Thought {
			stream.delta("")
		} else {
			stream.delta(part.Text)
		}
		return nil
	}
	if part.ThoughtSignature != "" {
		if len(stream.parts) > 0 && stream.parts[len(stream.parts)-1].thoughtSignature == "" {
			stream.parts[len(stream.parts)-1].thoughtSignature = part.ThoughtSignature
		} else {
			stream.parts = append(stream.parts, &builtPart{thoughtSignature: part.ThoughtSignature})
		}
	}
	return nil
}

// canonicalJSON re-encodes a JSON object with sorted keys and SetEscapeHTML(false) so replayed tool arguments match uio's deterministic encoding contract.
func canonicalJSON(raw json.RawMessage) (json.RawMessage, error) {
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, err
	}
	encoded, err := textutil.EncodeJSON(decoded)
	return json.RawMessage(encoded), err
}

// setUsage converts Gemini's usageMetadata into core.Usage. Google bills thoughtsTokenCount as output tokens and omits cachedContentTokenCount when zero.
func (stream *geminiStream) setUsage(reported *streamUsage) error {
	var output *int64
	if reported.CandidatesTokens != nil || reported.ThoughtsTokens != nil {
		total := int64(0)
		if reported.CandidatesTokens != nil {
			if *reported.CandidatesTokens < 0 {
				return errors.New("invalid Gemini usage")
			}
			total += *reported.CandidatesTokens
		}
		if reported.ThoughtsTokens != nil {
			if *reported.ThoughtsTokens < 0 {
				return errors.New("invalid Gemini usage")
			}
			total += *reported.ThoughtsTokens
		}
		output = &total
	}
	cached := reported.CachedTokens
	if cached == nil && reported.PromptTokens != nil {
		zero := int64(0)
		cached = &zero
	}
	usage, err := transport.Usage(reported.PromptTokens, output, cached, nil)
	if err != nil {
		return err
	}
	if reported.ThoughtsTokens != nil {
		reasoning := *reported.ThoughtsTokens
		usage.Reasoning = &reasoning
	}
	stream.usage = usage
	return nil
}

// finish validates the terminal finish reason, encodes the deterministic replay payload, and builds the completed core.Turn.
func (stream *geminiStream) finish() (core.Turn, error) {
	switch stream.finishReason {
	case "":
		return core.Turn{}, transport.Incomplete("gemini")
	case "MAX_TOKENS":
		return core.Turn{}, transport.OutputLimit(stream.usage)
	case "STOP":
	// Gemini stopped because of the content, so it would stop the same request again.
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_RECITATION":
		return core.Turn{}, stream.provider.StreamRejection("gemini", "the answer was blocked: "+stream.finishReason)
	default:
		return core.Turn{}, stream.provider.StreamFailure("gemini", "finish reason "+stream.finishReason)
	}
	wireParts := make([]any, 0, len(stream.parts))
	for _, built := range stream.parts {
		entry := map[string]any{}
		switch {
		case built.functionCall != nil:
			entry["functionCall"] = built.functionCall
		case built.isText:
			entry["text"] = built.text.String()
			if built.thought {
				entry["thought"] = true
			}
		}
		if built.thoughtSignature != "" {
			entry["thoughtSignature"] = built.thoughtSignature
		}
		if len(entry) > 0 {
			wireParts = append(wireParts, entry)
		}
	}
	replay, err := textutil.EncodeJSON([]any{map[string]any{"parts": wireParts, "role": "model"}})
	if err != nil {
		return core.Turn{}, err
	}
	return stream.provider.Turn(core.ProtocolGemini, transport.Response{
		ID:        stream.id,
		Replay:    replay,
		ReasonKey: "finish_reason",
		Reason:    stream.finishReason,
		Usage:     stream.usage,
	}, nil)
}
