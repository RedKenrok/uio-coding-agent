package main

import (
	"encoding/json"
	"fmt"

	transfer "github.com/RedKenrok/uio-coding-agent/internal/summary"
)

// compactFixture builds the scripted summary response for a compaction request. It tests the durable compaction path without claiming model quality or real token counts. A summary request continues the replayed history, and its last message lists the covered event IDs, all of which the fixture cites, so the reference to the latest user message that validation requires is always among them.
func compactFixture(messages []json.RawMessage) (string, error) {
	if len(messages) < 2 {
		return "", fmt.Errorf("summary fixture requires system and semantic input")
	}
	var user struct{ Content string }
	if err := json.Unmarshal(messages[len(messages)-1], &user); err != nil {
		return "", err
	}
	events, ok := transfer.ContinuationEvents(user.Content)
	if !ok {
		return "", fmt.Errorf("wrong summary instructions")
	}
	if len(events) == 0 {
		return "", fmt.Errorf("empty summary coverage")
	}
	document := transfer.Reply{Document: transfer.Document{Schema: 1, Objective: "Continue the synthetic task", Constraints: []string{"No real providers or credentials"}, Completed: []string{"Synthetic prior turns were recorded"}, Decisions: []string{}, Pending: []string{"Continue the fixture"}, Uncertainties: []string{"No inference quality was measured"}}, References: events}
	text, err := json.Marshal(document)
	if err != nil {
		return "", err
	}
	chunk, err := json.Marshal(map[string]any{"id": "summary-fixture", "choices": []any{map[string]any{"index": 0, "delta": map[string]string{"content": string(text)}, "finish_reason": "stop"}}, "usage": map[string]int{"prompt_tokens": 100, "completion_tokens": 2}})
	if err != nil {
		return "", err
	}
	return "data: " + string(chunk) + "\n\ndata: [DONE]\n\n", nil
}

// seedSummary compacts the seeded conversation and sends its first turn after the compaction. The measured prompt is then the second turn on the compacted history, the first one that can reuse a prompt cache written after compaction.
func seedSummary(run func(arguments ...string) ([]byte, error)) error {
	if _, err := run("compact", "--json"); err != nil {
		return err
	}
	_, err := run("--set=tools.enabled=false", "hello")
	return err
}
