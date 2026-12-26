package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// TestExplicitUnmeteredProfileAndBudgetRefusal protects token budgets for endpoints that report no usage. A budgeted run is refused with exit code 2 before any request. An unbudgeted run works and reports no usage or cost. If the profile promises usage and the provider omits it, the run fails with exit code 1.
func TestExplicitUnmeteredProfileAndBudgetRefusal(t *testing.T) {
	fixture := setup(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(responseWriter http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		responseWriter.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(responseWriter, "data: {\"id\":\"unmetered\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	folder := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, "config.toml")
	configuration := func(include bool) {
		t.Helper()
		data := fmt.Sprintf("model='local/model'\neffort=''\n[tools]\nenabled=false\n[providers.local]\nprotocol='openai-chat'\nbase_url='%s/v1'\napi_key_env=''\n[providers.local.chat]\ninclude_usage=%t\n[models.\"local/model\"]\ncontext_window=1000000\nmax_output_tokens=4096\nefforts=[]\n", server.URL, include)
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	configuration(false)
	fixture.runReal(2, "--max-tokens", "10000", "budgeted")
	if calls.Load() != 0 {
		t.Fatal("budget refusal reached provider")
	}
	output, _ := fixture.runReal(0, "--json", "unbudgeted")
	var result struct {
		Usage map[string]any `json:"usage"`
		Cost  *float64       `json:"estimated_cost_usd"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil || result.Usage["input_tokens"] != nil || result.Usage["output_tokens"] != nil || result.Cost != nil {
		t.Fatal(err, output)
	}
	configuration(true)
	output, _ = fixture.runReal(1, "--json", "required usage")
	if err := json.Unmarshal([]byte(output), &result); err != nil || result.Usage["input_tokens"] != nil {
		t.Fatal(err, output)
	}
	fixture.runReal(0, "status", "--json")
}

// The fake provider reports scripted cache counters for "fake:cache INPUT READ" and none otherwise, so each run below lands on a known cache miss reason.
func TestCacheMissReasons(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--tools=off", "fake:cache 2000 0")
	fixture.run(0, "--tools=off", "fake:cache 2600 2000")
	fixture.run(0, "--tools=off", "fake:cache 3000 0")
	fixture.run(0, "--trust", "fake:cache 3200 0")
	fixture.run(0, "--name", "small", "--tools=off", "fake:cache 500 0")
	fixture.run(0, "--name", "small", "--tools=off", "fake:cache 900 0")
	fixture.run(0, "--name", "small", "--tools=off", "hello")
	type row struct {
		Reason *string `json:"cache_miss_reason"`
		Cause  *string `json:"rebuild_cause"`
	}
	reasons := func(reference string) string {
		t.Helper()
		output, _ := fixture.run(0, "status", "--requests", "-c", reference, "--json")
		var rows []row
		if err := member(output, "requests", &rows); err != nil {
			t.Fatal(err, output)
		}
		text := ""
		for _, entry := range rows {
			label := "hit"
			if entry.Reason != nil {
				label = *entry.Reason
			}
			if entry.Cause != nil {
				label += "/" + *entry.Cause
			}
			text += label + " "
		}
		return text
	}
	if got := reasons(fixture.status().ID); got != "first hit unexplained unexplained " {
		t.Fatal(got)
	}
	if got := reasons("small"); got != "first below_minimum unknown " {
		t.Fatal(got)
	}
	output, _ := fixture.run(0, "usage", "cache", "--json")
	var summary struct {
		Reasons []struct {
			Reason   *string         `json:"cache_miss_reason"`
			Requests int             `json:"requests"`
			Usage    usageReportJSON `json:"usage"`
		} `json:"reasons"`
		Total struct {
			Requests int `json:"requests"`
		} `json:"total"`
	}
	if err := json.Unmarshal([]byte(output), &summary); err != nil || summary.Total.Requests != 7 || len(summary.Reasons) != 5 {
		t.Fatal(err, output)
	}
	if first := summary.Reasons[1]; first.Reason == nil || *first.Reason != "first" || first.Requests != 2 || first.Usage.Uncached == nil || *first.Usage.Uncached != 2500 {
		t.Fatal(output)
	}
	text, _ := fixture.run(0, "usage", "cache")
	if !strings.Contains(text, "unexplained") || !strings.Contains(text, "none (hit)") {
		t.Fatal(text)
	}
}

// periodUsage is the JSON form of uio usage: rows of totals and, with --by, their total.
type periodUsage struct {
	Rows []struct {
		Label    string          `json:"label"`
		Start    *string         `json:"start"`
		Requests int             `json:"requests"`
		Usage    usageReportJSON `json:"usage"`
	} `json:"rows"`
	Total *struct {
		Requests int `json:"requests"`
	} `json:"total"`
}

// TestReportedCostReplacesTheEstimate protects the cost of a request served by another upstream than the list prices assume: the cost OpenRouter reports in the stream is what uio usage shows. It also checks the warning for a request above the long-context threshold, whose price the record cannot give without its factors.
func TestReportedCostReplacesTheEstimate(t *testing.T) {
	fixture := setup(t)
	server := newChatServer(t, func(int, string, string) chatReply { return chatReply{text: "done", cost: 0.0042} })
	server.configure(fixture, "[models.\"local/parent\"]\ncontext_window = 100000\nmax_output_tokens = 1000\ninput_price = 100\noutput_price = 100\nlong_context_threshold = 10\n")
	// The request has more than 10 input tokens, so the run warns about the long-context price.
	if _, stderr := fixture.runReal(0, "--trust", "--tools=off", "task"); !strings.Contains(stderr, "long-context price") {
		t.Fatal(stderr)
	}
	output, _ := fixture.run(0, "usage", "--json")
	var usage periodUsage
	if err := json.Unmarshal([]byte(output), &usage); err != nil {
		t.Fatal(err, output)
	}
	if cost := usage.Rows[0].Usage.Cost; cost == nil || *cost != 0.0042 {
		t.Fatal(output)
	}
}

// TestUsagePeriods protects the use over time: the standard periods count today's requests, --by lists them per day and model, a purged conversation leaves its requests behind with their project, and invalid options exit 2.
func TestUsagePeriods(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--name", "kept", "--tools=off", "fake:cache 2000 0")
	fixture.run(0, "--name", "kept", "--tools=off", "fake:cache 2600 2000")
	fixture.run(0, "--name", "gone", "--tools=off", "fake:cache 1000 0")
	read := func(arguments ...string) periodUsage {
		t.Helper()
		output, _ := fixture.run(0, append([]string{"usage", "--json"}, arguments...)...)
		var usage periodUsage
		if err := json.Unmarshal([]byte(output), &usage); err != nil {
			t.Fatal(err, output)
		}
		return usage
	}
	standard := read()
	if len(standard.Rows) != 4 || standard.Rows[0].Label != "Today" || standard.Rows[0].Requests != 3 || standard.Rows[3].Requests != 3 || standard.Total != nil {
		t.Fatalf("%+v", standard)
	}
	// Billed counts the input that was not read from the cache; these scripted requests report no output tokens.
	if billed := standard.Rows[0].Usage.Billed; billed == nil || *billed != 2000+600+1000 {
		t.Fatalf("billed %v", billed)
	}
	byDay := read("--by", "day", "--since", "7d")
	if len(byDay.Rows) != 1 || byDay.Rows[0].Requests != 3 || byDay.Total == nil || byDay.Total.Requests != 3 {
		t.Fatalf("%+v", byDay)
	}
	if byModel := read("--by", "model"); len(byModel.Rows) != 1 || byModel.Rows[0].Label != "fake/echo" {
		t.Fatalf("%+v", byModel)
	}

	// Purging removes the conversation but not what it used.
	fixture.run(0, "delete", "gone", "--purge")
	if after := read(); after.Rows[0].Requests != 3 || after.Rows[3].Requests != 3 {
		t.Fatalf("%+v", after)
	}
	projects := read("--by", "project")
	if len(projects.Rows) != 1 || projects.Rows[0].Requests != 3 {
		t.Fatalf("a purged conversation keeps its project: %+v", projects)
	}

	// cleanup removes the requests a purge left behind, but not the usage of conversations that are still stored. These requests are not older than a day, and a dry run counts without removing.
	removedTotals := func(arguments ...string) *int {
		t.Helper()
		output, _ := fixture.run(0, append([]string{"cleanup", "--json"}, arguments...)...)
		var result struct {
			UsageRequests *int `json:"usage_requests"`
		}
		if err := json.Unmarshal([]byte(output), &result); err != nil {
			t.Fatal(err, output)
		}
		return result.UsageRequests
	}
	if count := removedTotals("--older-than", "1d"); count == nil || *count != 0 {
		t.Fatal("recent totals removed", count)
	}
	if count := removedTotals("--dry-run"); count == nil || *count != 1 || read().Rows[0].Requests != 3 {
		t.Fatal("dry run", count)
	}
	if count := removedTotals(); count == nil || *count != 1 {
		t.Fatal("removal", count)
	}
	if after := read(); after.Rows[0].Requests != 2 || read("--by", "project").Rows[0].Requests != 2 {
		t.Fatalf("%+v", after)
	}
	text, _ := fixture.run(0, "usage")
	for _, part := range []string{"Period", "Today", "This week", "This month", "All stored", "Billed"} {
		if !strings.Contains(text, part) {
			t.Fatal(text)
		}
	}
	fixture.run(2, "usage", "--since", "yesterday")
	fixture.run(2, "usage", "cache", "--by", "day")
	fixture.run(2, "usage", "--by", "year")
}
