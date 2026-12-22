package main

import (
	"bytes"
	"strings"
	"testing"
)

// TestPromptOrderComparesItemsAfterEverythingElse protects the prompt-order view of a request: items are compared in the order the model reads them, not in JSON field order, so a tools change is seen as a break while an appended message is not.
func TestPromptOrderComparesItemsAfterEverythingElse(t *testing.T) {
	// Chat puts tools after messages in the JSON body; prompt order must not.
	firstRequest := []byte(`{"model":"m","messages":[{"role":"user","content":"a"}],"tools":[1],"prompt_cache_key":"k1"}`)
	appended := []byte(`{"model":"m","messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"}],"tools":[1],"prompt_cache_key":"k1"}`)
	changedTools := []byte(`{"model":"m","messages":[{"role":"user","content":"a"},{"role":"assistant","content":"b"}],"tools":[2],"prompt_cache_key":"k2"}`)
	first, keyA, err := promptOrder(firstRequest)
	if err != nil {
		t.Fatal(err)
	}
	second, keyB, err := promptOrder(appended)
	if err != nil {
		t.Fatal(err)
	}
	third, keyC, err := promptOrder(changedTools)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(first, []byte("prompt_cache_key")) || keyA != `"k1"` || keyB != keyA || keyC == keyA {
		t.Fatal("the routing key is compared separately from the prompt")
	}
	if step := (prefixStep{Shared: sharedPrefix(first, second), Previous: len(first)}); !step.AppendOnly() {
		t.Fatalf("an appended message must extend the prefix: %+v", step)
	}
	if step := (prefixStep{Shared: sharedPrefix(second, third), Previous: len(second)}); step.AppendOnly() || step.Shared >= bytes.IndexByte(second, '\n') {
		t.Fatalf("changed tools must break the prefix before the first item: %+v", step)
	}
}

// TestSummarizePrefixReportsWorstBreakPerPost checks that the summary keeps the worst shared length for each request, ignores warm-up samples, and counts cache key changes separately.
func TestSummarizePrefixReportsWorstBreakPerPost(t *testing.T) {
	rows := []sample{
		{Exit: 0, Prefix: []prefixStep{{}, {Shared: 10, Previous: 10}, {Shared: 5, Previous: 20, KeyChanged: true}}},
		{Exit: 0, Prefix: []prefixStep{{}, {Shared: 11, Previous: 11}, {Shared: 4, Previous: 21}}},
		{Exit: 0, Warmup: true, Prefix: []prefixStep{{}, {Shared: 1, Previous: 9}}},
	}
	report := summarizePrefix(rows, 0)
	if report.Posts != 3 || report.Compared != 2 || report.AppendOnly != 1 || len(report.Breaks) != 1 || report.Breaks[0] != "3:4/21" || len(report.KeyChanges) != 1 || report.KeyChanges[0] != 3 {
		t.Fatalf("%+v", report)
	}
	var builder strings.Builder
	printPrefixSummary(&builder, report)
	if builder.String() != "  prefix posts=3 compared=2 append_only=1 breaks=3:4/21 cache_key_changes=3\n" {
		t.Fatalf("%q", builder.String())
	}
}
