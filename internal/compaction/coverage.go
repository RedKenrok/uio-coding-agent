package compaction

import (
	"encoding/json"
	"fmt"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/summary"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// coverage returns the semantic content of the replayed events a summary may cite, in order. The content is read from the payloads the history already holds, so building the index costs no further query; summary.MaxCoverage stops a damaged or enormous history before it fills memory.
func coverage(events []core.Event) ([]summary.Item, error) {
	var items []summary.Item
	total := 0
	for _, event := range events {
		// A summary sees the same kinds a rebuilt epoch replays.
		if !event.Kind.Known() {
			return nil, &core.UnknownEventError{Kind: event.Kind}
		}
		if !event.Kind.Replayed() {
			continue
		}
		content, err := semanticContent(event.Kind, event.Payload)
		if err != nil {
			return nil, fmt.Errorf("event %s: %w", event.Key, err)
		}
		if total += len(content); total > summary.MaxCoverage {
			return nil, fmt.Errorf("the history exceeds the %d MiB summary bound", summary.MaxCoverage>>20)
		}
		items = append(items, summary.Item{Conversation: event.Conversation, Event: event.Key, Number: event.ID, Kind: event.Kind, Content: content, Digest: summary.Hash(content)})
	}
	return items, nil
}

// semanticContent is the part of an event a summary reads: the text and calls the model exchanged, without provider replay or full command output. A tool result contributes the excerpt the model saw, or the full output when the command produced no separate excerpt. Fields keep their stored JSON, so a missing field reads as null.
func semanticContent(kind core.EventKind, payload json.RawMessage) (json.RawMessage, error) {
	type result struct {
		ExitCode    int             `json:"exit_code"`
		ModelOutput string          `json:"model_output"`
		Output      string          `json:"output"`
		Status      json.RawMessage `json:"status"`
	}
	type call struct {
		ProviderID json.RawMessage `json:"provider_id"`
		Result     result          `json:"result"`
	}
	type callContent struct {
		CallID      json.RawMessage `json:"call_id"`
		ExitCode    int             `json:"exit_code"`
		ModelOutput string          `json:"model_output"`
		Status      json.RawMessage `json:"status"`
	}
	// fields is the union of every payload shape, so one decode serves all event kinds and each kind reads only what it needs.
	var fields struct {
		Attachments json.RawMessage `json:"attachments"`
		Calls       json.RawMessage `json:"calls"`
		Text        string          `json:"text"`
		Reason      string          `json:"reason"`
		Status      string          `json:"status"`
		Document    struct {
			Objective string `json:"objective"`
		} `json:"document"`
		call
	}
	if err := json.Unmarshal(payload, &fields); err != nil {
		return nil, err
	}
	var content any
	switch kind {
	case core.EventUserMessage:
		content = struct {
			Attachments json.RawMessage `json:"attachments"`
			Text        string          `json:"text"`
		}{fields.Attachments, fields.Text}
	case core.EventAssistantTurn:
		content = struct {
			Calls json.RawMessage `json:"calls"`
			Text  string          `json:"text"`
		}{fields.Calls, fields.Text}
	case core.EventToolResult:
		output := fields.Result.ModelOutput
		if output == "" {
			output = fields.Result.Output
		}
		content = callContent{fields.ProviderID, fields.Result.ExitCode, output, fields.Result.Status}
	case core.EventNotice:
		if fields.Reason != string(core.NoticeLateResults) {
			content = struct {
				Reason string `json:"reason"`
				Text   string `json:"text"`
			}{fields.Reason, fields.Text}
			break
		}
		// Late results keep the per-call shape of a tool result, so a summary cites them the same way.
		var calls []call
		if err := json.Unmarshal(fields.Calls, &calls); err != nil {
			return nil, err
		}
		// A late result always carries the excerpt the model read, so it has no fallback.
		contents := make([]callContent, len(calls))
		for index, lateCall := range calls {
			contents[index] = callContent{lateCall.ProviderID, lateCall.Result.ExitCode, lateCall.Result.ModelOutput, lateCall.Result.Status}
		}
		content = struct {
			Calls []callContent `json:"calls"`
		}{contents}
	case core.EventContextCompacted:
		// The marker stands for the history before it, so its objective is what it adds.
		content = struct {
			Text string `json:"text"`
		}{"Summary of earlier work: " + fields.Document.Objective}
	default:
		content = struct {
			Reason string `json:"reason"`
			Status string `json:"status"`
			Text   string `json:"text"`
		}{fields.Reason, fields.Status, fields.Text}
	}
	return textutil.EncodeJSON(content)
}
