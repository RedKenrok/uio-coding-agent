package main

import (
	"encoding/json"
	"testing"
)

// TestContinuationRejectsChangedPrefixAndMissingResult protects the continuation check: a follow-up request is only valid when it keeps the earlier items unchanged and adds the tool result for the call that was made.
func TestContinuationRejectsChangedPrefixAndMissingResult(t *testing.T) {
	previous := []json.RawMessage{json.RawMessage(`{"role":"user","content":"hello"}`)}
	result := json.RawMessage(`{"role":"tool","tool_call_id":"benchmark-call-1","content":"benchmark-tool"}`)
	current := []json.RawMessage{previous[0], result}
	if !verifyContinuation(previous, current, "tools") {
		t.Fatal("valid continuation refused")
	}
	current[0] = json.RawMessage(`{"role":"user","content":"changed"}`)
	if verifyContinuation(previous, current, "tools") {
		t.Fatal("changed prefix accepted")
	}
	current[0], current[1] = previous[0], json.RawMessage(`{"role":"assistant","content":"benchmark-call-1"}`)
	if verifyContinuation(previous, current, "tools") {
		t.Fatal("missing output accepted")
	}
}
