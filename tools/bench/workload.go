package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

// validOperation reports whether the benchmark knows the operation, so a typo in the flag fails before any measurement starts.
func validOperation(operation string) bool {
	switch operation {
	case "prompt", "skill", "compact", "fork", "epoch", "tools", "tool-large", "tool-flood", "tool-repeat", "near-limit", "refusal", "retry", "cancel", "task", "fork-prompt", "setting", "summary-prompt":
		return true
	}
	return false
}

// operationArguments returns the command line of the measured invocation for an operation. Operations that need no special flags use the arguments given by the caller.
func operationArguments(operation string, arguments []string) []string {
	switch operation {
	case "skill":
		return []string{"-v", "--trust", "/skill:global-0000 hello"}
	case "fork":
		return []string{"fork"}
	case "epoch", "tools", "tool-large", "tool-flood", "tool-repeat":
		// The seed runs without tools, and a conversation keeps the settings it started with.
		return []string{"-v", "--trust", "--set=tools.enabled=true", "hello"}
	case "near-limit":
		return []string{"-v", "--set=tools.enabled=false", "hello " + strings.Repeat("x", 5000)}
	case "cancel":
		return []string{"-v", "--set=tools.enabled=false", "--timeout", "1", "hello"}
	case "task":
		return []string{"-v", "--trust", "--set=tools.enabled=true", taskPrompt}
	case "setting":
		return []string{"-v", "--set=tools.enabled=false", "--max-steps", "7", "hello"}
	}
	return arguments
}

// expectedRequests returns how many provider requests a healthy invocation sends. A sample with a different count is a failure, not a slow sample.
func expectedRequests(operation, network string) int {
	if network == "tls-failure" || network == "proxy-failure" {
		return 0
	}
	switch operation {
	case "fork", "refusal":
		return 0
	case "tools", "tool-large", "tool-flood", "retry":
		return 2
	case "tool-repeat":
		return 4
	case "task":
		return len(taskScript)
	}
	return 1
}

// toolFixture builds the scripted response that asks the model to run one benchmark Bash command. Each synthetic call has a stable ID and command so matched arms can compare complete requests.
func toolFixture(protocol, operation string, step int, lists bool) (string, error) {
	command := "printf benchmark-tool"
	switch operation {
	case "tool-large", "tool-repeat":
		command = "head -c 262144 /dev/zero | tr '\\000' x"
	case "tool-flood":
		// Just below the 16 MiB at which uio stops a command.
		command = "head -c 16700000 /dev/zero | tr '\\000' x"
	}
	return callResponse(protocol, []fixtureCall{{id: fmt.Sprintf("benchmark-call-%d", step), commands: []string{command}}}, lists)
}

// fixtureCall is one scripted Bash call. Several commands form a command list.
type fixtureCall struct {
	id       string
	commands []string
}

// arguments encodes a call in the Bash schema the measured binary declares: a command list when lists is true, otherwise the single command field of binaries built before lists.
func (call fixtureCall) arguments(lists bool) (json.RawMessage, error) {
	if lists {
		return json.Marshal(map[string]any{"commands": call.commands, "timeout_seconds": nil})
	}
	if len(call.commands) != 1 {
		return nil, fmt.Errorf("binary without command lists cannot run %d commands in one call", len(call.commands))
	}
	return json.Marshal(map[string]string{"command": call.commands[0]})
}

// callResponse streams one assistant turn that requests every call in order, in the encoding of the selected protocol.
func callResponse(protocol string, calls []fixtureCall, lists bool) (string, error) {
	var events []any
	switch protocol {
	case "openai-chat":
		var deltas []any
		for i, call := range calls {
			arguments, err := call.arguments(lists)
			if err != nil {
				return "", err
			}
			deltas = append(deltas, map[string]any{"index": i, "id": call.id, "type": "function", "function": map[string]string{"name": "bash", "arguments": string(arguments)}})
		}
		events = []any{
			map[string]any{"id": "synthetic", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "tool_calls": deltas}, "finish_reason": "tool_calls"}}, "usage": map[string]int{"prompt_tokens": 100, "completion_tokens": 2}},
		}
	case "openai-responses":
		var output []any
		for _, call := range calls {
			arguments, err := call.arguments(lists)
			if err != nil {
				return "", err
			}
			output = append(output, map[string]any{"type": "function_call", "id": call.id, "call_id": call.id, "name": "bash", "arguments": string(arguments), "status": "completed"})
		}
		events = []any{map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed", "output": output, "usage": map[string]int{"input_tokens": 100, "output_tokens": 2}}}}
	case "anthropic":
		events = []any{map[string]any{"type": "message_start", "message": map[string]any{"id": "synthetic", "usage": map[string]int{"input_tokens": 100}}}}
		for i, call := range calls {
			arguments, err := call.arguments(lists)
			if err != nil {
				return "", err
			}
			events = append(events,
				map[string]any{"type": "content_block_start", "index": i, "content_block": map[string]any{"type": "tool_use", "id": call.id, "name": "bash", "input": json.RawMessage(arguments)}},
				map[string]any{"type": "content_block_stop", "index": i},
			)
		}
		events = append(events,
			map[string]any{"type": "message_delta", "delta": map[string]string{"stop_reason": "tool_use"}, "usage": map[string]int{"output_tokens": 2}},
			map[string]string{"type": "message_stop"},
		)
	case "gemini":
		var parts []any
		for _, call := range calls {
			arguments, err := call.arguments(lists)
			if err != nil {
				return "", err
			}
			parts = append(parts, map[string]any{"functionCall": map[string]any{"id": call.id, "name": "bash", "args": json.RawMessage(arguments)}})
		}
		events = []any{map[string]any{
			"responseId":    "synthetic",
			"candidates":    []any{map[string]any{"content": map[string]any{"role": "model", "parts": parts}, "finishReason": "STOP"}},
			"usageMetadata": map[string]int{"promptTokenCount": 100, "candidatesTokenCount": 2},
		}}
	}
	return streamEvents(protocol, events)
}

// textResponse streams one assistant turn that answers with text and requests no tools.
func textResponse(protocol, text string) (string, error) {
	var events []any
	switch protocol {
	case "openai-chat":
		events = []any{map[string]any{"id": "synthetic", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": text}, "finish_reason": "stop"}}, "usage": map[string]int{"prompt_tokens": 100, "completion_tokens": 2}}}
	case "openai-responses":
		events = []any{map[string]any{"type": "response.completed", "response": map[string]any{"id": "synthetic", "status": "completed", "output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": text}}}}, "usage": map[string]int{"input_tokens": 100, "output_tokens": 2}}}}
	case "anthropic":
		events = []any{
			map[string]any{"type": "message_start", "message": map[string]any{"id": "synthetic", "usage": map[string]int{"input_tokens": 100}}},
			map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]string{"type": "text", "text": text}},
			map[string]any{"type": "content_block_stop", "index": 0},
			map[string]any{"type": "message_delta", "delta": map[string]string{"stop_reason": "end_turn"}, "usage": map[string]int{"output_tokens": 2}},
			map[string]string{"type": "message_stop"},
		}
	case "gemini":
		events = []any{map[string]any{
			"responseId":    "synthetic",
			"candidates":    []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{map[string]string{"text": text}}}, "finishReason": "STOP"}},
			"usageMetadata": map[string]int{"promptTokenCount": 100, "candidatesTokenCount": 2},
		}}
	}
	return streamEvents(protocol, events)
}

// streamEvents encodes events as a server-sent event stream. The chat protocol ends the stream with a done marker, the other protocols end with their own final event.
func streamEvents(protocol string, events []any) (string, error) {
	var result strings.Builder
	for _, event := range events {
		encoded, err := json.Marshal(event)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&result, "data: %s\n\n", encoded)
	}
	if protocol == "openai-chat" {
		result.WriteString("data: [DONE]\n\n")
	}
	return result.String(), nil
}

// replayItems returns the conversation items of a request body. Chat requests call them messages and the other protocols call them input.
func replayItems(body []byte) ([]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	items := fields["messages"]
	if len(items) == 0 {
		items = fields["input"]
	}
	if len(items) == 0 {
		items = fields["contents"]
	}
	var result []json.RawMessage
	err := json.Unmarshal(items, &result)
	return result, err
}

// verifyContinuation reports whether a follow-up request keeps the earlier request as its prefix and ends with the actual Bash result of the operation. A continuation that rewrites history or lacks the tool output would measure the wrong thing.
func verifyContinuation(previous, current []json.RawMessage, operation string) bool {
	if len(current) <= len(previous) {
		return false
	}
	for i := range previous {
		if string(current[i]) != string(previous[i]) {
			return false
		}
	}
	last := string(current[len(current)-1])
	if !strings.Contains(last, "benchmark-call-") {
		return false
	}
	if operation == "tools" {
		return strings.Contains(last, "benchmark-tool")
	}
	return strings.Contains(last, strings.Repeat("x", 1000))
}
