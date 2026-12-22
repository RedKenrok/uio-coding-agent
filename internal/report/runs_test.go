package report

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
)

// TestCollectRunsFoldsEventsPerRun protects how events become one row per run: steps, tool calls and failures are counted, subagent runs are left out and a run inherited through a fork is marked. Usage and cost come from the request journal, which the store tests cover.
func TestCollectRunsFoldsEventsPerRun(t *testing.T) {
	payload := func(value any) json.RawMessage {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	call := core.Turn{Calls: []core.Call{{ID: "c1"}, {ID: "c2"}}}
	answer := core.Turn{Text: strings.Repeat("long answer ", 10)}
	events := []core.Event{
		{ID: 1, Conversation: "parent", Run: "r1", Kind: core.EventRunStarted, Payload: payload(map[string]string{"provider": "openai", "model": "gpt", "effort": "low"})},
		{ID: 2, Conversation: "parent", Run: "r1", Kind: core.EventUserMessage, Payload: payload(map[string]string{})},
		{ID: 3, Conversation: "parent", Run: "r1", Kind: core.EventAssistantTurn, Payload: payload(call)},
		{ID: 4, Conversation: "parent", Run: "r1", Kind: core.EventToolResult, Payload: payload(core.ToolResultEvent{Result: core.Result{Status: core.ToolCompleted, ExitCode: 1}})},
		{ID: 5, Conversation: "parent", Run: "r1", Kind: core.EventToolResult, Payload: payload(core.ToolResultEvent{Result: core.Result{Status: core.ToolCompleted}})},
		{ID: 6, Conversation: "parent", Run: "r1", Kind: core.EventAssistantTurn, Payload: payload(answer)},
		{ID: 7, Conversation: "parent", Run: "r1", Kind: core.EventRunFinished, Payload: payload(map[string]any{"status": "completed"})},
		{ID: 8, Conversation: "child", Run: "sub", Kind: core.EventUserMessage, Payload: payload(map[string]string{})},
		{ID: 9, Conversation: "fork", Run: "r2", Kind: core.EventRunStarted, Payload: payload(map[string]string{"provider": "anthropic", "model": "claude", "effort": ""})},
		{ID: 10, Conversation: "fork", Run: "r2", Kind: core.EventUserMessage, Payload: payload(map[string]string{})},
	}
	rows := collectRuns(events, map[string]bool{"child": true}, "fork")
	if len(rows) != 2 {
		t.Fatalf("subagent runs belong to their own conversation: %+v", rows)
	}
	first, second := rows[0], rows[1]
	if !first.Inherited || first.Turn != 1 || first.Model != "openai/gpt" || *first.Effort != "low" || first.Steps != 2 || first.ToolCalls != 2 || first.FailedToolCalls != 1 {
		t.Fatalf("%+v", first)
	}
	if first.Answer != answer.Text {
		t.Fatalf("%+v", first)
	}
	if second.Inherited || second.Turn != 2 || second.Effort != nil || second.Status != nil || second.Steps != 0 {
		t.Fatalf("%+v", second)
	}
}

// TestReasoningLine protects the wording of the reasoning line: the stored text, a token count when the text is missing, singular and plural, and the difference between no reasoning and unknown reasoning.
func TestReasoningLine(t *testing.T) {
	many := int64(1234)
	one := int64(1)
	for want, reasoning := range map[string]projection.Reasoning{
		"reasoning: weighed it":                   {Text: "weighed it", Tokens: &many},
		"(reasoning not available, 1,234 tokens)": {Tokens: &many},
		"(reasoning not available, 1 token)":      {Tokens: &one},
		"(reasoning not available)":               {},
		"(no reasoning)":                          {Tokens: new(int64)},
	} {
		if got := reasoningLine(reasoning); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
