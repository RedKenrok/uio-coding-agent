package openairesponses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/openaiauth"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/sse"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// responseCompleted is the status of a Responses response that finished. It is the provider's own value, which only happens to share its spelling with a run status.
const responseCompleted = "completed"

// Provider adds Responses replay identity and subscription credentials to the shared transport.
type Provider struct {
	transport.Options
	Token        func(context.Context) (string, error)
	Subscription bool
	// ReasoningSummary asks for a readable summary of the reasoning. It arrives as summary text inside the reasoning item, which the replay keeps byte for byte.
	ReasoningSummary bool
}

// Request renders a request's projection segments and cache key as a Responses request body. Nothing is stored server-side, so every request carries the full replayable input, including the encrypted reasoning that a later request needs.
func (provider *Provider) Request(modelRequest core.Request) ([]byte, error) {
	segments, err := projection.For(core.ProtocolResponses).FoldNotes(modelRequest.Segments)
	if err != nil {
		return nil, err
	}
	parts, err := transport.Split(segments)
	if err != nil {
		return nil, err
	}
	instructions := parts.System
	if len(instructions) > 0 && instructions[0] != '"' {
		var wrapped struct{ System string }
		if err := json.Unmarshal(instructions, &wrapped); err != nil {
			return nil, err
		}
		if instructions, err = textutil.EncodeJSON(wrapped.System); err != nil {
			return nil, err
		}
	}
	request := map[string]any{"model": provider.Model, "store": false, "stream": true, "instructions": instructions, "include": []string{"reasoning.encrypted_content"}}
	// A standalone request outside a conversation, such as summary generation, has no cache to share and sends no key.
	if modelRequest.CacheKey != "" {
		request["prompt_cache_key"] = modelRequest.CacheKey
	}
	if len(parts.Tools) > 0 {
		request["tools"] = parts.Tools
	}
	reasoning := map[string]string{}
	if provider.Effort != "" {
		reasoning["effort"] = provider.EffortValue()
	}
	if provider.ReasoningSummary {
		reasoning["summary"] = "auto"
	}
	if len(reasoning) > 0 {
		request["reasoning"] = reasoning
	}
	if !provider.Subscription {
		maxOutput := provider.MaxOutput
		if modelRequest.MaxOutput > 0 {
			maxOutput = modelRequest.MaxOutput
		}
		request["max_output_tokens"] = maxOutput
	}
	if len(provider.Schema) > 0 {
		request["text"] = map[string]any{"format": map[string]any{"type": "json_schema", "name": transport.SchemaName, "schema": provider.Schema, "strict": true}}
	}
	return transport.Encode(request, "input", parts.Items)
}

// dialect names the sign-in remedy that fits the selected provider, because an OpenAI API key and a ChatGPT subscription are configured in different ways. The subscription endpoint also needs the cache key as a session_id header: in live runs it reported no cache reads for a stable prefix with prompt_cache_key alone, and consistent reads with the header.
func (provider *Provider) dialect(cacheKey string) transport.Dialect {
	dialect := transport.Dialect{Path: "/responses", RequireKey: true, Usage: transport.UsageFields{Input: "input_tokens", Output: "output_tokens"}}
	switch {
	case provider.Subscription:
		dialect.MissingKey = fmt.Errorf("chatgpt credentials unavailable: %w", openaiauth.ErrNotSignedIn)
		session := cacheKey
		dialect.Authorize = func(header http.Header, token string) {
			header.Set("Authorization", "Bearer "+token)
			if session != "" {
				header.Set("session_id", session)
			}
		}
		dialect.Reject = func(status int, code, requestID, message string) error {
			return openaiauth.PlanFailure(status, code, requestID, message, provider.Key)
		}
	// Only OpenAI's own API is also reachable with a ChatGPT sign-in, so only its key error names that way.
	case provider.URL == "https://api.openai.com/v1" && provider.KeyEnv != "":
		dialect.MissingKey = fmt.Errorf("%s credentials unavailable; set %s; to use ChatGPT sign-in, select --model chatgpt/MODEL_ID (login alone does not select the provider)", provider.ProviderName, provider.KeyEnv)
	}
	return dialect
}

// Next refreshes the subscription token when one is configured, then sends the request and streams the answer.
func (provider *Provider) Next(ctx context.Context, request core.Request, delta func(string)) (core.Turn, error) {
	if provider.Token != nil {
		key, err := provider.Token(ctx)
		if err != nil {
			return core.Turn{}, err
		}
		provider.Key = key
	}
	return provider.Run(ctx, provider.dialect(request.CacheKey), request, func() ([]byte, error) { return provider.Request(request) }, delta, provider.Stream)
}

// Checkpoint asks for a compaction of the segments with a compaction_trigger item after them, as the compaction guide documents for API keys. The answer must hold one compaction item and no message or call; the turn then returns its whole output as Checkpoint, because the guide replays that output first in the next input. Any other answer returns a turn without Checkpoint.
func (provider *Provider) Checkpoint(ctx context.Context, request core.Request) (core.Turn, error) {
	request.Segments = append(slices.Clone(request.Segments), core.Segment{Role: core.SegmentUser, JSON: json.RawMessage(`[{"type":"compaction_trigger"}]`)})
	turn, err := provider.Next(ctx, request, func(string) {})
	if err != nil {
		return turn, err
	}
	var items []struct{ Type string }
	if err = json.Unmarshal(turn.Replay, &items); err != nil {
		return turn, err
	}
	compactions := 0
	for _, item := range items {
		switch item.Type {
		case "compaction":
			compactions++
		case "reasoning":
		default:
			return turn, nil
		}
	}
	if compactions == 1 {
		turn.Checkpoint = turn.Replay
	}
	return turn, nil
}

// Stream reads a Responses event stream into a turn. A response only counts once its completed event arrived, and its output items must be consistent, because the output is stored and replayed on later requests.
func (provider *Provider) Stream(body io.Reader, delta func(string)) (core.Turn, error) {
	var turn core.Turn
	completed := false
	finishedItems := map[int]json.RawMessage{}
	limit := provider.Limit()
	err := sse.Read(body, limit, func(data []byte) error {
		if string(data) == "[DONE]" {
			return nil
		}
		var event struct {
			Type        string
			Delta       string
			Message     string
			Code        string
			Error       struct{ Code, Message string }
			Response    json.RawMessage
			Item        json.RawMessage
			OutputIndex *int `json:"output_index"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			return errors.New("malformed Responses event")
		}
		// A reasoning or function call item starts before any text and streams its own deltas; both are output, so they count toward the first output time.
		if event.Type == "response.output_item.added" || strings.HasSuffix(event.Type, ".delta") && event.Type != "response.output_text.delta" {
			delta("")
		}
		switch event.Type {
		case "response.output_item.done":
			if completed || event.OutputIndex == nil || *event.OutputIndex < 0 || len(event.Item) == 0 || !json.Valid(event.Item) {
				return errors.New("invalid completed output item")
			}
			if _, duplicate := finishedItems[*event.OutputIndex]; duplicate {
				return errors.New("duplicate completed output item")
			}
			finishedItems[*event.OutputIndex] = event.Item
		case "response.output_text.delta":
			if completed {
				return errors.New("delta after completion")
			}
			delta(event.Delta)
		case "response.completed":
			if completed {
				return errors.New("duplicate completed response")
			}
			var err error
			if turn, err = provider.completed(event.Response, finishedItems); err != nil {
				return err
			}
			completed = true
		case "response.incomplete":
			var details struct {
				Incomplete struct {
					Reason string
					// StopDetail is sent by oiu next to the reason (see transport.FullOutput).
					StopDetail json.RawMessage `json:"oiu_stop_detail"`
				} `json:"incomplete_details"`
				Usage reportedUsage
			}
			// Malformed optional details still produce the same output-limit error below.
			_ = json.Unmarshal(event.Response, &details)
			if details.Incomplete.Reason != "" && details.Incomplete.Reason != "max_output_tokens" {
				return errors.New("provider returned an incomplete response")
			}
			usage, err := details.Usage.counts()
			if err != nil {
				usage = core.ReportedUsage(nil, nil)
			}
			if details.Incomplete.Reason == "" {
				return transport.OutputLimit(usage)
			}
			return transport.FullOutput(details.Incomplete.StopDetail, usage)
		case "response.failed", "error":
			message, code := failureMessage(event.Message, event.Code, event.Error, event.Response)
			if code == "memory_pressure" {
				return transport.MemoryPressureError()
			}
			// A plan usage limit can also end a stream that already started, and then needs the same handling as the HTTP error.
			if provider.Subscription {
				if planErr := openaiauth.PlanFailure(0, code, "", message, provider.Key); planErr != nil {
					return planErr
				}
			}
			return provider.StreamFailure("responses", message)
		}
		return nil
	})
	if err != nil {
		return core.Turn{}, err
	}
	if !completed {
		return core.Turn{}, transport.Incomplete("Responses")
	}
	return turn, nil
}

// reportedUsage is the usage object of a Responses response.
type reportedUsage struct {
	Input   *int64 `json:"input_tokens"`
	Output  *int64 `json:"output_tokens"`
	Details struct {
		Cached  *int64 `json:"cached_tokens"`
		Written *int64 `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
	OutputDetails struct {
		Reasoning *int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

// counts converts the reported counters, or refuses counters that contradict each other.
func (reported reportedUsage) counts() (core.Usage, error) {
	usage, err := transport.Usage(reported.Input, reported.Output, reported.Details.Cached, reported.Details.Written)
	usage.Reasoning = reported.OutputDetails.Reasoning
	return usage, err
}

// completed builds the turn from a completed response. Its output must hold at least one item; when the envelope left it empty, the items the stream finished take its place, in index order.
func (provider *Provider) completed(response json.RawMessage, finishedItems map[int]json.RawMessage) (core.Turn, error) {
	var completedResponse struct {
		ID     string
		Status string
		Output json.RawMessage
		Usage  reportedUsage
	}
	if err := json.Unmarshal(response, &completedResponse); err != nil {
		return core.Turn{}, err
	}
	if completedResponse.Status != responseCompleted {
		return core.Turn{}, errors.New("completed event has incomplete response")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(completedResponse.Output, &items); err != nil {
		return core.Turn{}, errors.New("invalid completed response output")
	}
	output := completedResponse.Output
	if len(items) == 0 && len(finishedItems) > 0 {
		// Subscription responses can leave the final envelope empty. Only done items from a completed response are replayable, and the envelope is rebuilt with them, so the turn is checked like any other: its replay must equal the envelope's output.
		for index := range len(finishedItems) {
			item, present := finishedItems[index]
			if !present {
				return core.Turn{}, errors.New("completed output items have a missing index")
			}
			items = append(items, item)
		}
		var err error
		if output, err = textutil.EncodeJSON(items); err != nil {
			return core.Turn{}, err
		}
		var envelope map[string]json.RawMessage
		if err = json.Unmarshal(response, &envelope); err != nil {
			return core.Turn{}, err
		}
		envelope["output"] = output
		if response, err = textutil.EncodeJSON(envelope); err != nil {
			return core.Turn{}, err
		}
	}
	if len(items) == 0 {
		return core.Turn{}, errors.New("completed Responses response has no output items")
	}
	raw, err := textutil.EncodeJSON(response)
	if err != nil {
		return core.Turn{}, err
	}
	replay, err := textutil.EncodeJSON(output)
	if err != nil {
		return core.Turn{}, err
	}
	usage, err := completedResponse.Usage.counts()
	if err != nil {
		return core.Turn{}, err
	}
	return provider.Turn(core.ProtocolResponses, transport.Response{ID: completedResponse.ID, Replay: replay, Raw: raw, Usage: usage}, nil)
}

// failureMessage reads the message and code of a failure event. The documented error event carries them at the top level, the subscription route nests them in an error object, and a failed response carries them in the response's error object.
func failureMessage(message, code string, nested struct{ Code, Message string }, response json.RawMessage) (string, string) {
	if message == "" {
		message, code = nested.Message, nested.Code
	}
	if message == "" {
		var failed struct {
			Error struct{ Code, Message string }
		}
		// A malformed failure still fails the stream, only without the provider's wording.
		_ = json.Unmarshal(response, &failed)
		message, code = failed.Error.Message, failed.Error.Code
	}
	return message, code
}

// Provider must satisfy the interfaces the agent loop calls.
var _ core.Provider = (*Provider)(nil)
var _ core.CheckpointProvider = (*Provider)(nil)
