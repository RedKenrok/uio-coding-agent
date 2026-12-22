package store

import (
	"context"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestLedgerKeepsTotalsThroughPurge protects the request journal as the one record of usage: a run's totals count completed, failed and interrupted requests alike, the usage entries add up to the same totals, and a purge keeps every entry with its provider, model and project while it removes the links to the purged rows.
func TestLedgerKeepsTotalsThroughPurge(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	counter := func(value int64) *int64 { return &value }
	price := func(value float64) *float64 { return &value }

	// A completed request whose first attempt failed after billing 7 input tokens.
	request, attempt, err := store.BeginRequestAttempt(ctx, run, 1)
	if err != nil {
		t.Fatal(err)
	}
	run.RequestID = request
	if err = store.EndAttempt(ctx, run, attempt, core.AttemptResult{Status: "failed", Usage: core.ReportedUsage(counter(7), counter(0)), CostUSD: price(0.000001)}); err != nil {
		t.Fatal(err)
	}
	if _, err = store.BeginAttempt(ctx, run, 2); err != nil {
		t.Fatal(err)
	}
	completed := turn()
	completed.Usage = core.ReportedUsage(counter(100), counter(10))
	completed.Usage.Cached = counter(40)
	completed.CostUSD = price(0.25)
	if _, err = store.Assistant(ctx, run, completed); err != nil {
		t.Fatal(err)
	}
	// A request that failed with known usage, and one that a crash left open.
	if run.RequestID, attempt, err = store.BeginRequestAttempt(ctx, run, 1); err != nil {
		t.Fatal(err)
	}
	if err = store.EndAttempt(ctx, run, attempt, core.AttemptResult{Status: "failed", Usage: core.ReportedUsage(counter(20), counter(2)), CostUSD: price(0.125)}); err != nil {
		t.Fatal(err)
	}
	if err = store.FailRequest(ctx, run); err != nil {
		t.Fatal(err)
	}
	if run.RequestID, _, err = store.BeginRequestAttempt(ctx, run, 1); err != nil {
		t.Fatal(err)
	}
	if err = store.Finish(ctx, run, finish(core.StatusFailed, string(core.CauseInterrupted), true, true)); err != nil {
		t.Fatal(err)
	}

	requests, err := store.Ledger(ctx, conversation.ID, run.ID)
	if err != nil || len(requests) != 3 || requests[0].Status != "completed" || requests[1].Status != "failed" || requests[2].Status != "interrupted" {
		t.Fatalf("%+v %v", requests, err)
	}
	if requests[0].Usage.Input != 107 || *requests[0].Cost != 0.250001 || requests[0].Provider == "" || requests[0].Model == "" {
		t.Fatalf("a request sums its attempts: %+v", requests[0])
	}
	usage, cost := LedgerTotals(requests)
	if usage.Input != 127 || usage.Output != 12 || !usage.InputUnknown || cost != nil {
		t.Fatalf("an interrupted request leaves the totals unknown: %+v %v", usage, cost)
	}
	entries := func() []LedgerRequest {
		t.Helper()
		entries, err := store.AllRequests(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		return entries
	}
	before := entries()
	if len(before) != 3 || before[0].Usage.Input+before[1].Usage.Input != 127 || !before[2].Usage.InputUnknown || before[0].Project == "" {
		t.Fatalf("%+v", before)
	}

	if _, err = store.DB.Exec(`UPDATE conversations SET deleted_at_ms=1 WHERE id=?`, conversation.ID); err != nil {
		t.Fatal(err)
	}
	purgeAll(t, store, conversation.ID)
	after := entries()
	if len(after) != len(before) {
		t.Fatalf("%+v", after)
	}
	for index := range before {
		if before[index].Model != after[index].Model || before[index].Project != after[index].Project || before[index].StartedMS != after[index].StartedMS || before[index].Status != after[index].Status {
			t.Fatalf("%+v %+v", before[index], after[index])
		}
	}
	if after[0].Usage.Input != 107 || *after[0].Cost != 0.250001 || after[1].Usage.Billed() != 22 {
		t.Fatalf("%+v", after)
	}
}
