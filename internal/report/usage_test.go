package report

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// turnEvent builds an assistant turn event. Its usage, cost and cache miss are in the request journal, which ledgerRequest builds.
func turnEvent(t *testing.T, id int64, conversation string) core.Event {
	t.Helper()
	payload, err := json.Marshal(core.Turn{})
	if err != nil {
		t.Fatal(err)
	}
	return core.Event{ID: id, Conversation: conversation, Run: "run", Kind: core.EventAssistantTurn, Payload: payload}
}

// ledgerRequest builds the journal row of request id with the given status, usage JSON, cost and times.
func ledgerRequest(t *testing.T, id int64, status, usage string, cost *float64, started, firstOutput, finished int64) store.LedgerRequest {
	t.Helper()
	request := store.LedgerRequest{ID: id, Run: "run", Status: status, Intent: core.IntentTurn, Cost: cost, StartedMS: started, FinishedMS: finished}
	if err := json.Unmarshal([]byte(usage), &request.Usage); err != nil {
		t.Fatal(err)
	}
	if firstOutput != 0 {
		request.FirstOutputMS = &firstOutput
	}
	return request
}

// TestRequestUsageReportsCacheShareAndKeepsUnknowns protects the per-request usage rows: turn and step numbering, subagent requests left out, a failed request in the order it was sent, the cache read share, timings, and unreported counters that stay unknown instead of becoming zero. It also protects the text table built from the rows.
func TestRequestUsageReportsCacheShareAndKeepsUnknowns(t *testing.T) {
	cost := 0.5
	events := []core.Event{
		{ID: 1, Conversation: "parent", Kind: core.EventUserMessage},
		turnEvent(t, 2, "parent"),
		turnEvent(t, 3, "parent"),
		{ID: 4, Conversation: "child", Kind: core.EventUserMessage},
		turnEvent(t, 5, "child"),
		{ID: 6, Conversation: "parent", Kind: core.EventUserMessage},
		turnEvent(t, 7, "parent"),
	}
	// The second request ends the moment its output starts, which leaves no time to divide by. A failed request was sent between the second and the third.
	timings := store.Timings{Requests: map[int64]store.LedgerRequest{
		2: ledgerRequest(t, 1, "completed", `{"input_tokens":1000,"output_tokens":5,"cache_read_tokens":0,"cache_write_tokens":900}`, &cost, 1000, 1200, 2200),
		3: ledgerRequest(t, 2, "completed", `{"input_tokens":1200,"output_tokens":5,"cache_read_tokens":900,"cache_write_tokens":300}`, &cost, 3000, 3500, 3500),
		5: ledgerRequest(t, 3, "completed", `{"input_tokens":50,"output_tokens":5,"cache_read_tokens":0,"cache_write_tokens":0}`, &cost, 3600, 0, 3700),
		7: ledgerRequest(t, 5, "completed", `{"input_tokens":2000,"output_tokens":5}`, nil, 5000, 0, 6000),
	}, Unsettled: map[string][]store.LedgerRequest{
		"run": {ledgerRequest(t, 4, "failed", `{"input_tokens":10,"output_tokens":0,"cache_read_tokens":0,"cache_write_tokens":0}`, &cost, 4000, 0, 4500)},
	}}
	first, last := timings.Requests[2], timings.Requests[7]
	first.CacheMiss, last.CacheMiss = core.MissFirst, core.MissUnknown
	timings.Requests[2], timings.Requests[7] = first, last
	rows := requestUsage(events, map[string]bool{"child": true}, timings, nil)
	if len(rows) != 4 || *rows[0].DurationMS != 1200 || *rows[0].FirstOutputMS != 200 || *rows[0].TokensPerSecond != 5 || rows[1].TokensPerSecond != nil || *rows[3].DurationMS != 1000 || rows[3].FirstOutputMS != nil {
		t.Fatalf("%+v", rows)
	}
	if rows[2].Status != "failed" || rows[2].EventID != nil || rows[2].Turn != 2 || rows[2].Step != 0 || *rows[2].input != 10 {
		t.Fatalf("a failed request follows the requests sent before it: %+v", rows[2])
	}
	rows = append(rows[:2], rows[3])
	if rows[0].Turn != 1 || rows[1].Step != 2 || rows[2].Turn != 2 || rows[2].Step != 1 {
		t.Fatalf("%+v", rows)
	}
	if rows[0].ReadShare == nil || *rows[0].ReadShare != 0 || rows[1].ReadShare == nil || *rows[1].ReadShare != 0.75 {
		t.Fatalf("%+v", rows)
	}
	if rows[2].cacheRead != nil || rows[2].ReadShare != nil {
		t.Fatal("an unreported cache read must stay unknown, not zero")
	}

	path := filepath.Join(t.TempDir(), "out")
	outputFile, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = printUsage(output.NewPresentation("plain", outputFile, outputFile, false), rows); err != nil {
		t.Fatal(err)
	}
	if err = outputFile.Close(); err != nil {
		t.Fatal(err)
	}
	printed, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(printed)), "\n")
	want := []string{
		"Turn   Step  Input  Cache read         Cache write          Read share  Output  Reasoning  Time   tok/s    Cost                      Miss reason",
		"1      1     1,000  0                  900                  0.0%        5       unknown    1.2 s  5.0      $0.500000                 first",
		"1      2     1,200  900                300                  75.0%       5       unknown    0.5 s  unknown  $0.500000",
		"2      1     2,000  unknown            unknown              unknown     5       unknown    1.0 s  unknown  unknown                   unknown",
		"Total        4,200  900 (+ 1 unknown)  1,200 (+ 1 unknown)  unknown     15      unknown    2.7 s           $1.000000 (+ 1 unpriced)",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%q", lines)
	}
}

// TestSummarizeUsageGroupsByMissReason protects the "uio usage" summary: requests are grouped by miss reason and rebuild cause in a fixed order, and a request without counters or cost leaves the sums of the others, with a count of the requests it is missing from.
func TestSummarizeUsageGroupsByMissReason(t *testing.T) {
	usage := func(input, read int64) core.Usage {
		reported := core.ReportedUsage(&input, new(int64))
		reported.Cached = &read
		return reported
	}
	cost := func(value float64) *float64 { return &value }
	requests := []store.LedgerRequest{
		{Usage: usage(1000, 0), Cost: cost(0.25), CacheMiss: core.MissFirst},
		{Usage: usage(1500, 1000), Cost: cost(0.5)},
		{Usage: usage(1800, 0), Cost: cost(1), CacheMiss: core.MissRebuilt, RebuildCause: core.RebuildModel},
		{Usage: usage(2000, 0), Cost: cost(1), CacheMiss: core.MissExpired},
		{Usage: usage(2100, 2000), Cost: cost(0.5)},
		{Usage: core.ReportedUsage(nil, nil), CacheMiss: core.MissUnknown},
	}
	summary := summarizeUsage(requests, nil)
	var labels []string
	for _, group := range summary.Reasons {
		labels = append(labels, missLabel(group.MissReason, group.RebuildCause))
	}
	if strings.Join(labels, "|") != "|first|rebuilt (model)|expired|unknown" {
		t.Fatal(labels)
	}
	hits := summary.Reasons[0]
	if hits.Requests != 2 || hits.Usage.Usage.Input != 3600 || *hits.Usage.Usage.Cached != 3000 || *hits.notRead.value() != 600 || *hits.Usage.Cost != 1 {
		t.Fatalf("%+v", hits)
	}
	total := summary.Total.Usage
	if summary.Total.Requests != 6 || total.Usage.InputUnknown || total.Usage.Input != 8400 || *total.Cost != 3.25 || total.Unpriced(false) != 1 || total.Missing["input_tokens"] != 1 {
		t.Fatalf("a request without counters or cost must leave the known sums and be counted: %+v", total)
	}
	if text := partial(dollars(total.Cost), total.Unpriced(false), true, "unpriced"); text != "$3.250000 (+ 1 unpriced)" {
		t.Fatal(text)
	}
	encoded, err := json.Marshal(summary.Reasons[2])
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"cache_miss_reason":"rebuilt","rebuild_cause":"model","requests":1,"usage":{"input_tokens":1800,"output_tokens":0,"cache_read_tokens":0,"cache_write_tokens":null,"cache_write_5m_tokens":null,"cache_write_1h_tokens":null,"uncached_input_tokens":null,"reasoning_tokens":null,"billed_tokens":1800,"estimated_cost_usd":1,"api_equivalent_cost_usd":0,"unreported_requests":{"cache_write_1h_tokens":1,"cache_write_5m_tokens":1,"cache_write_tokens":1,"reasoning_tokens":1,"uncached_input_tokens":1}}}`; string(encoded) != want {
		t.Fatal(string(encoded))
	}
}
