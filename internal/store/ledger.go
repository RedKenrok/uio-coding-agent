package store

import (
	"context"
	"database/sql"
	"math"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// LedgerRequest is one settled model request of the request journal with the usage and prices of all its attempts. Conversation, Run and EventID are empty once the conversation was purged; the rest stays. A counter or price is unknown when any attempt did not report it, and a request without attempts has unknown usage, because the provider may have billed work the process never saw.
type LedgerRequest struct {
	ID           int64
	Conversation string
	Run          string
	// EventID is the assistant_turn or context_compacted event a completed request produced, or zero.
	EventID  int64
	Intent   core.RequestIntent
	Status   string
	Provider string
	Model    string
	Project  string
	// StartedMS and FinishedMS bound the request in Unix milliseconds; FirstOutputMS is when its completed attempt delivered the first output, or nil.
	StartedMS     int64
	FinishedMS    int64
	FirstOutputMS *int64
	Usage         core.Usage
	Cost          *float64
	Equivalent    *float64
	// CacheMiss and RebuildCause are why a completed request read less from the prompt cache than it could have, empty for a hit or a request that did not complete.
	CacheMiss    string
	RebuildCause string
}

// ledgerColumns are the usage counters summed over a request's attempts, in the order ledgerUsage reads them.
var ledgerColumns = []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "cache_write_5m_tokens", "cache_write_1h_tokens", "uncached_input_tokens", "reasoning_tokens", "cost_micro_usd", "equivalent_micro_usd"}

// ledgerQuery selects settled requests with their attempts summed. A sum counts only when every attempt reported the column, which the count of non-NULL values tells; attempts still pending or awaiting usage belong to a request that has not settled.
func ledgerQuery(condition string) string {
	var sums []string
	for _, column := range ledgerColumns {
		sums = append(sums, "sum(a."+column+"),count(a."+column+")")
	}
	return `SELECT p.id,coalesce(p.conversation_id,''),coalesce(p.run_id,''),coalesce(p.event_id,0),p.intent,p.status,p.provider,p.model,p.project,
		p.started_at_ms,coalesce(p.finished_at_ms,p.started_at_ms),coalesce(p.cache_miss_reason,''),coalesce(p.rebuild_cause,''),
		max(CASE a.status WHEN 'completed' THEN a.first_output_at_ms END),count(a.id),` + strings.Join(sums, ",") + ` FROM provider_requests p
		LEFT JOIN provider_attempts a ON a.request_id=p.id AND a.status IN ('completed','failed','interrupted')
		WHERE p.status IN ('completed','failed','interrupted') AND ` + condition + ` GROUP BY p.id
		ORDER BY p.id`
}

// scanLedger reads one row of ledgerQuery.
func scanLedger(rows *sql.Rows) (LedgerRequest, error) {
	var request LedgerRequest
	var first sql.NullInt64
	var attempts int64
	values := make([]sql.NullInt64, len(ledgerColumns))
	counts := make([]int64, len(ledgerColumns))
	targets := []any{&request.ID, &request.Conversation, &request.Run, &request.EventID, &request.Intent, &request.Status, &request.Provider, &request.Model, &request.Project, &request.StartedMS, &request.FinishedMS, &request.CacheMiss, &request.RebuildCause, &first, &attempts}
	for index := range ledgerColumns {
		targets = append(targets, &values[index], &counts[index])
	}
	if err := rows.Scan(targets...); err != nil {
		return request, err
	}
	if first.Valid {
		request.FirstOutputMS = &first.Int64
	}
	known := func(index int) *int64 {
		if attempts == 0 || counts[index] != attempts {
			return nil
		}
		return &values[index].Int64
	}
	request.Usage = core.ReportedUsage(known(0), known(1))
	request.Usage.Cached, request.Usage.CacheWrite, request.Usage.CacheWrite5m, request.Usage.CacheWrite1h = known(2), known(3), known(4), known(5)
	request.Usage.Uncached, request.Usage.Reasoning = known(6), known(7)
	request.Cost, request.Equivalent = dollars(known(8)), dollars(known(9))
	return request, nil
}

// Ledger lists the settled requests of a conversation, or of one of its runs when run is not empty, in the order they were sent.
func (store *Store) Ledger(ctx context.Context, conversation, run string) ([]LedgerRequest, error) {
	if run != "" {
		return queryAll(ctx, store.DB, ledgerQuery(`p.conversation_id=? AND p.run_id=?`), scanLedger, conversation, run)
	}
	return queryAll(ctx, store.DB, ledgerQuery(`p.conversation_id=?`), scanLedger, conversation)
}

// runLedger lists the settled requests of one run inside an open transaction.
func runLedger(ctx context.Context, querier reader, run string) ([]LedgerRequest, error) {
	return queryAll(ctx, querier, ledgerQuery(`p.run_id=?`), scanLedger, run)
}

// LedgerTotals sums the usage and cost of requests. A counter or cost that any request lacks makes the total unknown rather than undercounting it.
func LedgerTotals(requests []LedgerRequest) (core.Usage, *float64) {
	var totals core.Usage
	var cost *float64
	costKnown := true
	for index, request := range requests {
		totals.InputUnknown = totals.InputUnknown || request.Usage.InputUnknown
		totals.OutputUnknown = totals.OutputUnknown || request.Usage.OutputUnknown
		totals.Input += request.Usage.Input
		totals.Output += request.Usage.Output
		totals.Cached = core.AddCounter(totals.Cached, request.Usage.Cached, index)
		totals.CacheWrite = core.AddCounter(totals.CacheWrite, request.Usage.CacheWrite, index)
		totals.CacheWrite5m = core.AddCounter(totals.CacheWrite5m, request.Usage.CacheWrite5m, index)
		totals.CacheWrite1h = core.AddCounter(totals.CacheWrite1h, request.Usage.CacheWrite1h, index)
		totals.Uncached = core.AddCounter(totals.Uncached, request.Usage.Uncached, index)
		totals.Reasoning = core.AddCounter(totals.Reasoning, request.Usage.Reasoning, index)
		if request.Cost == nil {
			costKnown = false
		} else if costKnown {
			if cost == nil {
				cost = new(float64)
			}
			*cost += *request.Cost
		}
	}
	// A cache read is part of the input, so an unknown input leaves the share of it unknown too.
	if totals.InputUnknown {
		totals.Cached = nil
	}
	if !costKnown {
		cost = nil
	}
	return totals, cost
}

// Report sums requests into the usage object of the JSON results. subscription tells whether a provider is a subscription, whose requests add to the API-equivalent price instead of the estimated cost.
func Report(requests []LedgerRequest, subscription func(provider string) bool) core.UsageReport {
	report := core.NewUsageReport()
	for _, request := range requests {
		report.Add(request.Usage, request.Cost, request.Equivalent, subscription != nil && subscription(request.Provider))
	}
	return report
}

// Usage sums the token usage of a conversation, or of one run when run is not empty.
func (store *Store) Usage(ctx context.Context, id, run string) (core.Usage, error) {
	requests, err := store.Ledger(ctx, id, run)
	usage, _ := LedgerTotals(requests)
	return usage, err
}

// Cost sums the estimated cost of a conversation, or of one run when run is not empty. It is nil when any request had no known price.
func (store *Store) Cost(ctx context.Context, id, run string) (*float64, error) {
	requests, err := store.Ledger(ctx, id, run)
	_, cost := LedgerTotals(requests)
	return cost, err
}

// RequestUsages returns the usage of each request that Usage sums for the same conversation and run. Prices with a long-context tier apply per request, so pricing the summed total instead would overstate the cost.
func (store *Store) RequestUsages(ctx context.Context, id, run string) ([]core.Usage, error) {
	requests, err := store.Ledger(ctx, id, run)
	usages := make([]core.Usage, len(requests))
	for index, request := range requests {
		usages[index] = request.Usage
	}
	return usages, err
}

// micro converts a price in dollars to whole millionths of a dollar for storage; nil stays unknown.
func micro(dollars *float64) any {
	if dollars == nil {
		return nil
	}
	return int64(math.Round(*dollars * 1e6))
}

// dollars converts stored millionths of a dollar back to dollars; nil stays unknown.
func dollars(micro *int64) *float64 {
	if micro == nil {
		return nil
	}
	value := float64(*micro) / 1e6
	return &value
}
