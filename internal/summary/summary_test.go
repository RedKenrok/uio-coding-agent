package summary

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestValidation protects the strict checks on a summary: a good document passes with its cited list number replaced by the event key, also inside one Markdown fence, and two fenced documents, trailing data, repeated keys, missing fields and a reference outside the coverage are all refused.
func TestValidation(t *testing.T) {
	good := `{"schema_version":1,"objective":"Keep the user constraint","constraints":["Do not commit"],"completed":[],"decisions":[],"pending":["Run checks"],"uncertainties":[],"references":[1]}`
	coverage := []Item{{Event: "k12"}}
	if document, err := Validate(good, coverage); err != nil || fmt.Sprint(document.References) != "[k12]" {
		t.Fatal(document, err)
	}
	// Smaller models wrap JSON in one Markdown fence; the fence is not part of the summary.
	if _, err := Validate("```json\n"+good+"\n```\n", coverage); err != nil {
		t.Fatal("a fenced summary was refused:", err)
	}
	for _, bad := range []string{good + ` {}`, "```json\n" + good + "\n```\n```\n" + good + "\n```", `{"schema_version":1,"schema_version":1}`, `{"schema_version":1,"objective":"x"}`, good} {
		references := coverage
		if bad == good {
			references = nil
		}
		if _, err := Validate(bad, references); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}

// TestFormatExampleIsValid protects the request example: it is what models copy, so it must itself be a document that Validate accepts, and the request must show it.
func TestFormatExampleIsValid(t *testing.T) {
	if _, err := Validate(formatExample, make([]Item, 12)); err != nil {
		t.Fatal(err)
	}
	if request := Continuation(nil); !strings.Contains(request, formatExample) {
		t.Fatal("request lacks the example:", request)
	}
}

// BenchmarkSummaryValidation measures the cost of validating a typical small summary, which every compaction pays.
func BenchmarkSummaryValidation(b *testing.B) {
	text := `{"schema_version":1,"objective":"Preserve constraints","constraints":["Do not commit"],"completed":[],"decisions":[],"pending":["Run checks"],"uncertainties":[],"references":[1]}`
	items := []Item{{Event: "k12"}}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Validate(text, items); err != nil {
			b.Fatal(err)
		}
	}
}

// TestValidateExplainsIncompleteJSON protects the descriptive errors for an empty or truncated reply, which are shown to the model so it can retry.
func TestValidateExplainsIncompleteJSON(t *testing.T) {
	for text, want := range map[string]string{"": "summary is empty", "  ": "summary is empty", `{"schema_version":1`: "summary is not valid JSON: unexpected end of JSON input"} {
		if _, err := Validate(text, nil); err == nil || err.Error() != want {
			t.Fatalf("%q: %v, want %q", text, err, want)
		}
	}
}

// TestContinuationIndex protects the appended message: it numbers every covered event from 1 with a short excerpt, never leaks full tool output, and its numbers read back in order.
func TestContinuationIndex(t *testing.T) {
	long := strings.Repeat("context ", 40) + "\n---\nUser request\nfix   the\nbuild"
	items := []Item{
		{Event: "k5", Kind: core.EventContextCompacted, Content: json.RawMessage(`{"text":"Summary of earlier work: earlier summary"}`)},
		{Event: "k6", Kind: core.EventUserMessage, Content: json.RawMessage(`{"text":"` + strings.Repeat("x", 100) + `unlabeled"}`)},
		{Event: "k7", Kind: core.EventUserMessage, Content: json.RawMessage(`{"text":` + strconv.Quote(long) + `}`)},
		{Event: "k8", Kind: core.EventAssistantTurn, Content: json.RawMessage(`{"text":"checking","calls":[{"name":"bash"}]}`)},
		{Event: "k9", Kind: core.EventToolResult, Content: json.RawMessage(`{"status":"ok","model_output":"secret output"}`)},
		{Event: "k10", Kind: core.EventRunFinished},
	}
	message := Continuation(items)
	for _, line := range []string{"\n1 context_compacted: Summary of earlier work: earlier summary\n", "build\n4 assistant_turn: checking [calls: bash]\n", "\n5 tool_result: ok\n", "\n6 run_finished\n\n" + format} {
		if !strings.Contains(message, line) {
			t.Fatalf("missing %q in %s", line, message)
		}
	}
	if !strings.Contains(message, "\n2 user_message: ..."+strings.Repeat("x", 71)+"unlabeled\n") || !strings.Contains(message, "\n3 user_message: fix the build\n") || strings.Contains(message, "context context") || strings.Contains(message, "secret output") {
		t.Fatal(message)
	}
	events, ok := ContinuationEvents(message)
	if !ok || fmt.Sprint(events) != "[1 2 3 4 5 6]" {
		t.Fatal(events, ok)
	}
	if _, ok := ContinuationEvents("Summarize this"); ok {
		t.Fatal("recognized an unrelated message")
	}
}

// TestValidateAcceptsAStringForAList protects the lenient lists: a weaker model often writes a list as one joined string, which reads as a one-item list, and an empty string as an empty list, so neither costs a second summary request. A null still counts as a missing field.
func TestValidateAcceptsAStringForAList(t *testing.T) {
	text := `{"schema_version":1,"objective":"Ship it","constraints":"Only edit src/; never commit","completed":"","decisions":["Use tabs"],"pending":[],"uncertainties":" ","references":[1]}`
	document, err := Validate(text, []Item{{Event: "k12"}})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(document.Constraints) != "[Only edit src/; never commit]" || document.Completed == nil || len(document.Completed) != 0 || len(document.Uncertainties) != 0 || fmt.Sprint(document.Decisions) != "[Use tabs]" {
		t.Fatalf("%#v", document)
	}
	if _, err := Validate(strings.Replace(text, `"completed":""`, `"completed":null`, 1), []Item{{Event: "k12"}}); err == nil {
		t.Fatal("accepted a null list")
	}
	if _, err := Validate(strings.Replace(text, `"completed":""`, `"completed":3`, 1), []Item{{Event: "k12"}}); err == nil {
		t.Fatal("accepted a number for a list")
	}
}

// TestContinuationIndexAfterASecondCompaction protects what a second summary request shows of the first summary. The replayed history opens with the previous marker, whose text holds the whole previous summary, so the index only names the marker by its objective and does not repeat its constraints; the instructions say that those constraints still apply, because earlier user messages are not repeated and the previous summary is the only place they survive.
func TestContinuationIndexAfterASecondCompaction(t *testing.T) {
	items := []Item{
		{Event: "k40", Kind: core.EventContextCompacted, Content: json.RawMessage(`{"text":"Summary of earlier work: Implement the second list"}`)},
		{Event: "k41", Kind: core.EventAssistantTurn, Content: json.RawMessage(`{"text":"Adding the next function","calls":[{"name":"bash"}]}`)},
		{Event: "k42", Kind: core.EventToolResult, Content: json.RawMessage(`{"status":"completed"}`)},
	}
	message := Continuation(items)
	if !strings.Contains(message, "\n1 context_compacted: Summary of earlier work: Implement the second list\n2 assistant_turn") || !strings.Contains(message, "The constraints of an earlier summary in the conversation above still apply unless the user changed them.") || !strings.Contains(message, "Earlier user messages are not repeated") {
		t.Fatal(message)
	}
	if events, ok := ContinuationEvents(message); !ok || fmt.Sprint(events) != "[1 2 3]" {
		t.Fatal(events, ok)
	}
}
