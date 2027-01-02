package anthropic

import (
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

// streamBlock accumulates one content block while its deltas arrive, so it can be stored whole once the block stops. Fields holds the block as it started; texts holds the text, thinking or signature each delta adds to, which is encoded into Fields once, when the block stops, because encoding the whole text again on every delta costs the square of its length.
type streamBlock struct {
	Fields  map[string]json.RawMessage
	Input   strings.Builder
	texts   map[string]*strings.Builder
	Stopped bool
}

// messageEvent is one event of a Messages stream. Usage stays raw, because messageStream.setUsage reads it with its own checks.
type messageEvent struct {
	Type    string
	Index   *int
	Message struct {
		ID    string
		Usage json.RawMessage
	}
	Content map[string]json.RawMessage `json:"content_block"`
	Delta   map[string]json.RawMessage
	Usage   json.RawMessage
	Error   struct {
		Type    string
		Code    string
		Message string
	}
}

// messageUsage is the usage object of a message_start or message_delta event. A missing or null counter stays nil, so the turn keeps it unknown. cache_creation and iterations have checks of their own, so they stay raw.
type messageUsage struct {
	Input      *int64          `json:"input_tokens"`
	Output     *int64          `json:"output_tokens"`
	CacheRead  *int64          `json:"cache_read_input_tokens"`
	CacheWrite *int64          `json:"cache_creation_input_tokens"`
	Lifetimes  json.RawMessage `json:"cache_creation"`
	Iterations json.RawMessage `json:"iterations"`
}

// messageStream is the state of one Messages stream while its events arrive. Each event type has its own method, and finish turns the state into the turn.
type messageStream struct {
	provider      *Provider
	delta         func(string)
	blocks        map[int]*streamBlock
	ignoredDeltas []string
	usage         core.Usage
	id, stop      string
	// stopDetail is sent by oiu next to the stop reason (see transport.FullOutput).
	stopDetail json.RawMessage
	started    bool
	done       bool
}

// Stream reads a Messages event stream into a turn. Content blocks are reassembled from their deltas and kept in order with their signatures, because the replay must match what the provider signed. Usage is summed from the start and delta events, and an inconsistent cache breakdown fails the turn.
func (provider *Provider) Stream(body io.Reader, delta func(string)) (core.Turn, error) {
	stream := &messageStream{provider: provider, delta: delta, blocks: map[int]*streamBlock{}, usage: core.ReportedUsage(nil, nil)}
	if err := sse.Read(body, provider.Limit(), stream.handle); err != nil {
		return core.Turn{}, err
	}
	return stream.finish()
}

// handle checks one event and passes it to the method of its type.
func (stream *messageStream) handle(data []byte) error {
	if stream.done {
		return errors.New("anthropic data after message stop")
	}
	if !utf8.Valid(data) || !json.Valid(data) {
		return errors.New("malformed Anthropic event")
	}
	var event messageEvent
	if err := json.Unmarshal(data, &event); err != nil {
		return err
	}
	switch event.Type {
	case "error":
		if event.Error.Code == "memory_pressure" || event.Error.Type == "memory_pressure" {
			return transport.MemoryPressureError()
		}
		return stream.provider.StreamFailure("anthropic", event.Error.Message)
	case "message_start":
		return stream.messageStart(event)
	case "content_block_start":
		return stream.blockStart(event)
	case "content_block_delta":
		return stream.blockDelta(event)
	case "content_block_stop":
		return stream.blockStop(event)
	case "message_delta":
		return stream.messageDelta(event)
	case "message_stop":
		if !stream.started || stream.stop == "" {
			return errors.New("message stopped without finish reason")
		}
		stream.done = true
	}
	// Pings and new transport notifications do not change the completed content contract.
	return nil
}

// messageStart opens the message and reads its first usage.
func (stream *messageStream) messageStart(event messageEvent) error {
	if stream.started {
		return errors.New("duplicate message start")
	}
	stream.started = true
	stream.id = event.Message.ID
	return stream.setUsage(event.Message.Usage)
}

// blockStart opens a content block at its index.
func (stream *messageStream) blockStart(event messageEvent) error {
	if !stream.started || stream.stop != "" || event.Index == nil || *event.Index < 0 || event.Content == nil {
		return errors.New("invalid content start")
	}
	if stream.blocks[*event.Index] != nil {
		return errors.New("duplicate content block")
	}
	stream.blocks[*event.Index] = &streamBlock{Fields: event.Content, texts: map[string]*strings.Builder{}}
	// Every block, including thinking and tool input, is output, so its start counts toward the first output time before any text arrives.
	stream.delta("")
	return nil
}

// open returns the block an event names, which must have started and not stopped yet.
func (stream *messageStream) open(event messageEvent) (*streamBlock, error) {
	if event.Index == nil {
		return nil, errors.New("missing content index")
	}
	current := stream.blocks[*event.Index]
	if current == nil || current.Stopped {
		return nil, errors.New("delta for missing or stopped content")
	}
	return current, nil
}

// deltaFields maps each text delta type to the delta field it carries and the block type it may extend. The field has the same name in the delta and in the block.
var deltaFields = map[string]struct{ field, block string }{
	"text_delta":      {"text", "text"},
	"thinking_delta":  {"thinking", "thinking"},
	"signature_delta": {"signature", "thinking"},
}

// blockDelta adds a fragment of text, thinking, signature or tool input to its block.
func (stream *messageStream) blockDelta(event messageEvent) error {
	current, err := stream.open(event)
	if err != nil {
		return err
	}
	deltaType := fieldType(event.Delta)
	// Thinking and tool input show that the model still works, so they count as output although no text is shown.
	if deltaType != "text_delta" {
		stream.delta("")
	}
	if deltaType == "input_json_delta" {
		if fieldType(current.Fields) != "tool_use" {
			return errors.New("input delta for non-tool block")
		}
		var part string
		if err := json.Unmarshal(event.Delta["partial_json"], &part); err != nil {
			return err
		}
		current.Input.WriteString(part)
		return nil
	}
	target, known := deltaFields[deltaType]
	if !known {
		// A new kind of delta, such as citations added to text, is extra detail the answer does not need. A tool block's input is what runs, so a delta that might change it is refused instead.
		if fieldType(current.Fields) == "tool_use" {
			return fmt.Errorf("unsupported content delta %s for a tool call", deltaType)
		}
		if deltaType != "" && !slices.Contains(stream.ignoredDeltas, deltaType) {
			stream.ignoredDeltas = append(stream.ignoredDeltas, deltaType)
		}
		return nil
	}
	if fieldType(current.Fields) != target.block {
		return fmt.Errorf("%s delta for non-%s block", strings.TrimSuffix(deltaType, "_delta"), target.block)
	}
	builder := current.texts[target.field]
	if builder == nil {
		builder = &strings.Builder{}
		var earlier string
		// A missing field is the empty initial fragment.
		_ = json.Unmarshal(current.Fields[target.field], &earlier)
		builder.WriteString(earlier)
		current.texts[target.field] = builder
	}
	var part string
	if err := json.Unmarshal(event.Delta[target.field], &part); err != nil {
		return err
	}
	builder.WriteString(part)
	if deltaType == "text_delta" {
		stream.delta(part)
	}
	return nil
}

// blockStop closes a block and stores what its deltas built: the texts, each encoded once, and the tool input, which must be valid JSON.
func (stream *messageStream) blockStop(event messageEvent) error {
	current, err := stream.open(event)
	if err != nil {
		return err
	}
	current.Stopped = true
	for field, builder := range current.texts {
		encoded, err := textutil.EncodeJSON(builder.String())
		if err != nil {
			return err
		}
		current.Fields[field] = encoded
	}
	if current.Input.Len() > 0 {
		if !json.Valid([]byte(current.Input.String())) {
			return errors.New("invalid tool input fragments")
		}
		current.Fields["input"] = json.RawMessage(current.Input.String())
	}
	return nil
}

// messageDelta reads the stop reason, which may arrive only once, and the usage so far.
func (stream *messageStream) messageDelta(event messageEvent) error {
	if !stream.started {
		return errors.New("message delta before start")
	}
	if reason := event.Delta["stop_reason"]; len(reason) > 0 && string(reason) != "null" {
		if stream.stop != "" {
			return errors.New("duplicate stop reason")
		}
		if err := json.Unmarshal(reason, &stream.stop); err != nil {
			return err
		}
		stream.stopDetail = event.Delta["oiu_stop_detail"]
	}
	return stream.setUsage(event.Usage)
}

// setUsage takes every counter a usage object reports, replacing what an earlier event reported.
func (stream *messageStream) setUsage(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var reported messageUsage
	if json.Unmarshal(raw, &reported) != nil {
		return errors.New("invalid Anthropic usage")
	}
	if len(reported.Lifetimes) > 0 && string(reported.Lifetimes) != "null" {
		var breakdown struct {
			Five *int64 `json:"ephemeral_5m_input_tokens"`
			Hour *int64 `json:"ephemeral_1h_input_tokens"`
		}
		if json.Unmarshal(reported.Lifetimes, &breakdown) != nil || breakdown.Five != nil && *breakdown.Five < 0 || breakdown.Hour != nil && *breakdown.Hour < 0 {
			return errors.New("invalid Anthropic cache lifetime usage")
		}
		stream.usage.CacheWrite5m, stream.usage.CacheWrite1h = breakdown.Five, breakdown.Hour
	}
	for _, counter := range []*int64{reported.Input, reported.Output, reported.CacheRead, reported.CacheWrite} {
		if counter != nil && *counter < 0 {
			return errors.New("invalid Anthropic usage")
		}
	}
	if reported.Input != nil {
		stream.usage.Uncached, stream.usage.InputUnknown = reported.Input, false
	}
	if reported.Output != nil {
		stream.usage.Output, stream.usage.OutputUnknown = *reported.Output, false
	}
	if reported.CacheRead != nil {
		stream.usage.Cached = reported.CacheRead
	}
	if reported.CacheWrite != nil {
		stream.usage.CacheWrite = reported.CacheWrite
	}
	return iterationUsage(reported.Iterations, &stream.usage)
}

// finish checks that the message ended as the protocol requires and builds the turn from its blocks in index order.
func (stream *messageStream) finish() (core.Turn, error) {
	if !stream.done {
		return core.Turn{}, transport.Incomplete("Anthropic")
	}
	switch stream.stop {
	case "max_tokens":
		usage := stream.usage
		totalInput(&usage)
		return core.Turn{}, transport.FullOutput(stream.stopDetail, usage)
	case "model_context_window_exceeded":
		// The request fit when it was sent, but input and output together reached the window. The run compacts and repeats the step, as after a context rejection.
		return core.Turn{}, &core.LimitError{Kind: core.LimitContext, Message: "provider context limit reached"}
	case "pause_turn":
		// Anthropic pauses a long turn of its own server tools, which uio never declares, and expects the paused answer back to continue it. uio has no step that sends an answer back without a user message, so the paused answer is dropped and the request counts as a provider failure a retry can fix.
		return core.Turn{}, &core.ProviderError{Cause: core.CauseProviderUnavailable, Err: errors.New("anthropic paused the turn")}
	case "schema_enforcement_failed":
		// Claude 5.6 models can stop without output that matches the schema. The output is missing or unfinished, so it is dropped and the request counts as a provider failure a retry can fix.
		return core.Turn{}, &core.ProviderError{Cause: core.CauseProviderUnavailable, Err: errors.New("anthropic could not match the schema")}
	case "compaction":
		return stream.provider.compaction(stream.blocks, stream.usage, stream.id, stream.ignoredDeltas)
	case "end_turn", "tool_use", "refusal", "stop_sequence":
	default:
		return core.Turn{}, errors.New("unsupported Anthropic stop reason")
	}
	content := []any{}
	for index := range len(stream.blocks) {
		finished := stream.blocks[index]
		if finished == nil || !finished.Stopped {
			return core.Turn{}, errors.New("unfinished content block")
		}
		content = append(content, finished.Fields)
	}
	if stream.stop == "refusal" && len(content) == 0 {
		content = append(content, map[string]string{"type": "text", "text": "The provider refused this request."})
	}
	replay, err := textutil.EncodeJSON([]any{map[string]any{"role": "assistant", "content": content}})
	if err != nil {
		return core.Turn{}, err
	}
	usage := stream.usage
	if usage.CacheWrite != nil && usage.CacheWrite5m != nil && usage.CacheWrite1h != nil && (*usage.CacheWrite1h > *usage.CacheWrite || *usage.CacheWrite5m != *usage.CacheWrite-*usage.CacheWrite1h) {
		return core.Turn{}, errors.New("anthropic cache lifetime usage disagrees with creation total")
	}
	totalInput(&usage)
	stop := stream.stop
	return stream.provider.Turn(core.ProtocolAnthropic, transport.Response{ID: stream.id, Replay: replay, ReasonKey: "stop_reason", Reason: stop, IgnoredDeltas: stream.ignoredDeltas, Usage: usage}, func(text string, calls []core.Call) error {
		if len(calls) > 0 && stop != "tool_use" || len(calls) == 0 && stop == "tool_use" {
			return errors.New("tool declarations disagree with stop reason")
		}
		if stop == "refusal" && text == "" {
			return errors.New("refusal has no user-visible explanation")
		}
		return nil
	})
}

// fieldType returns the type field of a block or delta. A missing or malformed type is empty, which the validation of the event then refuses.
func fieldType(fields map[string]json.RawMessage) string {
	var typeName string
	_ = json.Unmarshal(fields["type"], &typeName)
	return typeName
}
