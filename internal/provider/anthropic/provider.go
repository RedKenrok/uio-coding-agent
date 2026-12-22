// Package anthropic preserves ordered, signed Messages blocks across tool calls.
package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// Provider speaks the Anthropic Messages protocol, which keeps ordered, signed content blocks that must be replayed unchanged across tool calls.
type Provider struct {
	transport.Options
	Thinking         string
	ToolChoice       string
	CacheTTL         string
	CacheBreakpoints bool
}

// compactionBeta is the beta header of compaction on demand. The documentation requires it on the request that asks for a compaction and on every later request that carries the block.
const compactionBeta = "compact-2026-09-04"

// dialect authenticates with an API key header instead of a bearer token. Messages error usage reports cache reads and writes outside input_tokens. compaction adds the compaction beta header.
func dialect(compaction bool) transport.Dialect {
	return transport.Dialect{
		Path: "/messages",
		Authorize: func(header http.Header, key string) {
			header.Set("x-api-key", key)
			header.Set("anthropic-version", "2023-06-01")
			if compaction {
				header.Set("anthropic-beta", compactionBeta)
			}
		},
		Usage: transport.UsageFields{Input: "input_tokens", Output: "output_tokens", Excluded: []string{"cache_read_input_tokens", "cache_creation_input_tokens"}},
	}
}

// Request renders the projection segments as a Messages request body. With cache breakpoints enabled it adds the request-level cache marker and a breakpoint after the shared project context.
func (provider *Provider) Request(segments []core.Segment) ([]byte, error) {
	return provider.request(segments, false, 0)
}

// request renders a Messages request body; compaction asks for a compaction of the messages instead of a reply, and maxOutput overrides provider.MaxOutput when positive. A compaction request sends no tool_choice or output schema, because the endpoint rejects a forced choice there and returns a compaction block rather than structured JSON.
func (provider *Provider) request(segments []core.Segment, compaction bool, maxOutput int) ([]byte, error) {
	segments, err := projection.For(core.ProtocolAnthropic).FoldNotes(segments)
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
	request := map[string]any{"model": provider.Model, "system": parts.System, "max_tokens": maxOutput, "stream": true}
	if compaction {
		request["compaction"] = map[string]string{"type": "summarize"}
	}
	if len(parts.Tools) > 0 {
		request["tools"] = parts.Tools
		if provider.ToolChoice != "" && !compaction {
			request["tool_choice"] = map[string]string{"type": provider.ToolChoice}
		}
	}
	if provider.Thinking != "" {
		request["thinking"] = map[string]string{"type": provider.Thinking}
	}
	outputConfig := map[string]any{}
	if provider.Effort != "" {
		outputConfig["effort"] = provider.EffortValue()
	}
	if len(provider.Schema) > 0 && !compaction {
		outputConfig["format"] = map[string]any{"type": "json_schema", "schema": provider.Schema}
	}
	if len(outputConfig) > 0 {
		request["output_config"] = outputConfig
	}
	if provider.CacheBreakpoints {
		request["cache_control"] = transport.CacheControl(provider.CacheTTL)
		if err = parts.Items.ReplaceFirst(func(first json.RawMessage) (json.RawMessage, error) {
			return markSharedContext(first, provider.CacheTTL)
		}); err != nil {
			return nil, err
		}
	}
	return transport.Encode(request, "messages", parts.Items)
}

// markSharedContext places a cache breakpoint after the project context that opens the conversation. The projection renders that context as the first of several text blocks of the first message; other first messages have one block and stay unchanged. The request-level marker caches the whole request, but Anthropic reads a cached prefix only at a breakpoint an earlier request placed, so without this marker a new conversation, subagent or summary target in the same directory could not read the context another conversation wrote. The marker uses the request-level lifetime, because an earlier breakpoint must not expire before a later one.
func markSharedContext(item json.RawMessage, ttl string) (json.RawMessage, error) {
	var first struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(item, &first); err != nil {
		return nil, err
	}
	// Content may also be a plain string, which has no blocks to mark.
	var blocks []json.RawMessage
	if first.Role != "user" || json.Unmarshal(first.Content, &blocks) != nil || len(blocks) < 2 {
		return item, nil //nolint:nilerr // string content is valid and has no blocks to mark
	}
	var block map[string]any
	if err := json.Unmarshal(blocks[0], &block); err != nil {
		return nil, err
	}
	if block["type"] != "text" {
		return item, nil
	}
	block["cache_control"] = transport.CacheControl(ttl)
	marked, err := textutil.EncodeJSON(block)
	if err != nil {
		return nil, err
	}
	return textutil.EncodeJSON(map[string]any{"role": first.Role, "content": append([]json.RawMessage{marked}, blocks[1:]...)})
}

// Next sends the request and streams the answer, which the shared transport retries and accounts for.
func (provider *Provider) Next(ctx context.Context, request core.Request, delta func(string)) (core.Turn, error) {
	return provider.Run(ctx, dialect(carriesCompaction(request.Segments)), request, func() ([]byte, error) { return provider.request(request.Segments, false, request.MaxOutput) }, delta, provider.Stream)
}

// Checkpoint asks for a compaction of the segments with compaction on demand. The answer is one compaction block with a readable summary, which the turn returns as Checkpoint and Text; any other answer returns a turn without Checkpoint.
func (provider *Provider) Checkpoint(ctx context.Context, request core.Request) (core.Turn, error) {
	return provider.Run(ctx, dialect(true), request, func() ([]byte, error) { return provider.request(request.Segments, true, request.MaxOutput) }, func(string) {}, provider.Stream)
}

// carriesCompaction reports whether the first message opens with a compaction block, which only the epoch a compaction started renders. The beta header is sent only then, so every other request stays as it was.
func carriesCompaction(segments []core.Segment) bool {
	for _, segment := range segments {
		if segment.Role == core.SegmentSystem || segment.Role == core.SegmentTools {
			continue
		}
		var messages []struct {
			Content []struct{ Type string }
		}
		// Content that is a plain string, or that does not decode, has no compaction block.
		_ = json.Unmarshal(segment.JSON, &messages)
		return len(messages) > 0 && len(messages[0].Content) > 0 && messages[0].Content[0].Type == "compaction"
	}
	return false
}

// compaction returns the answer to a compaction request: exactly one finished compaction block with a summary and a signature. The block is stored as its fields arrived, because the endpoint checks the content against the signature when a later request sends it back.
func (provider *Provider) compaction(blocks map[int]*streamBlock, usage core.Usage, id string, ignoredDeltas []string) (core.Turn, error) {
	if len(blocks) != 1 || blocks[0] == nil || !blocks[0].Stopped {
		return core.Turn{}, errors.New("a compaction answer must hold exactly one finished block")
	}
	var block struct {
		Type      string
		Content   string
		Signature string
	}
	encoded, err := textutil.EncodeJSON(blocks[0].Fields)
	if err != nil {
		return core.Turn{}, err
	}
	if err = json.Unmarshal(encoded, &block); err != nil || block.Type != "compaction" || strings.TrimSpace(block.Content) == "" || block.Signature == "" {
		return core.Turn{}, errors.New("invalid compaction block")
	}
	totalInput(&usage)
	raw, err := transport.Record("stop_reason", "compaction", encoded, ignoredDeltas)
	if err != nil {
		return core.Turn{}, err
	}
	return core.Turn{Protocol: core.ProtocolAnthropic, Provider: provider.ProviderName, Model: provider.Model, Effort: provider.Effort, ResponseID: id, Text: block.Content, Replay: encoded, Checkpoint: encoded, Raw: raw, Usage: usage}, nil
}

// iterationUsage replaces the reported usage with the sum of its iterations when one of them is a compaction. A compaction answer reports zero at the top level and its real cost only as an iteration, and the documentation says to count the iterations, not the top-level fields. The cache lifetime breakdown is not reported per iteration, so it becomes unknown.
func iterationUsage(raw json.RawMessage, usage *core.Usage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var iterations []struct {
		Type       string
		Input      int64 `json:"input_tokens"`
		Output     int64 `json:"output_tokens"`
		CacheRead  int64 `json:"cache_read_input_tokens"`
		CacheWrite int64 `json:"cache_creation_input_tokens"`
	}
	if err := json.Unmarshal(raw, &iterations); err != nil {
		return errors.New("invalid Anthropic usage iterations")
	}
	compaction := false
	var input, output, read, write int64
	for _, iteration := range iterations {
		if iteration.Input < 0 || iteration.Output < 0 || iteration.CacheRead < 0 || iteration.CacheWrite < 0 {
			return errors.New("invalid Anthropic usage iterations")
		}
		compaction = compaction || iteration.Type == "compaction"
		input, output, read, write = input+iteration.Input, output+iteration.Output, read+iteration.CacheRead, write+iteration.CacheWrite
	}
	if !compaction {
		return nil
	}
	usage.Uncached, usage.Cached, usage.CacheWrite = &input, &read, &write
	usage.Output, usage.InputUnknown, usage.OutputUnknown = output, false, false
	usage.CacheWrite5m, usage.CacheWrite1h = nil, nil
	return nil
}

// totalInput sets the total input from its parts: uncached input, cache reads and cache writes, which Anthropic reports separately.
func totalInput(usage *core.Usage) {
	if usage.Uncached != nil {
		usage.Input = *usage.Uncached
	}
	if usage.Cached != nil {
		usage.Input += *usage.Cached
	}
	if usage.CacheWrite != nil {
		usage.Input += *usage.CacheWrite
	}
}

// Provider must satisfy the interfaces the agent loop calls.
var _ core.Provider = (*Provider)(nil)
var _ core.CheckpointProvider = (*Provider)(nil)
