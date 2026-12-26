package transport

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// Parts is a projection split into the three places every protocol puts them: the system instructions, the tool declarations and the ordered conversation items.
type Parts struct {
	System json.RawMessage
	Tools  json.RawMessage
	Items  Items
}

// Items holds the conversation items of a request as the stored text, without decoding them. A long conversation has megabytes of history, and decoding every item and encoding it again cost several milliseconds on every step of a run, although the stored bytes are already the protocol's JSON.
type Items struct {
	// chunks holds each history segment's items as the text between its array brackets, still separated by commas. Empty segments are left out.
	chunks [][]byte
}

// Split sorts projection segments into request parts. Every segment other than the system and tools segments holds a JSON array of items already rendered for the protocol, so their order is the conversation order. The store checks every segment when it writes it, so the arrays are only unwrapped here, not checked again.
func Split(segments []core.Segment) (Parts, error) {
	var parts Parts
	for _, segment := range segments {
		switch segment.Role {
		case core.SegmentSystem:
			parts.System = segment.JSON
		case core.SegmentTools:
			parts.Tools = segment.JSON
		default:
			chunk, err := arrayContents(segment.JSON)
			if err != nil {
				return Parts{}, err
			}
			if len(chunk) > 0 {
				parts.Items.chunks = append(parts.Items.chunks, chunk)
			}
		}
	}
	return parts, nil
}

// arrayContents returns the text between the brackets of a JSON array.
func arrayContents(array []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(array)
	if len(trimmed) < 2 || trimmed[0] != '[' || trimmed[len(trimmed)-1] != ']' {
		return nil, errors.New("history segment is not a JSON array")
	}
	return bytes.TrimSpace(trimmed[1 : len(trimmed)-1]), nil
}

// Prepend puts one item before all others, as Chat Completions does with its system message.
func (items *Items) Prepend(item json.RawMessage) {
	items.chunks = append([][]byte{item}, items.chunks...)
}

// ReplaceFirst passes the first item to change and puts the result in its place. Only the first segment is decoded, which is small next to the rest of the history.
func (items *Items) ReplaceFirst(change func(json.RawMessage) (json.RawMessage, error)) error {
	if len(items.chunks) == 0 {
		return nil
	}
	decoded, err := decodeChunk(items.chunks[0])
	if err != nil {
		return err
	}
	if decoded[0], err = change(decoded[0]); err != nil {
		return err
	}
	items.chunks[0] = bytes.Join(asBytes(decoded), []byte{','})
	return nil
}

// decoded returns every item as its own value, for the rare request that cannot be spliced.
func (items Items) decoded() ([]json.RawMessage, error) {
	all := []json.RawMessage{}
	for _, chunk := range items.chunks {
		decoded, err := decodeChunk(chunk)
		if err != nil {
			return nil, err
		}
		all = append(all, decoded...)
	}
	return all, nil
}

// decodeChunk splits one segment's items into separate values. Decoding into raw messages keeps every item's bytes as they were.
func decodeChunk(chunk []byte) ([]json.RawMessage, error) {
	var decoded []json.RawMessage
	if err := json.Unmarshal(append(append([]byte{'['}, chunk...), ']'), &decoded); err != nil {
		return nil, err
	}
	if len(decoded) == 0 {
		return nil, errors.New("empty history segment")
	}
	return decoded, nil
}

// asBytes converts raw messages for bytes.Join.
func asBytes(values []json.RawMessage) [][]byte {
	converted := make([][]byte, len(values))
	for index, value := range values {
		converted[index] = value
	}
	return converted
}

// Encode renders request with items as the array in field. It encodes the request with an empty array there and then writes the stored items into that array as text, which gives the same bytes as encoding the decoded items, because the stored items came from the same encoder. When the empty array cannot be found exactly once, for example because a schema contains a field of the same name, it encodes the decoded items instead.
func Encode(request map[string]any, field string, items Items) ([]byte, error) {
	request[field] = []json.RawMessage{}
	rendered, err := textutil.EncodeJSON(request)
	if err != nil {
		return nil, err
	}
	placeholder := []byte(`"` + field + `":[]`)
	if bytes.Count(rendered, placeholder) != 1 {
		if request[field], err = items.decoded(); err != nil {
			return nil, err
		}
		return textutil.EncodeJSON(request)
	}
	// The items go just before the placeholder's closing bracket.
	at := bytes.Index(rendered, placeholder) + len(placeholder) - 1
	size := len(rendered)
	for _, chunk := range items.chunks {
		size += len(chunk) + 1
	}
	body := make([]byte, 0, size)
	body = append(body, rendered[:at]...)
	body = append(body, bytes.Join(items.chunks, []byte{','})...)
	return append(body, rendered[at:]...), nil
}

// CacheControl is the request-level prompt cache marker. Endpoints that accept it default to a five-minute lifetime, which is also the cheapest write.
func CacheControl(ttl string) map[string]string {
	if ttl == "" {
		ttl = "5m"
	}
	return map[string]string{"type": "ephemeral", "ttl": ttl}
}

// Usage builds turn usage for protocols whose input total includes cache reads and cache writes. The uncached remainder is derived only when the reported subdivisions fit inside the total, so an inconsistent report fails the turn instead of producing a wrong cost.
func Usage(input, output, cached, written *int64) (core.Usage, error) {
	usage := core.ReportedUsage(input, output)
	usage.Cached, usage.CacheWrite = cached, written
	if usage.Input < 0 || usage.Output < 0 || cached != nil && (*cached < 0 || !usage.InputUnknown && *cached > usage.Input) {
		return core.Usage{}, errors.New("invalid provider usage")
	}
	if usage.InputUnknown || cached == nil {
		return usage, nil
	}
	uncached := usage.Input - *cached
	if written != nil {
		if *written < 0 || *written > uncached {
			return core.Usage{}, errors.New("invalid cache-write usage")
		}
		uncached -= *written
	}
	usage.Uncached = &uncached
	return usage, nil
}

// StreamFailure reports an error event inside an otherwise successful response. The provider's message usually names the cause (overload, quota, moderation), so it is kept, flattened to one bounded line with the credential and endpoint removed.
func (options Options) StreamFailure(label, message string) error {
	// Redaction runs first so that truncation cannot cut a secret into an unrecognisable prefix.
	message = strings.Join(strings.Fields(textutil.Redact(message, options.Key, options.URL)), " ")
	if len(message) > 300 {
		cut := 300
		for cut > 0 && !utf8.RuneStart(message[cut]) {
			cut--
		}
		message = message[:cut] + "..."
	}
	// A stream that fails after it started is a provider or network failure that the same request can survive later.
	if message == "" {
		return &core.ProviderError{Cause: core.CauseProviderUnavailable, Err: errors.New(label + " stream failed")}
	}
	return &core.ProviderError{Cause: core.CauseProviderUnavailable, Err: errors.New(label + " stream failed: " + message)}
}

// StreamRejection reports an answer that the provider refused because of its content, in the same bounded form as StreamFailure. The same request would be refused again, so it is not retried.
func (options Options) StreamRejection(label, message string) error {
	err := options.StreamFailure(label, message)
	var failure *core.ProviderError
	if errors.As(err, &failure) {
		failure.Cause = core.CauseProviderRejected
	}
	return err
}

// ErrMemoryPressure marks a stream that a local server stopped because the machine ran low on memory. The partial answer is discarded and the turn retried within core.PhysicalAttempts.
var ErrMemoryPressure = errors.New("provider stream failed (memory_pressure): local server ran out of memory while answering; use a shorter prompt or compact the conversation")

// MemoryPressureError builds the retryable ProviderError for a memory_pressure stream error event.
func MemoryPressureError() error {
	return &core.ProviderError{Cause: core.CauseProviderUnavailable, Type: "memory_pressure", Err: ErrMemoryPressure}
}

// Record encodes what a message protocol keeps of a completed stream for validation: the finish reason under the protocol's own key, the replay derived from the stream, and any unknown delta types the parser ignored. Individual SSE frames are not retained, because validation checks only the replay against the declared turn.
func Record(reasonKey, reason string, replay json.RawMessage, ignoredDeltas []string) (json.RawMessage, error) {
	record := map[string]any{reasonKey: reason, "replay": replay}
	if len(ignoredDeltas) > 0 {
		record["ignored_deltas"] = ignoredDeltas
	}
	return textutil.EncodeJSON(record)
}
