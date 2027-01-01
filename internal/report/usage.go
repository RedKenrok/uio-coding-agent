package report

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// usageRow is one settled model request: the input it carried, how much of that input the provider read from or wrote to its prompt cache, what it generated and how long that took. Counters the provider did not report stay null rather than zero, so a missing report never looks like a cache miss or a request without reasoning.
type usageRow struct {
	Conversation string `json:"conversation_id"`
	RunID        string `json:"run_id"`
	// EventID is the event the request produced, or null for a failed or interrupted request, which produced none.
	EventID *string `json:"event_id"`
	Turn    int     `json:"turn"`
	Step    int     `json:"step"`
	// Intent is "turn" for a request that continues the run and "compaction" for one that summarized its history; a compaction row repeats the step it followed.
	Intent string `json:"intent"`
	// Status is completed, failed or interrupted. A failed request is billed too, so the rows add up to the run's totals.
	Status string `json:"status"`
	Model  string `json:"model"`
	// Effort is null when the request left the effort to the provider's default.
	Effort    *string          `json:"effort"`
	Usage     core.UsageReport `json:"usage"`
	ReadShare *float64         `json:"cache_read_share"`
	// MissReason is null when the request read what the cache could hold.
	MissReason   *string `json:"cache_miss_reason"`
	RebuildCause *string `json:"rebuild_cause"`
	// DurationMS runs from recording the request before it was sent to recording how it ended, so it includes retries and reading the whole stream.
	DurationMS    *int64 `json:"duration_ms"`
	FirstOutputMS *int64 `json:"first_output_ms"`
	// TokensPerSecond divides the output by the time from the first output to the end, so the wait before the model started does not lower it. It is null when that time is zero or unknown.
	TokensPerSecond *float64 `json:"output_tokens_per_second"`
	// The counters of Usage as the text table shows them; a counter the provider did not report stays nil rather than zero, so a missing report never looks like a cache miss.
	input, cacheRead, cacheWrite, output, reasoning *int64
	cost                                            *float64
}

// requestUsage lists the conversation's own requests, including those inherited through a fork, with the usage the request journal holds for each. Subagents run in their own conversations with their own cache prefixes, so their requests would only blur the parent's read share. A failed or interrupted request has no event; it follows the requests its run sent before it.
func requestUsage(events []core.Event, nested map[string]bool, timings store.Timings, subscription func(string) bool) []usageRow {
	rows := []usageRow{}
	turnNumber, step := 0, 0
	unsettled := map[string][]store.LedgerRequest{}
	for run, requests := range timings.Unsettled {
		unsettled[run] = requests
	}
	// flush adds the unsettled requests of run that were sent before request, or all of them when request is zero.
	flush := func(run, conversation string, request int64) {
		pending := unsettled[run]
		for len(pending) > 0 && (request == 0 || pending[0].ID < request) {
			row := ledgerRow(pending[0], subscription, usageRow{Conversation: conversation, RunID: run, Turn: turnNumber, Step: step, Intent: string(pending[0].Intent)})
			if len(rows) > 0 {
				row.Effort = rows[len(rows)-1].Effort
			}
			rows = append(rows, row)
			pending = pending[1:]
		}
		unsettled[run] = pending
	}
	var lastRun, lastConversation string
	for _, event := range events {
		if nested[event.Conversation] {
			continue
		}
		switch event.Kind {
		case core.EventUserMessage:
			turnNumber, step = turnNumber+1, 0
		case core.EventRunFinished:
			flush(event.Run, event.Conversation, 0)
		case core.EventAssistantTurn, core.EventContextCompacted:
			if event.Kind == core.EventContextCompacted {
				var compacted store.Compacted
				// The agent wrote this summary in its own turn, so no request belongs to the marker.
				if json.Unmarshal(event.Payload, &compacted) == nil && compacted.Cause == core.CompactRequestedCause {
					continue
				}
			}
			request := timings.Requests[event.ID]
			flush(event.Run, event.Conversation, request.ID)
			key := event.Key
			row := usageRow{Conversation: event.Conversation, RunID: event.Run, EventID: &key, Turn: turnNumber, Step: step, Intent: string(core.IntentCompaction)}
			if event.Kind == core.EventAssistantTurn {
				assistantTurn, err := event.Turn()
				if err != nil {
					continue
				}
				step++
				row.Step, row.Intent = step, string(core.IntentTurn)
				row.Model, row.Effort = turnModel(assistantTurn), nullable(assistantTurn.Effort)
			} else {
				var compacted store.Compacted
				if json.Unmarshal(event.Payload, &compacted) != nil {
					continue
				}
				// The compaction row repeats the effort of the request it followed.
				if len(rows) > 0 {
					row.Effort = rows[len(rows)-1].Effort
				}
			}
			rows = append(rows, ledgerRow(request, subscription, row))
		}
		lastRun, lastConversation = event.Run, event.Conversation
	}
	// A run that has not finished yet can still have failed requests after its last event.
	if lastRun != "" {
		flush(lastRun, lastConversation, 0)
	}
	return rows
}

// ledgerRow fills row with the usage, cost and timing of request. A request missing from the journal, which only a damaged database has, keeps every counter unknown.
func ledgerRow(request store.LedgerRequest, subscription func(string) bool, row usageRow) usageRow {
	row.Status = request.Status
	if row.Status == "" {
		row.Status = "completed"
		request.Usage = core.ReportedUsage(nil, nil)
	}
	if row.Model == "" && request.Provider != "" {
		row.Model = request.Provider + "/" + request.Model
	}
	row.Usage = store.Report([]store.LedgerRequest{request}, subscription)
	row.cacheRead, row.cacheWrite, row.reasoning = request.Usage.Cached, request.Usage.CacheWrite, request.Usage.Reasoning
	row.cost = request.Cost
	row.MissReason, row.RebuildCause = nullable(request.CacheMiss), nullable(request.RebuildCause)
	if !request.Usage.InputUnknown {
		input := request.Usage.Input
		row.input = &input
	}
	if !request.Usage.OutputUnknown {
		outputTokens := request.Usage.Output
		row.output = &outputTokens
	}
	row.ReadShare = readShare(row.input, row.cacheRead)
	if request.ID != 0 {
		row.DurationMS, row.FirstOutputMS, row.TokensPerSecond = requestTiming(request, row.output)
	}
	return row
}

// turnModel names the model that answered as provider/model, the form --model accepts.
func turnModel(assistantTurn core.Turn) string {
	if assistantTurn.Provider == "" {
		return assistantTurn.Model
	}
	return assistantTurn.Provider + "/" + assistantTurn.Model
}

// requestTiming derives the duration, the time to the first output and the output rate of one request from its stored timestamps.
func requestTiming(timing store.LedgerRequest, outputTokens *int64) (duration, first *int64, rate *float64) {
	elapsed := timing.FinishedMS - timing.StartedMS
	duration = &elapsed
	if timing.FirstOutputMS == nil {
		return duration, nil, nil
	}
	untilFirstOutput := *timing.FirstOutputMS - timing.StartedMS
	first = &untilFirstOutput
	if generating := timing.FinishedMS - *timing.FirstOutputMS; outputTokens != nil && generating > 0 {
		perSecond := float64(*outputTokens) / (float64(generating) / 1000)
		rate = &perSecond
	}
	return duration, first, rate
}

// readShare is the fraction of input tokens served from the prompt cache. Input totals include cache reads for every adapter, so the share is at most one.
func readShare(input, read *int64) *float64 {
	if input == nil || read == nil || *input == 0 {
		return nil
	}
	share := float64(*read) / float64(*input)
	return &share
}

// inputOf is the input counter of a usage total, or nil when it is unknown.
func inputOf(usage core.Usage) *int64 {
	if usage.InputUnknown {
		return nil
	}
	return &usage.Input
}

// outputOf is the output counter of a usage total, or nil when it is unknown.
func outputOf(usage core.Usage) *int64 {
	if usage.OutputUnknown {
		return nil
	}
	return &usage.Output
}

// usageShare is the read share of a usage total, unknown when its input is.
func usageShare(usage core.Usage) *float64 {
	if usage.InputUnknown {
		return nil
	}
	return readShare(inputOf(usage), usage.Cached)
}

// printUsage writes the text form of uio usage -c: one row per request and a total.
func printUsage(presentation *output.Presentation, rows []usageRow) error {
	if len(rows) == 0 {
		presentation.Println("No completed model requests yet.")
		return nil
	}
	cells := [][]string{{"Turn", "Step", "Input", "Cache read", "Cache write", "Read share", "Output", "Reasoning", "Time", "tok/s", "Cost", "Miss reason"}}
	var input, read, write, outputTokens, reasoning, duration partialTotal[int64]
	var cost partialTotal[float64]
	for _, row := range rows {
		stepCell := fmt.Sprint(row.Step)
		switch {
		case row.Status != "completed":
			stepCell = row.Status
		case row.Intent == string(core.IntentCompaction):
			stepCell = "compact"
		}
		cells = append(cells, []string{
			fmt.Sprint(row.Turn),
			stepCell,
			counter(row.input),
			counter(row.cacheRead),
			counter(row.cacheWrite),
			share(row.ReadShare),
			counter(row.output),
			counter(row.reasoning),
			seconds(row.DurationMS),
			rate(row.TokensPerSecond),
			dollars(row.cost),
			missLabel(row.MissReason, row.RebuildCause),
		})
		input.add(row.input)
		read.add(row.cacheRead)
		write.add(row.cacheWrite)
		outputTokens.add(row.output)
		reasoning.add(row.reasoning)
		duration.add(row.DurationMS)
		cost.add(row.cost)
	}
	// The read share compares two sums, which only means something when both cover the same requests.
	readTotal := share(nil)
	if input.missing == 0 && read.missing == 0 {
		readTotal = share(readShare(input.value(), read.value()))
	}
	cells = append(cells, []string{"Total", "", input.text(counter, "unknown"), read.text(counter, "unknown"), write.text(counter, "unknown"), readTotal, outputTokens.text(counter, "unknown"), reasoning.text(counter, "unknown"), duration.text(seconds, "unknown"), "", cost.text(dollars, "unpriced")})
	for _, line := range Table(cells) {
		presentation.Println(line)
	}
	return nil
}

// partialTotal sums a column over requests that may lack the value. It keeps the sum of the requests that have it and counts the others, so one local or unpriced request does not hide the rest.
type partialTotal[Number int64 | float64] struct {
	sum     Number
	known   bool
	missing int
}

// add counts one request's value, or one request without it when value is nil.
func (total *partialTotal[Number]) add(value *Number) {
	if value == nil {
		total.missing++
		return
	}
	total.sum += *value
	total.known = true
}

// value is the known sum, or nil when no request had the value.
func (total partialTotal[Number]) value() *Number {
	if !total.known {
		return nil
	}
	sum := total.sum
	return &sum
}

// text writes the known sum with format and, when requests lacked the value, how many: "$14.82 (+ 3 unpriced)".
func (total partialTotal[Number]) text(format func(*Number) string, word string) string {
	return partial(format(total.value()), total.missing, total.known, word)
}

// partial adds the number of requests a known sum leaves out to its text. A sum that no request reported stays as format wrote it, such as "unknown".
func partial(text string, missing int, known bool, word string) string {
	if missing == 0 || !known {
		return text
	}
	return fmt.Sprintf("%s (+ %d %s)", text, missing, word)
}

// seconds writes a stored duration with one decimal, because one model request can take less than a second.
func seconds(milliseconds *int64) string {
	if milliseconds == nil {
		return "unknown"
	}
	return textutil.Duration(time.Duration(*milliseconds) * time.Millisecond)
}

// rate writes an output rate in tokens per second, or unknown.
func rate(perSecond *float64) string {
	if perSecond == nil {
		return "unknown"
	}
	return fmt.Sprintf("%.1f", *perSecond)
}

// reportCounter writes a counter of a usage report with the number of requests that did not report it.
func reportCounter(count *int64, missing int) string {
	return partial(counter(count), missing, count != nil, "unknown")
}

// counter writes a token count with grouped digits, or unknown when it was not reported.
func counter(count *int64) string {
	if count == nil {
		return "unknown"
	}
	return groupDigits(*count)
}

// share writes a fraction as a percentage, or unknown.
func share(fraction *float64) string {
	if fraction == nil {
		return "unknown"
	}
	return fmt.Sprintf("%.1f%%", *fraction*100)
}

// dollars writes an estimated cost with enough decimals for a single cheap request.
func dollars(amount *float64) string {
	if amount == nil {
		return "unknown"
	}
	return fmt.Sprintf("$%.6f", *amount)
}

// nullable turns an empty string into a JSON null, which says the value does not apply.
func nullable(text string) *string {
	if text == "" {
		return nil
	}
	return &text
}

// missLabel shows a rebuilt miss with its cause, such as "rebuilt (model)", and a hit as an empty cell.
func missLabel(reason, cause *string) string {
	switch {
	case reason == nil:
		return ""
	case cause != nil:
		return *reason + " (" + *cause + ")"
	}
	return *reason
}

// usageTotals sums requests into a usage object. notRead is the input not read from the prompt cache, which the text form shows; like the usage object it sums the requests that report it and counts the others.
type usageTotals struct {
	Requests int              `json:"requests"`
	Usage    core.UsageReport `json:"usage"`
	notRead  partialTotal[int64]
}

// newTotals starts totals at zero requests.
func newTotals() usageTotals {
	return usageTotals{Usage: core.NewUsageReport()}
}

// add counts one more request in the totals.
func (totals *usageTotals) add(request store.LedgerRequest, subscription func(string) bool) {
	totals.Usage.Add(request.Usage, request.Cost, request.Equivalent, subscription != nil && subscription(request.Provider))
	var notRead *int64
	if !request.Usage.InputUnknown && request.Usage.Cached != nil {
		rest := request.Usage.Input - *request.Usage.Cached
		notRead = &rest
	}
	totals.notRead.add(notRead)
	totals.Requests++
}

// missGroup totals the requests with one miss reason and, for rebuilt epochs, one cause.
type missGroup struct {
	MissReason   *string `json:"cache_miss_reason"`
	RebuildCause *string `json:"rebuild_cause"`
	usageTotals
}

// usageSummary is the JSON form of "uio usage": the totals per miss reason and overall.
type usageSummary struct {
	Reasons []missGroup `json:"reasons"`
	Total   usageTotals `json:"total"`
}

// missOrder lists hits first and then the reasons from expected to suspicious, so the rows a user can act on are easy to compare.
var missOrder = []string{"", core.MissFirst, core.MissRebuilt, core.MissBelowMinimum, core.MissExpired, core.MissSchema, core.MissUnexplained, core.MissUnknown}

// summarizeUsage groups requests by miss reason and rebuild cause, in missOrder.
func summarizeUsage(requests []store.LedgerRequest, subscription func(string) bool) usageSummary {
	groups := map[[2]string]*missGroup{}
	summary := usageSummary{Reasons: []missGroup{}, Total: newTotals()}
	for _, request := range requests {
		key := [2]string{request.CacheMiss, request.RebuildCause}
		if groups[key] == nil {
			groups[key] = &missGroup{MissReason: nullable(request.CacheMiss), RebuildCause: nullable(request.RebuildCause), usageTotals: newTotals()}
		}
		groups[key].add(request, subscription)
		summary.Total.add(request, subscription)
	}
	keys := slices.Collect(maps.Keys(groups))
	rank := func(reason string) int {
		if index := slices.Index(missOrder, reason); index >= 0 {
			return index
		}
		return len(missOrder)
	}
	slices.SortFunc(keys, func(first, second [2]string) int {
		if comparison := cmp.Compare(rank(first[0]), rank(second[0])); comparison != 0 {
			return comparison
		}
		return cmp.Compare(first[0]+"\x00"+first[1], second[0]+"\x00"+second[1])
	})
	for _, key := range keys {
		summary.Reasons = append(summary.Reasons, *groups[key])
	}
	return summary
}

// Usage totals the stored requests of every conversation by why they missed the prompt cache.
func (reporter Reporter) Usage(ctx context.Context) error {
	requests, err := reporter.requests(ctx, true)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	summary := summarizeUsage(requests, reporter.Subscription)
	return reporter.Write(summary, func() error {
		if summary.Total.Requests == 0 {
			reporter.Presentation.Println("No completed model requests yet.")
			return nil
		}
		cells := [][]string{{"Miss reason", "Requests", "Input", "Cache read", "Uncached input", "Cost"}}
		row := func(label string, totals usageTotals) []string {
			usage := totals.Usage.Usage
			missing := totals.Usage.Missing
			return []string{label, groupDigits(int64(totals.Requests)), reportCounter(inputOf(usage), missing["input_tokens"]), reportCounter(usage.Cached, missing["cache_read_tokens"]), totals.notRead.text(counter, "unknown"), partial(dollars(totals.Usage.Cost), totals.Usage.Unpriced(false), totals.Usage.Cost != nil, "unpriced")}
		}
		for _, group := range summary.Reasons {
			label := missLabel(group.MissReason, group.RebuildCause)
			if label == "" {
				label = "none (hit)"
			}
			cells = append(cells, row(label, group.usageTotals))
		}
		cells = append(cells, row("Total", summary.Total))
		for _, line := range Table(cells) {
			reporter.Presentation.Println(line)
		}
		return nil
	})
}

// requests scopes totals before aggregation, so unrelated or purged requests cannot affect an agent's report.
func (reporter Reporter) requests(ctx context.Context, completed bool) ([]store.LedgerRequest, error) {
	if reporter.Parent == nil {
		return reporter.Store.AllRequests(ctx, completed)
	}
	requests, err := reporter.Store.Ledger(ctx, reporter.Parent.Conversation, "")
	if completed {
		requests = slices.DeleteFunc(requests, func(request store.LedgerRequest) bool { return request.Status != "completed" })
	}
	return requests, err
}
