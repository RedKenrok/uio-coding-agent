package openaichat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/sse"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// chatEvent is one event of a Chat Completions stream.
type chatEvent struct {
	ID      string
	Error   json.RawMessage
	Usage   *chatUsage
	Choices []chatChoice
}

// chatUsage is the usage object a Chat stream reports, usually in its last event. A missing counter stays nil, so the turn keeps it unknown.
type chatUsage struct {
	Prompt     *int64 `json:"prompt_tokens"`
	Completion *int64 `json:"completion_tokens"`
	Total      *int64 `json:"total_tokens"`
	// Cost is what OpenRouter charged for the request, in US dollars.
	Cost    *float64 `json:"cost"`
	Details struct {
		Cached  *int64 `json:"cached_tokens"`
		Written *int64 `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionDetails struct {
		Reasoning *int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

// chatChoice is one choice of an event. Its delta stays a map, because which fields a server sends, and which of them are replayed, differs between servers.
type chatChoice struct {
	Index  int
	Delta  map[string]json.RawMessage
	Finish *string `json:"finish_reason"`
	// StopDetail is sent by oiu next to the finish reason (see transport.FullOutput).
	StopDetail json.RawMessage `json:"oiu_stop_detail"`
}

// toolFragment is one piece of a tool call as it streams.
type toolFragment struct {
	Index        *int
	ID           string
	Type         string
	ExtraContent json.RawMessage `json:"extra_content"`
	Function     struct {
		Name      string
		Arguments string
	}
}

// streamedCall accumulates one tool call whose name and arguments arrive in fragments across several events.
type streamedCall struct {
	ID        string
	Type      string
	Name      string
	Arguments strings.Builder
	// ExtraContent holds the provider's own data about the call, such as the thought signature Gemini requires back with each call it made.
	ExtraContent json.RawMessage
}

// chatStream is the state of one Chat stream while its events arrive. Each part of an event has its own method, and finish turns the state into the turn. Streamed strings are kept in builders and encoded once at the end, because encoding them again for every fragment costs the square of their length.
type chatStream struct {
	provider *Provider
	delta    func(string)
	// extras holds the replayed fields that are not text, calls or reasoning details: objects as they arrived, and strings in extraTexts until the end.
	extras     map[string]json.RawMessage
	extraTexts map[string]*strings.Builder
	details    reasoningDetails
	calls      map[int]*streamedCall
	text       strings.Builder
	id, finish string
	stopDetail json.RawMessage
	done       bool
	usage      core.Usage
}

// Stream reads a Chat Completions event stream into a turn. Every event is validated strictly (one choice, no data after the finish, consistent identity), because the turn's replay is stored and sent back on later requests.
func (provider *Provider) Stream(body io.Reader, delta func(string)) (core.Turn, error) {
	stream := &chatStream{provider: provider, delta: delta, extras: map[string]json.RawMessage{}, extraTexts: map[string]*strings.Builder{}, calls: map[int]*streamedCall{}, usage: core.ReportedUsage(nil, nil)}
	if err := sse.Read(body, provider.Limit(), stream.handle); err != nil {
		return core.Turn{}, err
	}
	return stream.finishTurn()
}

// handle checks one event and passes its usage and choices on.
func (stream *chatStream) handle(data []byte) error {
	if stream.done {
		return errors.New("chat data after stream completion")
	}
	if string(data) == "[DONE]" {
		stream.done = true
		return nil
	}
	if !utf8.Valid(data) || !json.Valid(data) {
		return errors.New("malformed chat event")
	}
	var event chatEvent
	if err := json.Unmarshal(data, &event); err != nil {
		return err
	}
	if len(event.Error) > 0 && string(event.Error) != "null" {
		if errorCode(event.Error) == "memory_pressure" {
			return transport.MemoryPressureError()
		}
		return stream.provider.StreamFailure("chat", errorMessage(event.Error))
	}
	// Some servers give each chunk its own ID; the first one names the response.
	if stream.id == "" {
		stream.id = event.ID
	}
	if event.Usage != nil {
		if err := stream.setUsage(event.Usage); err != nil {
			return err
		}
	}
	for _, choice := range event.Choices {
		if err := stream.choice(choice); err != nil {
			return err
		}
	}
	return nil
}

// setUsage takes the usage an event reports.
func (stream *chatStream) setUsage(reported *chatUsage) error {
	cached := reported.Details.Cached
	if cached == nil && stream.provider.GeminiUsage {
		cached = new(int64)
	}
	usage, err := transport.Usage(reported.Prompt, reported.Completion, cached, reported.Details.Written)
	if err != nil {
		return err
	}
	usage.Reasoning = reported.CompletionDetails.Reasoning
	if reported.Cost != nil && *reported.Cost >= 0 {
		usage.ReportedCostUSD = reported.Cost
	}
	// Gemini reports no completion details, and its thinking is the part of the total that neither the prompt nor the completion explains.
	if stream.provider.GeminiUsage && usage.Reasoning == nil && reported.Total != nil && reported.Prompt != nil && reported.Completion != nil {
		if thinking := *reported.Total - *reported.Prompt - *reported.Completion; thinking > 0 {
			usage.Output += thinking
			usage.Reasoning = &thinking
		}
	}
	stream.usage = usage
	return nil
}

// empty reports whether a delta value adds nothing.
func empty(value json.RawMessage) bool {
	return string(value) == "null" || string(value) == `""` || string(value) == "[]"
}

// choice reads the delta of the one choice and its finish reason, which may only repeat itself.
func (stream *chatStream) choice(choice chatChoice) error {
	if choice.Index != 0 {
		return errors.New("unexpected multiple chat choices")
	}
	for key, value := range choice.Delta {
		if stream.finish != "" && key != "role" && !empty(value) {
			return errors.New("chat delta after finish")
		}
	}
	for key, value := range choice.Delta {
		// Reasoning and tool call fragments are output too, even when this profile does not replay them, so they count toward the first output time.
		if key != "role" && key != "content" && key != "refusal" && !empty(value) {
			stream.delta("")
		}
		if err := stream.field(key, value); err != nil {
			return err
		}
	}
	if choice.Finish != nil {
		if stream.finish != "" && stream.finish != *choice.Finish {
			return errors.New("duplicate chat finish")
		}
		stream.finish = *choice.Finish
		if len(choice.StopDetail) > 0 {
			stream.stopDetail = choice.StopDetail
		}
	}
	return nil
}

// field reads one field of a delta.
func (stream *chatStream) field(key string, value json.RawMessage) error {
	switch key {
	case "role":
		// Later chunks of some servers repeat the role as null or an empty string, which adds nothing.
		if empty(value) {
			return nil
		}
		var role string
		if err := json.Unmarshal(value, &role); err != nil || role != "assistant" {
			return errors.New("invalid chat role")
		}
	case "content", "refusal":
		if string(value) == "null" {
			return nil
		}
		var chunk string
		if err := json.Unmarshal(value, &chunk); err != nil {
			return errors.New("invalid chat text")
		}
		stream.text.WriteString(chunk)
		// The first chunk often holds only the role and an empty text, which is not output yet.
		if chunk != "" {
			stream.delta(chunk)
		}
	case "tool_calls":
		return stream.toolFragments(value)
	default:
		if slices.Contains(stream.provider.ReplayFields, key) {
			return stream.replayField(key, value)
		}
	}
	return nil
}

// toolFragments adds the fragments of tool calls to the calls they belong to.
func (stream *chatStream) toolFragments(value json.RawMessage) error {
	var fragments []toolFragment
	if err := json.Unmarshal(value, &fragments); err != nil {
		return err
	}
	for _, fragment := range fragments {
		position := fragment.Index
		// Gemini sends each call whole, with its id and without an index, so such a fragment is the next call. A fragment without both cannot be placed.
		if position == nil && fragment.ID != "" {
			next := len(stream.calls)
			position = &next
		}
		if position == nil || *position < 0 {
			return errors.New("invalid call index")
		}
		pending := stream.calls[*position]
		if pending == nil {
			pending = &streamedCall{}
			stream.calls[*position] = pending
		}
		if len(fragment.ExtraContent) > 0 && string(fragment.ExtraContent) != "null" && slices.Contains(stream.provider.ReplayFields, "extra_content") {
			pending.ExtraContent = fragment.ExtraContent
		}
		pending.ID += fragment.ID
		pending.Name += fragment.Function.Name
		pending.Arguments.WriteString(fragment.Function.Arguments)
		if fragment.Type != "" {
			if pending.Type != "" && pending.Type != fragment.Type {
				return errors.New("call type changed")
			}
			pending.Type = fragment.Type
		}
	}
	return nil
}

// replayField keeps a field the endpoint's profile replays: reasoning details merged as OpenRouter streams them, an object as it came, and a string from all its fragments.
func (stream *chatStream) replayField(key string, value json.RawMessage) error {
	if key == "reasoning_details" {
		var items []json.RawMessage
		if err := json.Unmarshal(value, &items); err != nil {
			return err
		}
		for _, item := range items {
			if err := stream.details.add(item); err != nil {
				return err
			}
		}
		return nil
	}
	if bytes.HasPrefix(value, []byte("{")) {
		// An object field, such as Gemini's extra_content with the signature of a text answer, arrives whole and is replayed as it came.
		stream.extras[key] = append(json.RawMessage(nil), value...)
		delete(stream.extraTexts, key)
		return nil
	}
	var part string
	if err := json.Unmarshal(value, &part); err != nil {
		return fmt.Errorf("unsupported streamed replay field %s", key)
	}
	builder := stream.extraTexts[key]
	if builder == nil {
		builder = &strings.Builder{}
		var earlier string
		// A missing or object field starts an empty fragment.
		_ = json.Unmarshal(stream.extras[key], &earlier)
		builder.WriteString(earlier)
		stream.extraTexts[key] = builder
	}
	builder.WriteString(part)
	return nil
}

// finishTurn checks that the stream finished as the protocol requires and builds the turn's replay message.
func (stream *chatStream) finishTurn() (core.Turn, error) {
	if !stream.done || stream.finish == "" {
		return core.Turn{}, transport.Incomplete("chat")
	}
	switch stream.finish {
	case "length":
		return core.Turn{}, transport.FullOutput(stream.stopDetail, stream.usage)
	case "stop", "tool_calls", "content_filter":
	default:
		return core.Turn{}, errors.New("unsupported chat finish reason")
	}
	// Gemini ends a turn with calls as "stop", so a stop with complete calls is a tool turn too. The calls are checked for completeness below.
	if len(stream.calls) > 0 && stream.finish == "content_filter" {
		return core.Turn{}, errors.New("calls without completed tool finish")
	}
	if stream.finish == "tool_calls" && len(stream.calls) == 0 {
		return core.Turn{}, errors.New("tool finish without calls")
	}
	message := map[string]any{"role": "assistant", "content": stream.text.String()}
	if stream.finish == "content_filter" && stream.text.Len() == 0 {
		message["content"] = "The provider refused this request."
	}
	if len(stream.calls) > 0 {
		tools, err := stream.toolCalls()
		if err != nil {
			return core.Turn{}, err
		}
		message["tool_calls"] = tools
	}
	for key, builder := range stream.extraTexts {
		encoded, err := textutil.EncodeJSON(builder.String())
		if err != nil {
			return core.Turn{}, err
		}
		stream.extras[key] = encoded
	}
	for key, value := range stream.extras {
		message[key] = value
	}
	details, err := stream.details.encode()
	if err != nil {
		return core.Turn{}, err
	}
	if len(details) > 0 {
		message["reasoning_details"] = details
	}
	replay, err := textutil.EncodeJSON([]any{message})
	if err != nil {
		return core.Turn{}, err
	}
	return stream.provider.Turn(core.ProtocolChat, transport.Response{ID: stream.id, Replay: replay, ReasonKey: "finish_reason", Reason: stream.finish, Usage: stream.usage}, nil)
}

// toolCalls returns the streamed calls in index order, in the form the next request replays them.
func (stream *chatStream) toolCalls() ([]any, error) {
	tools := []any{}
	for index := range len(stream.calls) {
		completed := stream.calls[index]
		if completed == nil || completed.ID == "" || completed.Name == "" || completed.Type != "function" || !json.Valid([]byte(completed.Arguments.String())) {
			return nil, errors.New("incomplete chat tool call")
		}
		replayed := map[string]any{"id": completed.ID, "type": completed.Type, "function": map[string]string{"name": completed.Name, "arguments": completed.Arguments.String()}}
		if len(completed.ExtraContent) > 0 {
			replayed["extra_content"] = completed.ExtraContent
		}
		tools = append(tools, replayed)
	}
	return tools, nil
}
