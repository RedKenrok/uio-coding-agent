// Command cachecost prices one conversation under several prompt cache lifetime policies, to show from which pause between prompts a longer lifetime is cheaper than the provider's default. It simulates the provider's cache instead of calling it, so it needs no key and costs nothing. The probe subcommand (probe.go) runs the live checks that test the simulation against the providers, and replays their recordings.
//
// The simulated cache follows the Anthropic cache guide: each breakpoint of a request stores the prefix up to it for its lifetime, a later request reads the longest stored prefix that is still alive, reading renews that entry and every shorter one inside it, and the tokens between the read and each later breakpoint are written at that breakpoint's price. A hit on a shorter-lived entry does not count when a longer-lived breakpoint after it misses. A breakpoint whose prefix was read from a shorter-lived entry stores nothing new, which the guide states and a live check confirmed. The OpenAI Responses cache follows the same rules with one breakpoint at the end of each request.
package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
)

// main reports a failure on standard error and exits non-zero.
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// shape is the conversation every policy is priced on: the prompts, the tool steps in each and the tokens each adds.
type shape struct {
	prompts, steps                         int
	promptTokens, stepTokens, answerTokens int64
	stepTime                               time.Duration
}

// breakpoint is a cache marker in a request: the prefix up to position is stored for lifetime. A read keeps the entry alive for at least renewal after the read; zero means the full lifetime again, as on Anthropic, while OpenAI's twelve-hour entries are only kept thirty minutes past a read.
type breakpoint struct {
	position int64
	lifetime time.Duration
	renewal  time.Duration
}

// policy places the breakpoints of a request whose new prompt starts at history and whose input ends at input.
type policy struct {
	name   string
	places func(history, input int64) []breakpoint
}

// entry is one stored prefix.
type entry struct {
	length   int64
	lifetime time.Duration
	renewal  time.Duration
	expires  time.Duration
}

// cache is the provider's prompt cache for one conversation, with time measured from the start of the conversation.
type cache struct {
	entries []entry
	now     time.Duration
}

// longLifetime is the lifetime from which a write is billed at the one-hour price.
const longLifetime = time.Hour

// longest returns the length and index of the longest live entry that is at most limit long and lives at least lifetime, or zero and -1 when there is none.
func (stored *cache) longest(limit int64, lifetime time.Duration) (int64, int) {
	read, hit := int64(0), -1
	for index, item := range stored.entries {
		if item.length <= limit && item.length > read && item.lifetime >= lifetime {
			read, hit = item.length, index
		}
	}
	return read, hit
}

// request sends one request and returns its usage: the tokens read, and those written at the short and the long lifetime.
func (stored *cache) request(input int64, breakpoints []breakpoint) core.Usage {
	alive := stored.entries[:0]
	for _, item := range stored.entries {
		if item.expires >= stored.now {
			alive = append(alive, item)
		}
	}
	stored.entries = alive
	read, hit := stored.longest(input, 0)
	for _, mark := range breakpoints {
		// The Claude guide does not count a hit on a shorter-lived entry when a longer-lived breakpoint after it misses, and a live check showed it: the read falls back to the longest entry that lives at least as long as that breakpoint, and everything after it is written again.
		if hit >= 0 && mark.position > read && stored.entries[hit].lifetime < mark.lifetime {
			read, hit = stored.longest(mark.position, mark.lifetime)
		}
	}
	if hit >= 0 {
		// A live check showed that a read also keeps the shorter entries inside the prefix it read alive, not only the entry it hit. The simulation has one conversation, so every shorter entry is such a prefix.
		for index := range stored.entries {
			if stored.entries[index].length <= read {
				stored.entries[index].expires = max(stored.entries[index].expires, stored.now+stored.entries[index].renewal)
			}
		}
	}
	var short, long int64
	covered := read
	for _, mark := range breakpoints {
		if mark.position <= covered {
			continue
		}
		if mark.lifetime >= longLifetime {
			long += mark.position - covered
		} else {
			short += mark.position - covered
		}
		renewal := mark.renewal
		if renewal == 0 {
			renewal = mark.lifetime
		}
		stored.entries = append(stored.entries, entry{length: mark.position, lifetime: mark.lifetime, renewal: renewal, expires: stored.now + mark.lifetime})
		covered = mark.position
	}
	written := short + long
	usage := core.Usage{Input: input, Cached: &read, CacheWrite: &written}
	if long > 0 || short > 0 {
		usage.CacheWrite5m, usage.CacheWrite1h = &short, &long
	}
	return usage
}

// simulate runs one conversation under one policy and returns the usage of every request in order. pauses holds the wait before each prompt, so its length is the number of prompts.
func simulate(conversation shape, start int64, pauses []time.Duration, chosen policy) []core.Usage {
	stored := cache{}
	history := start
	var usages []core.Usage
	for _, pause := range pauses {
		stored.now += pause
		input := history + conversation.promptTokens
		for step := range conversation.steps {
			if step > 0 {
				stored.now += conversation.stepTime
				input += conversation.stepTokens
			}
			usages = append(usages, stored.request(input, chosen.places(history, input)))
		}
		history = input + conversation.answerTokens
	}
	return usages
}

// price adds up the input cost of a list of requests. Output is left out, because no policy changes it. A nil result means the record cannot price the usage, such as one-hour writes without a one-hour price.
func price(record config.Capability, usages []core.Usage, subdivided bool) *float64 {
	total := 0.0
	for _, usage := range usages {
		if !subdivided {
			usage.CacheWrite5m, usage.CacheWrite1h = nil, nil
		}
		cost := models.Estimate(record, usage)
		if cost == nil {
			return nil
		}
		total += *cost
	}
	return &total
}

// repeated returns the same pause before each of count prompts.
func repeated(pause time.Duration, count int) []time.Duration {
	pauses := make([]time.Duration, count)
	for index := range pauses {
		pauses[index] = pause
	}
	return pauses
}

// endOnly is a policy with one breakpoint at the end of every request, the way uio and OpenAI's automatic caching store prefixes.
func endOnly(name string, lifetime time.Duration) policy {
	return policy{name: name, places: func(_, input int64) []breakpoint { return []breakpoint{{position: input, lifetime: lifetime}} }}
}

// policies are the lifetimes compared for a record, and the record to price them with. A record with a one-hour write price is an Anthropic-style cache with a choice of lifetimes per breakpoint. Any other is priced as the OpenAI Responses cache: its default thirty-minute lifetime against twelve hours. A twelve-hour write costs 2.5 times the input price against 1.25 times for thirty minutes, so the returned record carries twice the write price as its long write price, and a read keeps a twelve-hour entry alive only thirty minutes past the read.
func policies(record config.Capability) ([]policy, config.Capability, bool) {
	if record.CacheWrite1hPrice != nil {
		return []policy{
			endOnly("5 minutes", 5*time.Minute),
			endOnly("1 hour", time.Hour),
			{name: "1 hour before the prompt", places: func(history, input int64) []breakpoint {
				return []breakpoint{{position: history, lifetime: time.Hour}, {position: input, lifetime: 5 * time.Minute}}
			}},
		}, record, true
	}
	lifetime := 30 * time.Minute
	if record.CacheLifetime != nil {
		lifetime = time.Duration(*record.CacheLifetime) * time.Second
	}
	if record.CacheWritePrice != nil {
		long := *record.CacheWritePrice * 2
		record.CacheWrite1hPrice = &long
	}
	twelveHours := policy{name: "12 hours", places: func(_, input int64) []breakpoint {
		return []breakpoint{{position: input, lifetime: 12 * time.Hour, renewal: 30 * time.Minute}}
	}}
	return []policy{endOnly("default "+lifetime.String(), lifetime), twelveHours}, record, true
}

// numbers reads a comma-separated list of whole numbers.
func numbers(text string) ([]int64, error) {
	var values []int64
	for _, part := range strings.Split(text, ",") {
		value, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, nil
}

// run prints one Markdown table per model and history size, and a summary line per policy. The probe subcommand runs the live checks instead.
func run() error {
	if len(os.Args) > 1 && os.Args[1] == "probe" {
		return runProbe(os.Args[2:])
	}
	modelList := flag.String("models", "anthropic/claude-sonnet-5-5,openai/gpt-6.1-sol", "comma-separated models whose built-in records give the prices")
	historyList := flag.String("history", "10000,50000,150000", "comma-separated history sizes in tokens at the first priced prompt")
	pauseList := flag.String("pauses", "1,4,10,20,40,70", "comma-separated pauses before each prompt, in minutes")
	conversation := shape{}
	flag.IntVar(&conversation.prompts, "prompts", 10, "prompts in the conversation")
	flag.IntVar(&conversation.steps, "steps", 5, "requests per prompt (tool steps)")
	flag.Int64Var(&conversation.promptTokens, "prompt-tokens", 300, "tokens each new prompt adds")
	flag.Int64Var(&conversation.stepTokens, "step-tokens", 1500, "tokens each further tool step adds (call and result)")
	flag.Int64Var(&conversation.answerTokens, "answer-tokens", 500, "tokens of the final answer of each prompt")
	flag.DurationVar(&conversation.stepTime, "step-time", 15*time.Second, "time between the requests of one prompt")
	flag.Parse()
	histories, err := numbers(*historyList)
	if err != nil {
		return err
	}
	pauses, err := numbers(*pauseList)
	if err != nil {
		return err
	}
	catalog, err := models.Load(config.Loaded{Settings: config.Defaults()})
	if err != nil {
		return err
	}
	fmt.Printf("%d prompts of %d requests, %d prompt tokens, %d tokens per further step, %d answer tokens, %s between steps. Costs are input only, in dollars for the whole conversation, with the difference to the first policy.\n", conversation.prompts, conversation.steps, conversation.promptTokens, conversation.stepTokens, conversation.answerTokens, conversation.stepTime)
	for _, name := range strings.Split(*modelList, ",") {
		record, err := lookup(catalog, strings.TrimSpace(name))
		if err != nil {
			return err
		}
		compared, record, subdivided := policies(record)
		for _, start := range histories {
			header := "| Pause |"
			for _, chosen := range compared {
				header += " " + chosen.name + " |"
			}
			fmt.Printf("\n### %s, %d tokens of history\n\n%s\n| ---: |%s\n", name, start, header, strings.Repeat(" ---: |", len(compared)))
			costs := make([][]*float64, len(pauses))
			for row, minutes := range pauses {
				line := fmt.Sprintf("| %d min |", minutes)
				for column, chosen := range compared {
					cost := price(record, simulate(conversation, start, repeated(time.Duration(minutes)*time.Minute, conversation.prompts), chosen), subdivided)
					costs[row] = append(costs[row], cost)
					switch base := costs[row][0]; {
					case cost == nil:
						line += " unpriced |"
					case column == 0 || base == nil || *base == 0:
						line += fmt.Sprintf(" %.4f |", *cost)
					default:
						line += fmt.Sprintf(" %.4f (%+.0f%%) |", *cost, (*cost / *base - 1)*100)
					}
				}
				fmt.Println(line)
			}
			fmt.Println()
			for column := 1; column < len(compared); column++ {
				fmt.Printf("- %s: %s\n", compared[column].name, verdict(pauses, costs, column))
			}
		}
	}
	return nil
}

// lookup returns the record that prices a model: the probe models first, because the built-in catalog has no prices for them, then the catalog.
func lookup(catalog models.Catalog, name string) (config.Capability, error) {
	if record, ok := probeModels[name]; ok {
		return record, nil
	}
	_, record, err := catalog.Resolve(name, "")
	return record, err
}

// verdict sums up one policy against the default in the first column: the shortest pause from which it is cheaper at every longer pause, and the most it costs more at the pauses where it is not.
func verdict(pauses []int64, costs [][]*float64, column int) string {
	breakEven, extra := "", 0.0
	for row := len(pauses) - 1; row >= 0; row-- {
		base, cost := costs[row][0], costs[row][column]
		if base == nil || cost == nil {
			return "cannot be priced with this record"
		}
		if *cost < *base {
			if breakEven == "" || row < len(pauses)-1 && strings.HasPrefix(breakEven, strconv.FormatInt(pauses[row+1], 10)+" ") {
				breakEven = fmt.Sprintf("%d min", pauses[row])
			}
			continue
		}
		extra = max(extra, (*cost / *base - 1)*100)
	}
	if breakEven == "" {
		breakEven = "no measured pause"
	}
	return fmt.Sprintf("cheaper from %s; at most %.0f%% more where it is not cheaper", breakEven, extra)
}
