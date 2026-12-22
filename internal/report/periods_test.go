package report

import (
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// amsterdam has daylight saving time, so the tests cover days of 23 and 25 hours.
func amsterdam(t *testing.T) *time.Location {
	t.Helper()
	location, err := time.LoadLocation("Europe/Amsterdam")
	if err != nil {
		t.Fatal(err)
	}
	return location
}

// entryAt is one request at a local time with the given billed tokens and price.
func entryAt(moment time.Time, model string, billed int64, cost, equivalent *float64) store.LedgerRequest {
	provider, id, _ := strings.Cut(model, "/")
	usage := core.ReportedUsage(&billed, new(int64))
	usage.Cached = new(int64)
	return store.LedgerRequest{StartedMS: moment.UnixMilli(), Provider: provider, Model: id, Usage: usage, Cost: cost, Equivalent: equivalent}
}

// price returns a pointer to amount.
func price(amount float64) *float64 { return &amount }

// TestPeriodsFollowTheLocalCalendar protects the periods around a daylight saving change and a week that crosses a month: a request late on Sunday belongs to that week, and weeks start on Monday.
func TestPeriodsFollowTheLocalCalendar(t *testing.T) {
	location := amsterdam(t)
	// Daylight saving time starts on Sunday 2026-03-29 in Amsterdam; Monday 2026-03-30 starts the next ISO week, 14.
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, location)
	entries := []store.LedgerRequest{
		entryAt(time.Date(2026, 3, 29, 23, 30, 0, 0, location), "openai/gpt-6-sol", 100, price(0.5), nil),
		entryAt(time.Date(2026, 3, 30, 0, 30, 0, 0, location), "openai/gpt-6-sol", 200, price(0.25), nil),
		entryAt(time.Date(2026, 4, 1, 9, 0, 0, 0, location), "openai/gpt-6-sol", 400, price(1), nil),
	}
	none := func(string) bool { return false }
	weeks, err := summarizePeriods(entries, UsageOptions{By: "week"}, now, none)
	if err != nil || len(weeks.Rows) != 2 || weeks.Rows[0].Label != "2026-W14" || *weeks.Rows[0].Start != "2026-03-30" || *weeks.Rows[0].End != "2026-04-05" || *weeks.Rows[0].Usage.Billed != 600 || weeks.Rows[1].Label != "2026-W13" || *weeks.Rows[1].Usage.Billed != 100 {
		t.Fatalf("%+v %v", weeks, err)
	}
	months, _ := summarizePeriods(entries, UsageOptions{By: "month"}, now, none)
	if len(months.Rows) != 2 || months.Rows[0].Label != "2026-04" || months.Rows[0].Requests != 1 || *months.Total.Usage.Cost != 1.75 {
		t.Fatalf("%+v", months)
	}
	standard, _ := summarizePeriods(entries, UsageOptions{}, now, none)
	if standard.Rows[0].Requests != 1 || standard.Rows[1].Requests != 2 || standard.Rows[2].Requests != 1 || standard.Rows[3].Requests != 3 {
		t.Fatalf("%+v", standard)
	}
}

// TestPeriodsInHalfHourTimeZone protects days in a time zone whose offset is not whole hours: two requests 30 minutes apart, on either side of midnight in Kolkata (UTC+05:30), fall on the same UTC day and hour but on different local days.
func TestPeriodsInHalfHourTimeZone(t *testing.T) {
	location, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, location)
	entries := []store.LedgerRequest{
		entryAt(time.Date(2026, 3, 31, 23, 45, 0, 0, location), "openai/gpt-6-sol", 100, price(0.5), nil),
		entryAt(time.Date(2026, 4, 1, 0, 15, 0, 0, location), "openai/gpt-6-sol", 200, price(0.25), nil),
	}
	days, err := summarizePeriods(entries, UsageOptions{By: "day"}, now, func(string) bool { return false })
	if err != nil || len(days.Rows) != 2 || *days.Rows[0].Start != "2026-04-01" || *days.Rows[0].Usage.Billed != 200 || *days.Rows[1].Start != "2026-03-31" || *days.Rows[1].Usage.Billed != 100 {
		t.Fatalf("%+v %v", days, err)
	}
}

// TestPeriodPrices protects how prices add up: a subscription request counts toward the API-equivalent and leaves the cost known, while one request without a price makes its row's cost unknown.
func TestPeriodPrices(t *testing.T) {
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	entries := []store.LedgerRequest{
		entryAt(now, "openai/gpt-6-sol", 100, price(0.5), nil),
		entryAt(now, "chatgpt/gpt-6-sol", 100, nil, price(0.75)),
		entryAt(now, "local/model", 100, nil, nil),
	}
	subscription := func(provider string) bool { return provider == "chatgpt" }
	models, _ := summarizePeriods(entries, UsageOptions{By: "model"}, now, subscription)
	for _, row := range models.Rows {
		switch row.Label {
		case "openai/gpt-6-sol":
			if *row.Usage.Cost != 0.5 || *row.Usage.Equivalent != 0 || row.subscription {
				t.Fatalf("%+v", row)
			}
		case "chatgpt/gpt-6-sol":
			if *row.Usage.Cost != 0 || *row.Usage.Equivalent != 0.75 || !row.subscription {
				t.Fatalf("%+v", row)
			}
		case "local/model":
			if row.Usage.Cost != nil {
				t.Fatalf("%+v", row)
			}
		}
	}
	if *models.Total.Usage.Cost != 0.5 || models.Total.Usage.Unpriced(false) != 1 || *models.Total.Usage.Equivalent != 0.75 || models.Total.Usage.Unpriced(true) != 0 || *models.Total.Usage.Billed != 300 {
		t.Fatalf("%+v", models.Total)
	}
	// When no non-subscription request has a price, mixing a subscription request must not turn Cost into zero.
	mixed, _ := summarizePeriods([]store.LedgerRequest{
		entryAt(now, "chatgpt/gpt-6-sol", 100, nil, price(0.75)),
		entryAt(now, "local/model", 100, nil, nil),
	}, UsageOptions{By: "model"}, now, subscription)
	if mixed.Total.Usage.Cost != nil || mixed.Total.Usage.Unpriced(false) != 1 || *mixed.Total.Usage.Equivalent != 0.75 || mixed.Total.Usage.Unpriced(true) != 0 {
		t.Fatalf("unpriced local request mixed with subscription must leave Cost unknown: %+v", mixed.Total)
	}
}
