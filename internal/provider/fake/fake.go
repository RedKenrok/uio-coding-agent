// Package fake provides deterministic, network-free turns for durability acceptance tests, release smoke tests and benchmarks.
//
// The fake speaks openai-chat. It renders the request body with the chat adapter and parses a scripted event stream with the chat adapter's parser, so its turns, replay bytes and projection segments have exactly the shape a real chat endpoint produces. Storage and the agent loop therefore cannot tell it apart from a real provider.
package fake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/measure"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/openaichat"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/summary"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// Provider is the scripted provider. The instruction of the run selects what it answers, so tests can drive tool calls, summaries, failures and cache counters without a network.
type Provider struct {
	transport.Options
	// Instruction is the user's prompt for this run; it selects the scripted behavior.
	Instruction string
	// RequestPath, when set, receives each request's projection segments so tests can inspect exactly what a provider would have been sent.
	RequestPath string
	// steps counts the requests that continue the run and summaries the summary requests, so a compaction in the middle of a scripted task does not advance it.
	steps, summaries int
}

// Next answers one request with a scripted turn. It renders the request exactly as the chat adapter would, so rendering costs and size checks are real, and then parses a scripted event stream with the chat adapter's parser.
func (provider *Provider) Next(ctx context.Context, request core.Request, delta func(string)) (core.Turn, error) {
	segments := request.Segments
	chat := &openaichat.Provider{Options: provider.Options}
	rendered := measure.Begin(ctx, "request_rendering")
	body, err := chat.Request(request)
	rendered()
	if err != nil {
		return core.Turn{}, err
	}
	if provider.RequestPath != "" {
		encoded, err := textutil.EncodeJSON(segments)
		if err != nil {
			return core.Turn{}, err
		}
		if err = os.WriteFile(provider.RequestPath, encoded, 0600); err != nil {
			return core.Turn{}, err
		}
	}
	measure.Mark(ctx, "request_rendered")
	// The window check is the transport's, so a configured small context_window refuses a request the way a real endpoint's would before anything is sent.
	if err := provider.CheckContext(request.Estimate, len(body)); err != nil {
		return core.Turn{}, err
	}
	if provider.Ready != nil {
		provider.Ready()
	}
	// Attempts are recorded as for an HTTP request, so request accounting follows the same path for every provider.
	attempt, err := request.Attempts.Started(ctx, 1)
	if err != nil {
		return core.Turn{}, err
	}
	if provider.Instruction == "fake:fail" {
		if err := request.Attempts.Ended(ctx, attempt, core.AttemptResult{Status: "failed"}); err != nil {
			return core.Turn{}, err
		}
		return core.Turn{}, errors.New("fake provider failure")
	}
	if err := request.Attempts.Ended(ctx, attempt, core.AttemptResult{Status: "awaiting_usage", HTTPStatus: 200, Usage: core.ReportedUsage(nil, nil)}); err != nil {
		return core.Turn{}, err
	}
	usage := provider.usage()
	text, calls, isSummary, err := provider.script(segments)
	if err != nil {
		return core.Turn{}, err
	}
	if isSummary {
		usage = summaryUsage(segments)
		if err := core.PauseOr(provider.Pause)(ctx, "mid_compaction"); err != nil {
			return core.Turn{}, err
		}
	}
	head, tail, err := events(text, calls, usage)
	if err != nil {
		return core.Turn{}, err
	}
	turn, err := chat.Stream(&stream{ctx: ctx, pause: core.PauseOr(provider.Pause), head: head, tail: tail}, delta)
	if ctx.Err() != nil {
		return core.Turn{}, ctx.Err()
	}
	return turn, err
}

// summaryUsage reports a summary request as read from the prompt cache up to the summary instructions, as a provider with a warm cache would: the history repeats the previous request byte for byte, and only the appended instructions are new. Tokens are three tenths of the bytes, the o200k density uio itself uses.
func summaryUsage(segments []core.Segment) map[string]any {
	var total, prefix int64
	for index, segment := range segments {
		total += int64(len(segment.JSON))
		if index < len(segments)-1 {
			prefix += int64(len(segment.JSON))
		}
	}
	return map[string]any{"prompt_tokens": core.O200kTokens.Tokens(total), "completion_tokens": 200, "prompt_tokens_details": map[string]int64{"cached_tokens": core.O200kTokens.Tokens(prefix)}}
}

// script chooses the reply text and tool calls for the instruction. isSummary reports a summary request of a compaction, which the instructions appended as the last message identify.
func (provider *Provider) script(segments []core.Segment) (text string, calls []core.Call, isSummary bool, err error) {
	if references, texts, ok, err := continuationRequest(segments); ok || err != nil {
		if err != nil {
			return "", nil, true, err
		}
		provider.summaries++
		// Options after the instruction make the summary call a tool or fail validation, so tests can check that a compaction refuses or retries such a summary.
		switch {
		case strings.Contains(provider.Instruction, "summary-tools"):
			return "", []core.Call{{ProviderID: "wire-summary", Name: "bash", Arguments: json.RawMessage(`{"commands":["pwd"],"timeout_seconds":null}`)}}, true, nil
		case strings.Contains(provider.Instruction, "bad-summary-once") && provider.summaries == 1, strings.Contains(provider.Instruction, "bad-summary") && !strings.Contains(provider.Instruction, "bad-summary-once"):
			return `{"schema_version":1,"objective":"","decisions":"one joined string"}`, nil, true, nil
		}
		text, calls, err := draft(references, texts)
		return text, calls, true, err
	}
	provider.steps++
	if steps, size, ok := longTask(provider.Instruction); ok {
		if provider.steps > steps {
			return fmt.Sprintf("Long task finished after %d steps.", steps), nil, false, nil
		}
		call := core.Call{ProviderID: fmt.Sprintf("wire-long-%d", provider.steps), Name: "bash", Arguments: json.RawMessage(`{"commands":["pwd"],"timeout_seconds":null}`)}
		return fmt.Sprintf("Step %d of %d. %s", provider.steps, steps, strings.Repeat("filler ", size/7)), []core.Call{call}, false, nil
	}
	text, calls, err = provider.reply(segments)
	return text, calls, false, err
}

// longTask reads "fake:long N [BYTES]": N tool-calling steps whose replies carry about BYTES of filler each, 4000 by default, so a small context window fills within a run.
func longTask(instruction string) (steps, size int, ok bool) {
	fields := strings.Fields(instruction)
	if len(fields) < 2 || fields[0] != "fake:long" {
		return 0, 0, false
	}
	steps, err := strconv.Atoi(fields[1])
	if err != nil || steps < 0 {
		return 0, 0, false
	}
	size = 4000
	if len(fields) > 2 {
		if requested, err := strconv.Atoi(fields[2]); err == nil && requested >= 0 {
			size = requested
		}
	}
	return steps, size, true
}

// reply answers the instructions that make no summary and no long task.
func (provider *Provider) reply(segments []core.Segment) (string, []core.Call, error) {
	if text, calls, ok := provider.structured(); ok {
		return text, calls, nil
	}
	switch {
	case provider.Instruction == "what did I say?":
		history, err := requests(segments, provider.Instruction)
		return "You said: " + strings.Join(history, "; "), nil, err
	case strings.HasPrefix(provider.Instruction, "fake:tools") && provider.steps == 1:
		var calls []core.Call
		for _, id := range []string{"wire-1", "wire-2"} {
			calls = append(calls, core.Call{ProviderID: id, Name: "bash", Arguments: json.RawMessage(`{"commands":["pwd"],"timeout_seconds":null}`)})
		}
		return "Checking with the fake tool.", calls, nil
	case strings.HasPrefix(provider.Instruction, "fake:tools"):
		return "Fake tools finished.", nil, nil
	case provider.Instruction == "fake:escapes":
		return "\x1b]0;untrusted title\aHello\x1b[31m world\x1b[0m\r!", nil, nil
	}
	return provider.Instruction, nil, nil
}

// structured answers the scripts that exercise --schema. The JSON after the script word is the answer that matches; "fake:json-invalid-once JSON" first answers with prose, "fake:json-invalid" never answers with JSON, and "fake:tools-json JSON" runs a command before it answers.
func (provider *Provider) structured() (string, []core.Call, bool) {
	script, value, _ := strings.Cut(provider.Instruction, " ")
	switch script {
	case "fake:json-invalid":
		return "The answer is yes.", nil, true
	case "fake:json-invalid-once":
		if provider.steps == 1 {
			return "Here is the answer: yes.", nil, true
		}
		return value, nil, true
	case "fake:tools-json":
		if provider.steps == 1 {
			return "Checking first.", []core.Call{{ProviderID: "wire-json", Name: "bash", Arguments: json.RawMessage(`{"commands":["pwd"],"timeout_seconds":null}`)}}, true
		}
		return value, nil, true
	}
	return "", nil, false
}

// continuationRequest recognizes compaction that continues the source history by the instructions appended as its last message. It returns the event IDs that message lists and the user messages of the replayed history before it.
func continuationRequest(segments []core.Segment) ([]int64, []string, bool, error) {
	if len(segments) == 0 || segments[len(segments)-1].Role != core.SegmentUser {
		return nil, nil, false, nil
	}
	var messages []struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(segments[len(segments)-1].JSON, &messages); err != nil || len(messages) != 1 {
		return nil, nil, false, nil //nolint:nilerr // any other message shape is simply not a continuation request
	}
	events, ok := summary.ContinuationEvents(messages[0].Content)
	if !ok {
		return nil, nil, false, nil
	}
	texts, err := userTexts(segments[:len(segments)-1], "")
	return events, texts, true, err
}

// rulePrefix marks a request as a rule the scripted summary records as a constraint, so tests can follow one rule through several compactions.
const rulePrefix = "rule: "

// draft writes a valid version 1 summary that cites every covered event, so compaction can be exercised end to end without a model. The latest user request becomes the objective. Like a model following the instructions, it keeps the rules: a request starting with rulePrefix becomes a constraint, and the constraints of an earlier summary that the replayed history repeats are carried over, because a compacted start does not repeat earlier requests.
func draft(references []int64, texts []string) (string, []core.Call, error) {
	reply := summary.Reply{
		Document:   summary.Document{Schema: 1, Objective: "Continue the summarized conversation.", Constraints: []string{}, Completed: []string{}, Decisions: []string{}, Pending: []string{}, Uncertainties: []string{"Scripted fake summary; nothing was verified."}},
		References: []int64{},
	}
	document := &reply.Document
	seen := map[int64]bool{}
	for _, event := range references {
		if !seen[event] {
			seen[event] = true
			reply.References = append(reply.References, event)
		}
	}
	asked := make([]string, len(texts))
	for index, text := range texts {
		document.Constraints = append(document.Constraints, carriedConstraints(text)...)
		asked[index] = request(text)
		if rule, ok := strings.CutPrefix(strings.TrimSpace(asked[index]), rulePrefix); ok {
			document.Constraints = append(document.Constraints, rule)
		}
	}
	for _, text := range asked {
		// A summary stays short, as a model's would, even when a request is long.
		if runes := []rune(strings.TrimSpace(text)); len(runes) > 200 {
			text = string(runes[:200]) + "..."
		}
		if text = strings.TrimSpace(text); text != "" {
			document.Objective = text
			document.Completed = append(document.Completed, "Reported answer to: "+text)
		}
	}
	encoded, err := textutil.EncodeJSON(reply)
	return string(encoded), nil, err
}

// carriedConstraints reads the constraints of a summary rendered into a compacted start, the bullet lines under its Constraints heading as summary.Document.Render writes them.
func carriedConstraints(text string) []string {
	_, section, found := strings.Cut(text, "\n\nConstraints\n")
	if !found {
		return nil
	}
	var constraints []string
	for line := range strings.Lines(section) {
		constraint, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), "- ")
		if !ok {
			break
		}
		constraints = append(constraints, constraint)
	}
	return constraints
}

// userTexts lists the text of the user messages in the projection, leaving out those whose request is current.
func userTexts(segments []core.Segment, current string) ([]string, error) {
	var history []string
	for _, segment := range segments {
		if segment.Role != core.SegmentUser {
			continue
		}
		var contents []struct {
			Content string `json:"content"`
		}
		if err := json.Unmarshal(segment.JSON, &contents); err != nil {
			return nil, err
		}
		for _, content := range contents {
			if request(content.Content) != current {
				history = append(history, content.Content)
			}
		}
	}
	return history, nil
}

// requests lists earlier user requests in the projection, leaving out the current one. A user message carries the discovered context and notices before its request label; a summary bootstrap has no label, so its whole text counts as the request.
func requests(segments []core.Segment, current string) ([]string, error) {
	texts, err := userTexts(segments, current)
	for index, text := range texts {
		texts[index] = request(text)
	}
	return texts, err
}

// request strips the discovered context and notices that precede the request label.
func request(text string) string {
	for _, label := range []string{"User request\n", "Agent request\n"} {
		if strings.HasPrefix(text, label) {
			return strings.TrimPrefix(text, label)
		}
		if position := strings.Index(text, "\n"+label); position >= 0 {
			return text[position+1+len(label):]
		}
	}
	return text
}

// events encodes the reply as a chat completion stream. The first event carries the first half of the text, so a test pausing at mid_stream observes a partial answer.
func events(text string, calls []core.Call, usage map[string]any) (head, tail []byte, err error) {
	half := len(text) / 2
	for half > 0 && !utf8.RuneStart(text[half]) {
		half--
	}
	delta := func(fields map[string]any, finish any) map[string]any {
		return map[string]any{"choices": []any{map[string]any{"index": 0, "delta": fields, "finish_reason": finish}}}
	}
	finish := "stop"
	var toolCalls []any
	for index, call := range calls {
		toolCalls = append(toolCalls, map[string]any{"index": index, "id": call.ProviderID, "type": "function", "function": map[string]string{"name": call.Name, "arguments": string(call.Arguments)}})
		finish = "tool_calls"
	}
	rest := []any{delta(map[string]any{"content": text[half:]}, nil)}
	if len(toolCalls) > 0 {
		rest = append(rest, delta(map[string]any{"tool_calls": toolCalls}, nil))
	}
	rest = append(rest, delta(map[string]any{}, finish), map[string]any{"choices": []any{}, "usage": usage})
	head, err = frame(delta(map[string]any{"role": "assistant", "content": text[:half]}, nil))
	if err != nil {
		return nil, nil, err
	}
	var buffer bytes.Buffer
	for _, event := range rest {
		framed, err := frame(event)
		if err != nil {
			return nil, nil, err
		}
		buffer.Write(framed)
	}
	buffer.WriteString("data: [DONE]\n\n")
	return head, buffer.Bytes(), nil
}

// frame wraps one event in the server-sent event framing of a chat completion stream.
func frame(event any) ([]byte, error) {
	encoded, err := textutil.EncodeJSON(event)
	if err != nil {
		return nil, err
	}
	return append(append([]byte("data: "), encoded...), "\n\n"...), nil
}

// stream serves the head event, then waits at the mid_stream boundary before serving the rest. The SSE scanner dispatches every complete event in its buffer before it reads again, so the head's text has been delivered by the time the pause begins.
type stream struct {
	ctx        context.Context
	pause      core.PauseFunc
	head, tail []byte
	paused     bool
}

// Read serves the head, pauses once, then serves the tail.
func (source *stream) Read(buffer []byte) (int, error) {
	if len(source.head) > 0 {
		copied := copy(buffer, source.head)
		source.head = source.head[copied:]
		return copied, nil
	}
	if !source.paused {
		source.paused = true
		if err := source.pause(source.ctx, "mid_stream"); err != nil {
			return 0, err
		}
	}
	if len(source.tail) == 0 {
		return 0, io.EOF
	}
	copied := copy(buffer, source.tail)
	source.tail = source.tail[copied:]
	return copied, nil
}

// Provider must satisfy the interface the agent loop calls.
var _ core.Provider = (*Provider)(nil)

// usage reports what the request cost. The fake spends nothing, and reporting zero keeps usage known so tools may run. It reports no cache counters, like an endpoint without prompt caching, unless the instruction is "fake:cache INPUT READ", which reports INPUT prompt tokens of which READ came from the cache, so tests can script cache behavior.
func (provider *Provider) usage() map[string]any {
	usage := map[string]any{"prompt_tokens": 0, "completion_tokens": 0}
	var input, read int64
	if matched, err := fmt.Sscanf(provider.Instruction, "fake:cache %d %d", &input, &read); err == nil && matched == 2 {
		usage["prompt_tokens"] = input
		usage["prompt_tokens_details"] = map[string]int64{"cached_tokens": read}
	}
	return usage
}
