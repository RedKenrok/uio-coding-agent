package report

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// UsageOptions selects the form of "uio usage": By groups the rows by "day", "week", "month", "model" or "project", or is empty for the standard periods; Since is the AGE or DATE of --since as given, or empty, and From the moment it names.
type UsageOptions struct {
	By    string
	Since string
	From  time.Time
}

// periodRow totals the requests of one period, model or project. Start and End are the first and last date a period covers, null for a model or project row and for "All stored".
type periodRow struct {
	Label    string           `json:"label"`
	Start    *string          `json:"start"`
	End      *string          `json:"end"`
	Requests int              `json:"requests"`
	Usage    core.UsageReport `json:"usage"`
	// subscription reports that the row holds requests of a subscription, which the text form shows in an extra column.
	subscription bool
}

// periodReport is the JSON form of "uio usage": the rows, and with --by their total. By, Since and Total are null when not asked for.
type periodReport struct {
	By    *string     `json:"by"`
	Since *string     `json:"since"`
	Rows  []periodRow `json:"rows"`
	Total *periodRow  `json:"total"`
}

// newPeriod starts a row at zero requests.
func newPeriod(label string) periodRow {
	return periodRow{Label: label, Usage: core.NewUsageReport()}
}

// add counts one request in the row.
func (row *periodRow) add(request store.LedgerRequest, subscription bool) {
	row.Usage.Add(request.Usage, request.Cost, request.Equivalent, subscription)
	row.subscription = row.subscription || subscription
	row.Requests++
}

// midnight is the start of the local day of moment. time.Date resolves a day that starts in a daylight saving change correctly, where subtracting hours would not.
func midnight(moment time.Time) time.Time {
	return time.Date(moment.Year(), moment.Month(), moment.Day(), 0, 0, 0, 0, moment.Location())
}

// periodStart is the start of the day, ISO week (from Monday) or month that moment falls in.
func periodStart(moment time.Time, by string) time.Time {
	day := midnight(moment)
	switch by {
	case "week":
		return day.AddDate(0, 0, -(int(day.Weekday())+6)%7)
	case "month":
		return time.Date(day.Year(), day.Month(), 1, 0, 0, 0, 0, day.Location())
	}
	return day
}

// periodEnd is the start of the next period after start.
func periodEnd(start time.Time, by string) time.Time {
	switch by {
	case "week":
		return start.AddDate(0, 0, 7)
	case "month":
		return start.AddDate(0, 1, 0)
	}
	return start.AddDate(0, 0, 1)
}

// periodLabel names a period the way a person reads it: 2026-12-07, the ISO week 2026-W49 or the month 2026-12.
func periodLabel(start time.Time, by string) string {
	switch by {
	case "week":
		year, week := start.ISOWeek()
		return fmt.Sprintf("%d-W%02d", year, week)
	case "month":
		return start.Format("2006-01")
	}
	return start.Format(time.DateOnly)
}

// summarizePeriods builds the rows of "uio usage". subscription reports whether a provider is used through a subscription, which is not billed per token.
func summarizePeriods(requests []store.LedgerRequest, options UsageOptions, now time.Time, subscription func(string) bool) (periodReport, error) {
	report := periodReport{By: nullable(options.By), Since: nullable(options.Since), Rows: []periodRow{}}
	since := options.From
	isSubscription := func(request store.LedgerRequest) bool { return subscription != nil && subscription(request.Provider) }
	if options.By == "" {
		// The standard periods overlap, so they have no total.
		type window struct {
			label string
			start time.Time
		}
		windows := []window{{"Today", periodStart(now, "day")}, {"This week", periodStart(now, "week")}, {"This month", periodStart(now, "month")}, {"All stored", time.Time{}}}
		if options.Since != "" {
			windows = []window{{"Since " + since.Format(time.DateOnly), since}}
		}
		for _, current := range windows {
			row := newPeriod(current.label)
			if !current.start.IsZero() {
				row.Start = nullable(current.start.Format(time.DateOnly))
			}
			for _, request := range requests {
				if !time.UnixMilli(request.StartedMS).Before(current.start) {
					row.add(request, isSubscription(request))
				}
			}
			report.Rows = append(report.Rows, row)
		}
		return report, nil
	}
	rows := map[string]*periodRow{}
	total := newPeriod("Total")
	for _, request := range requests {
		if time.UnixMilli(request.StartedMS).Before(since) {
			continue
		}
		model := request.Provider + "/" + request.Model
		key := model
		row := newPeriod(model)
		switch options.By {
		case "project":
			key, row.Label = request.Project, request.Project
			if key == "" {
				row.Label = "(no project)"
			}
		case "day", "week", "month":
			start := periodStart(time.UnixMilli(request.StartedMS).In(now.Location()), options.By)
			key = start.Format(time.DateOnly)
			row = newPeriod(periodLabel(start, options.By))
			row.Start, row.End = nullable(key), nullable(periodEnd(start, options.By).AddDate(0, 0, -1).Format(time.DateOnly))
		}
		if rows[key] == nil {
			rows[key] = &row
		}
		rows[key].add(request, isSubscription(request))
		total.add(request, isSubscription(request))
	}
	for _, row := range rows {
		report.Rows = append(report.Rows, *row)
	}
	slices.SortFunc(report.Rows, func(first, second periodRow) int {
		if first.Start != nil && second.Start != nil {
			// Newest first, because the recent periods are the ones a user checks.
			return cmp.Compare(*second.Start, *first.Start)
		}
		if comparison := cmp.Compare(second.Requests, first.Requests); comparison != 0 {
			return comparison
		}
		return cmp.Compare(first.Label, second.Label)
	})
	report.Total = &total
	return report, nil
}

// UsagePeriods totals the stored requests of every conversation per period, model or project.
func (reporter Reporter) UsagePeriods(ctx context.Context, options UsageOptions) error {
	requests, err := reporter.requests(ctx, false)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	report, err := summarizePeriods(requests, options, time.Now(), reporter.Subscription)
	if err != nil {
		return exitcode.With(core.ExitUsage, err)
	}
	return reporter.Write(report, func() error {
		if len(requests) == 0 {
			reporter.Presentation.Println("No completed model requests yet.")
			return nil
		}
		reporter.printPeriods(report, options.By)
		return nil
	})
}

// printPeriods writes the text form of a period report, with an API-equivalent column only when a row holds subscription requests.
func (reporter Reporter) printPeriods(report periodReport, by string) {
	rows := report.Rows
	if report.Total != nil {
		rows = append(slices.Clone(rows), *report.Total)
	}
	equivalent := slices.ContainsFunc(rows, func(row periodRow) bool { return row.subscription })
	first := map[string]string{"": "Period", "day": "Day", "week": "Week", "month": "Month", "model": "Model", "project": "Project"}[by]
	header := []string{first, "Requests", "Input", "Cache read", "Output", "Billed", "Cost"}
	if equivalent {
		header = append(header, "API-equivalent")
	}
	cells := [][]string{header}
	for _, row := range rows {
		usage := row.Usage.Usage
		missing := row.Usage.Missing
		line := []string{row.Label, groupDigits(int64(row.Requests)), reportCounter(inputOf(usage), missing["input_tokens"]), reportCounter(usage.Cached, missing["cache_read_tokens"]), reportCounter(outputOf(usage), missing["output_tokens"]), reportCounter(row.Usage.Billed, missing["billed_tokens"]), partial(money(row.Usage.Cost, "$"), row.Usage.Unpriced(false), row.Usage.Cost != nil, "unpriced")}
		if equivalent {
			line = append(line, partial(money(row.Usage.Equivalent, "~$"), row.Usage.Unpriced(true), row.Usage.Equivalent != nil, "unpriced"))
		}
		cells = append(cells, line)
	}
	for _, line := range Table(cells) {
		reporter.Presentation.Println(line)
	}
	if equivalent {
		reporter.Presentation.Println("A subscription is not billed per token; API-equivalent is what its requests would cost at the public API prices.")
	}
}

// money writes a total with cents, or with four decimals below a dollar, where cents would hide most of a day's use of a cheap model.
func money(amount *float64, prefix string) string {
	switch {
	case amount == nil:
		return "unknown"
	case *amount < 1:
		return fmt.Sprintf("%s%.4f", prefix, *amount)
	}
	return fmt.Sprintf("%s%.2f", prefix, *amount)
}
