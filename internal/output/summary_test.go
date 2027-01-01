package output

import (
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestCompactTokens protects the rounding and unit boundaries of token counts: half rounds up, the unit is chosen after rounding, and a count never needs more than four significant characters below 1000M.
func TestCompactTokens(t *testing.T) {
	for count, want := range map[int64]string{
		0: "0", 999: "999", 1000: "1.0k", 1049: "1.0k", 1050: "1.1k", 9949: "9.9k", 9950: "10k",
		178_000: "178k", 999_499: "999k", 999_500: "1.0M", 999_600: "1.0M", 3_040_000: "3.0M",
		9_949_999: "9.9M", 9_950_000: "10M", 1_049_999_999: "1050M",
	} {
		if got := compactTokens(count); got != want {
			t.Errorf("%d: %q, want %q", count, got, want)
		}
	}
}

// TestFillIcon protects the quarter-circle thresholds of the context fill icon, including values past 100%.
func TestFillIcon(t *testing.T) {
	for _, testCase := range []struct {
		fill float64
		want string
	}{
		{0, "○"}, {0.1249, "○"}, {0.125, "◔"}, {0.4999, "◔"}, {0.5, "◕"}, {0.8749, "◕"}, {0.875, "●"}, {1, "●"}, {1.3, "●"},
	} {
		if got := fillIcon(testCase.fill); got != testCase.want {
			t.Errorf("%v: %s, want %s", testCase.fill, got, testCase.want)
		}
	}
}

// TestFooterLine protects the one-line footer in its unicode and ASCII forms: unknown values are omitted, no cost is shown, and the context segment needs both a window and a last request.
func TestFooterLine(t *testing.T) {
	int64Pointer := func(value int64) *int64 { return &value }
	floatPointer := func(value float64) *float64 { return &value }
	full := core.Usage{Input: 3_190_000, Output: 15_000, Cached: int64Pointer(3_000_000), CacheWrite: int64Pointer(12_000), Uncached: int64Pointer(178_000)}
	last := &core.Usage{Input: 80_000, Output: 7_312}
	for _, testCase := range []struct {
		name          string
		footer        Footer
		unicode, want string
	}{
		{"full", Footer{Usage: full, Cost: floatPointer(0.8104), Window: 272_000, Last: last}, "↑178k ↓15k ↻3.0M/94.0% ◔32.1%/272k", "in 178k out 15k cache 3.0M/94.0% ctx 32.1%/272k"},
		{"subscription", Footer{Usage: full, Subscription: true, Plan: "ChatGPT plan", Equivalent: floatPointer(0.8104), Window: 272_000, Last: last}, "↑178k ↓15k ↻3.0M/94.0% ◔32.1%/272k", "in 178k out 15k cache 3.0M/94.0% ctx 32.1%/272k"},
		// Without cache counters the total input is the best known uncached figure.
		{"unknown cache", Footer{Usage: core.Usage{Input: 950, Output: 12}, Cost: floatPointer(0.002), Window: 1000, Last: &core.Usage{Input: 950, Output: 12}}, "↑950 ↓12 ●96.2%/1.0k", "in 950 out 12 ctx 96.2%/1.0k"},
		{"derived uncached", Footer{Usage: core.Usage{Input: 1000, Output: 5, Cached: int64Pointer(600), CacheWrite: int64Pointer(100)}, Cost: floatPointer(1)}, "↑300 ↓5 ↻600/60.0%", "in 300 out 5 cache 600/60.0%"},
		{"zero input", Footer{Usage: core.Usage{Cached: int64Pointer(0), CacheWrite: int64Pointer(0), Uncached: int64Pointer(0)}, Cost: floatPointer(0), Window: 272_000}, "↑0 ↓0 ↻0", "in 0 out 0 cache 0"},
		{"unknown counters", Footer{Usage: core.Usage{InputUnknown: true, OutputUnknown: true}, Window: 272_000, Last: &core.Usage{InputUnknown: true}}, "", ""},
		{"missing window", Footer{Usage: full, Cost: floatPointer(1), Last: last}, "↑178k ↓15k ↻3.0M/94.0%", "in 178k out 15k cache 3.0M/94.0%"},
		{"over the window", Footer{Usage: full, Cost: floatPointer(1), Window: 50_000, Last: last}, "↑178k ↓15k ↻3.0M/94.0% ●174.6%/50k", "in 178k out 15k cache 3.0M/94.0% ctx 174.6%/50k"},
		{"empty window", Footer{Usage: full, Cost: floatPointer(1), Window: 272_000, Last: &core.Usage{}}, "↑178k ↓15k ↻3.0M/94.0% ○0.0%/272k", "in 178k out 15k cache 3.0M/94.0% ctx 0.0%/272k"},
	} {
		if got := testCase.footer.Line(true); got != testCase.unicode {
			t.Errorf("%s: %q, want %q", testCase.name, got, testCase.unicode)
		}
		if got := testCase.footer.Line(false); got != testCase.want {
			t.Errorf("%s ascii: %q, want %q", testCase.name, got, testCase.want)
		}
	}
}

// TestModelLabel protects the short model name of the completion line: the vendor's prefix goes and the family name comes first only behind the vendor's own provider, a release date is not taken for a version, and an effort left to the provider is not shown.
func TestModelLabel(t *testing.T) {
	for _, testCase := range []struct{ model, effort, want string }{
		{"chatgpt/gpt-6.3-astra", "medium", "chatgpt/astra-6.3/medium"},
		{"openai/gpt-6-sol", "", "openai/sol-6"},
		{"openai/gpt-6", "low", "openai/gpt-6/low"},
		{"anthropic/claude-opus-5-6", "high", "anthropic/opus-5.6/high"},
		{"anthropic/claude-opus-5", "high", "anthropic/opus-5/high"},
		{"anthropic/claude-opus-5-20260101", "high", "anthropic/claude-opus-5-20260101/high"},
		{"gemini/gemini-4-carbon", "low", "gemini/gemini-4-carbon/low"},
		{"openrouter/openai/gpt-6-sol", "high", "openrouter/openai/gpt-6-sol/high"},
		{"local/gpt-6-sol", "", "local/gpt-6-sol"},
	} {
		if got := modelLabel(testCase.model, testCase.effort); got != testCase.want {
			t.Errorf("%s %s: %q, want %q", testCase.model, testCase.effort, got, testCase.want)
		}
	}
}

// TestFooterList protects the verbose footer: every value has a labeled line, unknown counters read "unknown", and a subscription lists an API-equivalent cost or none.
func TestFooterList(t *testing.T) {
	int64Pointer := func(value int64) *int64 { return &value }
	cost := 0.8104
	full := Footer{Usage: core.Usage{Input: 3_190_000, Output: 15_000, Cached: int64Pointer(3_000_000), CacheWrite: int64Pointer(12_000), Uncached: int64Pointer(178_000)}, Cost: &cost, Window: 272_000, Last: &core.Usage{Input: 80_000, Output: 7_312}}
	want := "Input tokens: 178k|Output tokens: 15k|Cached tokens: 3.0M|Cache hit rate: 94.0%|Cache write tokens: 12k|Billed tokens: 205k|Estimated cost: $0.810|Context: 32.1% of 272k"
	if got := strings.Join(full.List(), "|"); got != want {
		t.Errorf("%q", got)
	}
	unknown := Footer{Usage: core.Usage{InputUnknown: true, OutputUnknown: true}}
	want = "Input tokens: unknown|Output tokens: unknown|Cached tokens: unknown|Cache hit rate: unknown|Cache write tokens: unknown|Billed tokens: unknown|Estimated cost: unknown|Context: unknown"
	if got := strings.Join(unknown.List(), "|"); got != want {
		t.Errorf("%q", got)
	}
	unknown.Subscription = true
	if got := strings.Join(unknown.List(), "|"); strings.Contains(got, "cost") {
		t.Errorf("subscription without an API price lists a cost: %q", got)
	}
	full.Subscription, full.Equivalent, full.Plan = true, &cost, "ChatGPT plan"
	want = "Input tokens: 178k|Output tokens: 15k|Cached tokens: 3.0M|Cache hit rate: 94.0%|Cache write tokens: 12k|Billed tokens: 205k|Paid by: ChatGPT plan|API-equivalent cost: ~$0.810|Context: 32.1% of 272k"
	if got := strings.Join(full.List(), "|"); got != want {
		t.Errorf("%q", got)
	}
}

// TestUTF8Locale protects the POSIX precedence of locale variables: the first one that is set decides, even when a later one would say otherwise.
func TestUTF8Locale(t *testing.T) {
	for _, testCase := range []struct {
		all, ctype, lang string
		want             bool
	}{
		{"", "", "", false},
		{"", "", "en_US.UTF-8", true},
		{"", "", "nl_NL.utf8", true},
		{"C", "", "en_US.UTF-8", false},
		{"", "UTF-8", "C", true},
		{"", "en_US.ISO8859-1", "en_US.UTF-8", false},
	} {
		environment := map[string]string{"LC_ALL": testCase.all, "LC_CTYPE": testCase.ctype, "LANG": testCase.lang}
		if got := utf8Locale(func(name string) string { return environment[name] }); got != testCase.want {
			t.Errorf("%+v: %v", testCase, got)
		}
	}
}

// TestFooterCellsMatchTheLine protects the table view: cells show exactly what Line printed for the same run and its cost, with "unknown" in place of the values that are missing.
func TestFooterCellsMatchTheLine(t *testing.T) {
	cached, written := int64(3_000_000), int64(40_000)
	cost := 0.81
	footer := Footer{Usage: core.Usage{Input: 3_218_000, Output: 15_000, Cached: &cached, CacheWrite: &written}, Cost: &cost}
	cells := footer.Cells()
	if line := footer.Line(true); line != "↑178k ↓15k ↻3.0M/93.2%" {
		t.Fatal(line)
	}
	if cells != (FooterCells{Input: "178k", Output: "15k", Cache: "3.0M/93.2%", Cost: "$0.810"}) {
		t.Fatalf("%+v", cells)
	}
	equivalent := 0.0004
	subscription := Footer{Usage: core.ReportedUsage(nil, nil), Subscription: true, Equivalent: &equivalent}
	if got := subscription.Cells(); got != (FooterCells{Input: "unknown", Output: "unknown", Cache: "unknown", Cost: "~<$0.001"}) {
		t.Fatalf("%+v", got)
	}
	if got := (Footer{Usage: core.Usage{Input: 10, Output: 2}}).Cells(); got.Cost != "unknown" || got.Input != "10" || got.Cache != "unknown" {
		t.Fatalf("an unknown cost reads unknown: %+v", got)
	}
	for duration, want := range map[time.Duration]string{400 * time.Millisecond: "0s", 4440 * time.Millisecond: "4s", 59400 * time.Millisecond: "59s", 59600 * time.Millisecond: "1m 0s", 123 * time.Second: "2m 3s", 63 * time.Minute: "63m 0s"} {
		if got := Elapsed(duration); got != want {
			t.Errorf("%v reads %q, want %q", duration, got, want)
		}
	}
}
