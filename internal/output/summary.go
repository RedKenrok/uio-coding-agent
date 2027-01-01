package output

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// Footer is what the completion summary reports about one run: the token counters and cost of the run answering the latest message, and how full the context window is after it. It is pure data so the formatting rules can be tested without a store or terminal.
type Footer struct {
	// Model is the full PROVIDER/MODEL name, and Effort the chosen effort, empty for the provider's default.
	Model, Effort string
	// Usage and Cost cover the run's primary conversation only; subagents keep their own.
	Usage core.Usage
	Cost  *float64
	// Subscription profiles are not billed per token, so Cost is never shown for them, not even as unknown. Equivalent is what the same usage would cost at the public API prices of the same model. It takes Cost's place with a "~" so it is not mistaken for a bill, and is left out when it is nil.
	Subscription bool
	Equivalent   *float64
	// Plan names the plan that pays for a subscription run, such as "ChatGPT plan". OpenAI asks apps to show when requests use the user's plan, so the verbose list names it even when no API-equivalent estimate is known. The one-line form shows the chatgpt provider instead.
	Plan string
	// Window is the model's context window in tokens; zero means unknown.
	Window int64
	// Last is the usage of the run's last completed request, or nil when there was none.
	Last *core.Usage
	// Compactions counts how often the run compacted its history to fit the window.
	Compactions int
}

// Line is the one-line form: "↑178k ↓15k ↻3.0M/94.4% ○32.1%/272k". It leaves out the cost, which is an estimate that uio status totals for the whole conversation. Segments whose value is unknown are left out, so every segment shown is a real number. Without unicode, the icons become short words for terminals whose locale cannot show them.
func (footer Footer) Line(unicode bool) string {
	inputIcon, outputIcon, cacheIcon, contextIcon := "↑", "↓", "↻", ""
	if !unicode {
		inputIcon, outputIcon, cacheIcon, contextIcon = "in ", "out ", "cache ", "ctx "
	}
	var parts []string
	if uncached, ok := footer.uncached(); ok {
		parts = append(parts, inputIcon+compactTokens(uncached))
	}
	if !footer.Usage.OutputUnknown {
		parts = append(parts, outputIcon+compactTokens(footer.Usage.Output))
	}
	if footer.Usage.Cached != nil {
		segment := cacheIcon + compactTokens(*footer.Usage.Cached)
		if rate, ok := footer.hitRate(); ok {
			segment += "/" + rate
		}
		parts = append(parts, segment)
	}
	if fill, ok := footer.fill(); ok {
		icon := contextIcon
		if unicode {
			icon = fillIcon(fill)
		}
		parts = append(parts, icon+percent(fill)+"/"+compactTokens(footer.Window))
	}
	return strings.Join(parts, " ")
}

// List is the verbose form: one labeled line per value, with "unknown" where the provider did not report a counter, so a missing value is never mistaken for zero.
func (footer Footer) List() []string {
	known := func(isKnown bool, count int64) string {
		if !isKnown {
			return "unknown"
		}
		return compactTokens(count)
	}
	input, inputKnown := footer.uncached()
	cached, cachedKnown := int64(0), footer.Usage.Cached != nil
	if cachedKnown {
		cached = *footer.Usage.Cached
	}
	written, writtenKnown := int64(0), footer.Usage.CacheWrite != nil
	if writtenKnown {
		written = *footer.Usage.CacheWrite
	}
	rate, ok := footer.hitRate()
	if !ok {
		rate = "unknown"
	}
	lines := []string{
		"Input tokens: " + known(inputKnown, input),
		"Output tokens: " + known(!footer.Usage.OutputUnknown, footer.Usage.Output),
		"Cached tokens: " + known(cachedKnown, cached),
		"Cache hit rate: " + rate,
		"Cache write tokens: " + known(writtenKnown, written),
		// Billed tokens stay listed because --max-tokens counts them.
		"Billed tokens: " + known(footer.Usage.Known(), footer.Usage.Billed()),
	}
	if footer.Plan != "" {
		lines = append(lines, "Paid by: "+footer.Plan)
	}
	if cost, ok := footer.cost(); ok {
		label := "Estimated cost: "
		if footer.Subscription {
			label = "API-equivalent cost: "
		}
		lines = append(lines, label+cost)
	}
	context := "unknown"
	if fill, ok := footer.fill(); ok {
		context = percent(fill) + " of " + compactTokens(footer.Window)
	}
	return append(lines, "Context: "+context)
}

// uncached is the input the provider processed without its prompt cache. Normalized input already includes cache reads and writes, so it is derived from those when the provider gave no uncached counter, and without any cache counters the total input is the best known figure.
func (footer Footer) uncached() (int64, bool) {
	if footer.Usage.InputUnknown {
		return 0, false
	}
	if footer.Usage.Uncached != nil {
		return *footer.Usage.Uncached, true
	}
	if footer.Usage.Cached != nil && footer.Usage.CacheWrite != nil {
		return footer.Usage.Input - *footer.Usage.Cached - *footer.Usage.CacheWrite, true
	}
	return footer.Usage.Input, true
}

// hitRate is cache reads over all input. It is undefined without input, which happens when a run ends before any request completes.
func (footer Footer) hitRate() (string, bool) {
	if footer.Usage.Cached == nil || footer.Usage.InputUnknown || footer.Usage.Input <= 0 {
		return "", false
	}
	return percent(float64(*footer.Usage.Cached) / float64(footer.Usage.Input)), true
}

// cost formats the money value. An unknown cost reads "unknown", because leaving it out would look like the run was free. A subscription run has no per-token bill that could be mistaken for free, so without an API-equivalent estimate it has no value.
func (footer Footer) cost() (string, bool) {
	if footer.Subscription {
		if footer.Equivalent == nil {
			return "", false
		}
		return "~" + dollars(*footer.Equivalent), true
	}
	if footer.Cost == nil {
		return "unknown", true
	}
	return dollars(*footer.Cost), true
}

// dollars writes three decimals, and "<$0.001" for a positive amount that would otherwise read "$0.000" and look free.
func dollars(amount float64) string {
	if amount > 0 && amount < 0.001 {
		return "<$0.001"
	}
	return fmt.Sprintf("$%.3f", amount)
}

// fill is the share of the context window that the last request's input and output take, which the next request sends at least. It can exceed 1 when counters are estimates.
func (footer Footer) fill() (float64, bool) {
	if footer.Window <= 0 || footer.Last == nil || !footer.Last.Known() {
		return 0, false
	}
	return float64(footer.Last.Input+footer.Last.Output) / float64(footer.Window), true
}

// fillIcon rounds the fill to the nearest quarter circle. The half circle is left out and its range split at 50%, so the icon always leans toward empty or full and exactly half reads as the fuller ◕. The unrounded fill decides, so the icon never disagrees with a percentage that only rounds across a boundary.
func fillIcon(fill float64) string {
	switch {
	case fill < 0.125:
		return "○"
	case fill < 0.5:
		return "◔"
	case fill < 0.875:
		return "◕"
	}
	return "●"
}

// percent writes a share between 0 and 1 as a percentage with one decimal.
func percent(share float64) string { return fmt.Sprintf("%.1f%%", share*100) }

// compactTokens writes token counts in at most four significant characters: 950, 1.4k, 178k, 3.0M, 12M. It rounds half away from zero and picks the unit after rounding, so 999,600 reads 1.0M rather than 1000k.
func compactTokens(count int64) string {
	if count < 0 {
		return fmt.Sprint(count)
	}
	round := func(unit int64) int64 { return (count + unit/2) / unit }
	if count < 1000 {
		return fmt.Sprint(count)
	}
	if tenths := round(100); tenths < 100 {
		return fmt.Sprintf("%d.%dk", tenths/10, tenths%10)
	}
	if thousands := round(1000); thousands < 1000 {
		return fmt.Sprintf("%dk", thousands)
	}
	if tenths := round(100_000); tenths < 100 {
		return fmt.Sprintf("%d.%dM", tenths/10, tenths%10)
	}
	return fmt.Sprintf("%dM", round(1_000_000))
}

// openAIModel and claudeModel match the vendor's model names that hold a family name, such as gpt-6.3-astra and claude-opus-5-6. A version part has at most two digits, so a release date is never read as one.
var (
	openAIModel = regexp.MustCompile(`^gpt-(\d{1,2}(?:\.\d{1,2})?)-([a-z]+)$`)
	claudeModel = regexp.MustCompile(`^claude-([a-z]+)-(\d{1,2})(?:-(\d{1,2}))?$`)
)

// modelLabel is the short PROVIDER/MODEL/EFFORT form of the completion line, such as "chatgpt/astra-6.3/medium" and "anthropic/opus-5.6/high". Behind the vendor's own provider the "gpt-" or "claude-" prefix says nothing new, so the family name comes first. Any other model keeps its name, and an effort left to the provider is left out.
func modelLabel(model, effort string) string {
	provider, name, _ := strings.Cut(model, "/")
	switch provider {
	case "chatgpt", "openai":
		if parts := openAIModel.FindStringSubmatch(name); parts != nil {
			model = provider + "/" + parts[2] + "-" + parts[1]
		}
	case "anthropic":
		if parts := claudeModel.FindStringSubmatch(name); parts != nil {
			model = provider + "/" + parts[1] + "-" + parts[2]
			if parts[3] != "" {
				model += "." + parts[3]
			}
		}
	}
	if effort != "" {
		model += "/" + effort
	}
	return model
}

// Summary closes a run with one line: elapsed time, the time of day in the zone of finished, model, turns (model requests) and the footer's segments, such as "4s 18:42 chatgpt/astra-6.3/medium ↹1 ↑481 ↓5 ...". The parts that change least come first. A run that did not complete starts with its status, so an interrupted or failed run is not read as a normal one. The verbose level prints the same values as one labeled line each.
func (presentation *Presentation) Summary(level string, steps int, duration time.Duration, finished time.Time, footer Footer, status string) error {
	if level == "quiet" {
		return nil
	}
	elapsed := Elapsed(duration)
	if level == "verbose" {
		var lines []string
		if status != "completed" {
			lines = append(lines, "Status: "+status)
		}
		lines = append(lines, "Time: "+elapsed, "Finished: "+finished.Format("2006-01-02 15:04"))
		if footer.Model != "" {
			effort := footer.Effort
			if effort == "" {
				effort = "provider default"
			}
			lines = append(lines, "Model: "+footer.Model, "Effort: "+effort)
		}
		lines = append(lines, fmt.Sprintf("Turns: %d", steps))
		if footer.Compactions > 0 {
			lines = append(lines, fmt.Sprintf("Compactions: %d", footer.Compactions))
		}
		return presentation.Line(Metadata, strings.Join(append(lines, footer.List()...), "\n"))
	}
	turns := "↹"
	if !presentation.unicode {
		turns = "turns "
	}
	var parts []string
	if status != "completed" {
		parts = append(parts, status)
	}
	// The time of day tells a user who comes back later whether the provider can still have the prompt cached.
	parts = append(parts, elapsed, finished.Format("15:04"))
	if footer.Model != "" {
		parts = append(parts, modelLabel(footer.Model, footer.Effort))
	}
	parts = append(parts, fmt.Sprintf("%s%d", turns, steps))
	if line := footer.Line(presentation.unicode); line != "" {
		parts = append(parts, line)
	}
	return presentation.Line(Metadata, strings.Join(parts, " "))
}

// utf8Locale follows the POSIX lookup order for the character set: the first of LC_ALL, LC_CTYPE and LANG that is set decides. An unset locale is the C locale, which is ASCII.
func utf8Locale(getenv func(string) string) bool {
	for _, name := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if value := getenv(name); value != "" {
			value = strings.ToLower(value)
			return strings.Contains(value, "utf-8") || strings.Contains(value, "utf8")
		}
	}
	return false
}

// Elapsed writes a run's duration the way the completion summary does: rounded to whole seconds, with minutes from one minute on, such as "4s" or "2m 3s".
func Elapsed(duration time.Duration) string {
	seconds := int64(duration.Round(time.Second) / time.Second)
	if seconds < 60 {
		return fmt.Sprintf("%ds", seconds)
	}
	return fmt.Sprintf("%dm %ds", seconds/60, seconds%60)
}

// FooterCells are the footer's segments as table cells, for views that list several runs and must show the same numbers the summary printed when each run ended. A value the summary would leave out reads "unknown", because a table cell cannot simply disappear.
type FooterCells struct {
	// Input is the uncached input, the footer's ↑ segment.
	Input string
	// Output is the footer's ↓ segment.
	Output string
	// Cache is the cache read with its share of the input, the footer's ↻ segment.
	Cache string
	// Cost is the estimate, or for a subscription the "~" API-equivalent.
	Cost string
}

// Cells formats the footer's values for a table.
func (footer Footer) Cells() FooterCells {
	cells := FooterCells{Input: "unknown", Output: "unknown", Cache: "unknown", Cost: "unknown"}
	if uncached, ok := footer.uncached(); ok {
		cells.Input = compactTokens(uncached)
	}
	if !footer.Usage.OutputUnknown {
		cells.Output = compactTokens(footer.Usage.Output)
	}
	if footer.Usage.Cached != nil {
		cells.Cache = compactTokens(*footer.Usage.Cached)
		if rate, ok := footer.hitRate(); ok {
			cells.Cache += "/" + rate
		}
	}
	if cost, ok := footer.cost(); ok {
		cells.Cost = cost
	}
	return cells
}

// CompactTokens writes a token count the way the footer does, such as 1.4k or 3.0M.
func CompactTokens(count int64) string { return compactTokens(count) }
