package core

import (
	"encoding/json"
	"maps"
)

// ReportedUsage builds a Usage from the counters a provider reported. It preserves the distinction between a reported zero and an absent counter.
func ReportedUsage(input, output *int64) Usage {
	usage := Usage{InputUnknown: input == nil, OutputUnknown: output == nil}
	if input != nil {
		usage.Input = *input
	}
	if output != nil {
		usage.Output = *output
	}
	return usage
}

// Known reports whether both the input and the output counters were reported.
func (usage Usage) Known() bool { return !usage.InputUnknown && !usage.OutputUnknown }

// MarshalJSON writes nullable wire counters, which make uncertainty visible in events and aggregate JSON.
func (usage Usage) MarshalJSON() ([]byte, error) {
	type wire struct {
		Input        *int64 `json:"input_tokens"`
		Output       *int64 `json:"output_tokens"`
		Cached       *int64 `json:"cache_read_tokens"`
		CacheWrite   *int64 `json:"cache_write_tokens"`
		CacheWrite5m *int64 `json:"cache_write_5m_tokens"`
		CacheWrite1h *int64 `json:"cache_write_1h_tokens"`
		Uncached     *int64 `json:"uncached_input_tokens"`
		// Most providers do not report reasoning separately, so the field is left out instead of adding a null to every usage object.
		Reasoning *int64 `json:"reasoning_tokens,omitempty"`
	}
	encoded := wire{Cached: usage.Cached, CacheWrite: usage.CacheWrite, CacheWrite5m: usage.CacheWrite5m, CacheWrite1h: usage.CacheWrite1h, Uncached: usage.Uncached, Reasoning: usage.Reasoning}
	if !usage.InputUnknown {
		encoded.Input = &usage.Input
	}
	if !usage.OutputUnknown {
		encoded.Output = &usage.Output
	}
	return json.Marshal(encoded)
}

// UnmarshalJSON reads the wire form of MarshalJSON, where a null counter means the provider did not report it.
func (usage *Usage) UnmarshalJSON(data []byte) error {
	var wire struct {
		Input        *int64 `json:"input_tokens"`
		Output       *int64 `json:"output_tokens"`
		Cached       *int64 `json:"cache_read_tokens"`
		CacheWrite   *int64 `json:"cache_write_tokens"`
		CacheWrite5m *int64 `json:"cache_write_5m_tokens"`
		CacheWrite1h *int64 `json:"cache_write_1h_tokens"`
		Uncached     *int64 `json:"uncached_input_tokens"`
		Reasoning    *int64 `json:"reasoning_tokens"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*usage = ReportedUsage(wire.Input, wire.Output)
	usage.Cached, usage.CacheWrite, usage.Uncached = wire.Cached, wire.CacheWrite, wire.Uncached
	usage.CacheWrite5m, usage.CacheWrite1h, usage.Reasoning = wire.CacheWrite5m, wire.CacheWrite1h, wire.Reasoning
	return nil
}

// UsageReport is the usage object of every JSON result that reports tokens: the counters of core.Usage, the billed tokens the token limits count, and two prices. Cost covers the requests billed per token and Equivalent the requests of a subscription priced at the public API prices; each is 0 without such requests. Each member sums the requests that reported it, so one local or unpriced request does not hide what the others cost. Missing counts the requests that lacked each member, and a member that no request reported is nil. Every member is always written, as null when it is unknown, so a script never has to tell a missing member from an unknown one.
type UsageReport struct {
	Usage Usage
	// Billed sums each request's input minus its cache reads plus its output, the way the token limits count, so a request whose cache read is unknown still adds what the limit charged it.
	Billed     *int64
	Cost       *float64
	Equivalent *float64
	// Missing maps the JSON name of a member to the number of requests that did not report it. A total is complete when its name is absent.
	Missing map[string]int
	// requests, paidRequests and subscriptionRequests count the requests added to each denominator, so a member that every matching request lacked can be told from a partial sum.
	requests             int
	paidRequests         int
	subscriptionRequests int
}

// NewUsageReport starts the totals of a set of requests at zero, so an empty set reports zero tokens and zero cost rather than unknown ones.
func NewUsageReport() UsageReport {
	zero := func() *int64 { return new(int64) }
	return UsageReport{Usage: Usage{Cached: zero(), CacheWrite: zero(), CacheWrite5m: zero(), CacheWrite1h: zero(), Uncached: zero(), Reasoning: zero()}, Billed: zero(), Cost: new(float64), Equivalent: new(float64)}
}

// Add counts one request. subscription tells which of the two prices the request adds to: a subscription is not billed per token, so its missing price leaves Cost complete, and a request billed per token never makes Equivalent partial.
func (report *UsageReport) Add(usage Usage, cost, equivalent *float64, subscription bool) {
	report.requests++
	total := &report.Usage
	if usage.InputUnknown {
		report.miss("input_tokens")
	} else {
		total.Input += usage.Input
	}
	if usage.OutputUnknown {
		report.miss("output_tokens")
	} else {
		total.Output += usage.Output
	}
	total.InputUnknown = report.Missing["input_tokens"] == report.requests
	total.OutputUnknown = report.Missing["output_tokens"] == report.requests
	total.Cached = report.addKnown("cache_read_tokens", total.Cached, usage.Cached)
	total.CacheWrite = report.addKnown("cache_write_tokens", total.CacheWrite, usage.CacheWrite)
	total.CacheWrite5m = report.addKnown("cache_write_5m_tokens", total.CacheWrite5m, usage.CacheWrite5m)
	total.CacheWrite1h = report.addKnown("cache_write_1h_tokens", total.CacheWrite1h, usage.CacheWrite1h)
	total.Uncached = report.addKnown("uncached_input_tokens", total.Uncached, usage.Uncached)
	total.Reasoning = report.addKnown("reasoning_tokens", total.Reasoning, usage.Reasoning)
	var billed *int64
	if usage.Known() {
		count := usage.Billed()
		billed = &count
	}
	report.Billed = report.addKnown("billed_tokens", report.Billed, billed)
	if subscription {
		report.subscriptionRequests++
		report.Equivalent = addKnown(report, "api_equivalent_cost_usd", report.Equivalent, equivalent, report.subscriptionRequests)
	} else {
		report.paidRequests++
		report.Cost = addKnown(report, "estimated_cost_usd", report.Cost, cost, report.paidRequests)
	}
}

// miss counts one request that did not report the member name.
func (report *UsageReport) miss(name string) {
	if report.Missing == nil {
		report.Missing = map[string]int{}
	}
	report.Missing[name]++
}

// addKnown adds an optional token counter to a total; see the generic addKnown.
func (report *UsageReport) addKnown(name string, total, value *int64) *int64 {
	return addKnown(report, name, total, value, report.requests)
}

// addKnown adds value to the total of member name. A missing value is counted in Missing and leaves the sum of the other requests, and a total that no matching request out of count has reported yet is nil. A nil total starts again from zero at the first reported value.
func addKnown[Number int64 | float64](report *UsageReport, name string, total, value *Number, count int) *Number {
	if value == nil {
		report.miss(name)
		if report.Missing[name] == count {
			return nil
		}
		return total
	}
	var sum Number
	if total != nil {
		sum = *total
	}
	sum += *value
	return &sum
}

// Unpriced counts the requests whose price is unknown, of the price that Cost or Equivalent sums.
func (report UsageReport) Unpriced(subscription bool) int {
	if subscription {
		return report.Missing["api_equivalent_cost_usd"]
	}
	return report.Missing["estimated_cost_usd"]
}

// MarshalJSON writes the usage object with every member present.
func (report UsageReport) MarshalJSON() ([]byte, error) {
	usage := report.Usage
	wire := struct {
		Input        *int64   `json:"input_tokens"`
		Output       *int64   `json:"output_tokens"`
		Cached       *int64   `json:"cache_read_tokens"`
		CacheWrite   *int64   `json:"cache_write_tokens"`
		CacheWrite5m *int64   `json:"cache_write_5m_tokens"`
		CacheWrite1h *int64   `json:"cache_write_1h_tokens"`
		Uncached     *int64   `json:"uncached_input_tokens"`
		Reasoning    *int64   `json:"reasoning_tokens"`
		Billed       *int64   `json:"billed_tokens"`
		Cost         *float64 `json:"estimated_cost_usd"`
		Equivalent   *float64 `json:"api_equivalent_cost_usd"`
		// Unreported tells a complete total from a partial one: it is empty when every request reported every member.
		Unreported map[string]int `json:"unreported_requests"`
	}{Cached: usage.Cached, CacheWrite: usage.CacheWrite, CacheWrite5m: usage.CacheWrite5m, CacheWrite1h: usage.CacheWrite1h, Uncached: usage.Uncached, Reasoning: usage.Reasoning, Billed: report.Billed, Cost: report.Cost, Equivalent: report.Equivalent, Unreported: map[string]int{}}
	maps.Copy(wire.Unreported, report.Missing)
	if !usage.InputUnknown {
		wire.Input = &usage.Input
	} else {
		// A cache read is part of the input, so an unknown input leaves it unknown too.
		wire.Cached = nil
	}
	if !usage.OutputUnknown {
		wire.Output = &usage.Output
	}
	return json.Marshal(wire)
}

// AddCounter adds the optional counter of entry index to a running total. A counter missing from any entry keeps the total unknown rather than inventing zero.
func AddCounter(total, value *int64, index int) *int64 {
	if value == nil || index > 0 && total == nil {
		return nil
	}
	sum := *value
	if total != nil {
		sum += *total
	}
	return &sum
}

// CachePolicy is what a provider documents about its prompt cache for one model. Zero means the value is unknown, which turns a miss it could explain into MissUnknown.
type CachePolicy struct {
	// MinTokens is the shortest prefix the provider caches.
	MinTokens int64
	// LifetimeMS is how long an unused prefix stays cached, measured from the start of the last request that wrote or read it.
	LifetimeMS int64
}

// Reasons a request read less of its input from the prompt cache than it could have.
const (
	// MissFirst marks the first request of a conversation or epoch: no earlier request sent the same prefix, so there was nothing to read.
	MissFirst = "first"
	// MissRebuilt marks the first request of an epoch that replaced its predecessor after a replay contract change; the rebuild cause names the change.
	MissRebuilt = "rebuilt"
	// MissBelowMinimum marks a shared prefix shorter than the provider caches.
	MissBelowMinimum = "below_minimum"
	// MissExpired marks a request sent after the cache lifetime of the shared prefix.
	MissExpired = "expired"
	// MissSchema marks a request whose structured output field differs from every earlier request it could read from: the provider caches the field as part of the prefix, so a run with another --schema reads none of the history.
	MissSchema = "schema"
	// MissUnexplained marks a miss none of the other reasons covers, such as provider routing or eviction.
	MissUnexplained = "unexplained"
	// MissUnknown marks a request whose counters or cache policy are not known well enough to tell a hit from a miss or to name the cause.
	MissUnknown = "unknown"
)

// Causes of a rebuilt epoch, recorded with the projection reset that started it. A compacted epoch starts at its context_compacted event instead.
const (
	RebuildCompacted         = "compacted"
	RebuildRejectedReasoning = "rejected_reasoning"
	// RebuildRejectedCheckpoint follows a provider's rejection of its own compaction when a request replayed it; the rebuilt epoch starts with uio's text summary instead.
	RebuildRejectedCheckpoint = "rejected_checkpoint"
	RebuildProvider           = "provider"
	RebuildModel              = "model"
	RebuildEndpoint           = "endpoint"
	RebuildRenderer           = "renderer"
)

// PreviousRequest is the latest earlier request whose whole input is a prefix of the current one, or the last request of an epoch the current one replaced. Its reported input is the cache read the current request can expect at most.
type PreviousRequest struct {
	Usage Usage
	// GapMS is the time between the start of that request and the start of this one.
	GapMS int64
}

// MissReason explains why a request with the given usage read less from the prompt cache than it could have, or returns "" for a hit. previous is the earlier request whose input the current one repeats, or nil when there is none. rebuilt is true for the first request of an epoch that replaced another; previous is then the last request of the replaced epoch.
//
// Providers report cached tokens, not which bytes they matched, so the expected read is the previous request's input, accepted within cacheTolerance. A rebuilt epoch may render the same bytes again, so it only counts as a miss when it read less than its predecessor had cached. Without any previous request the whole input is expected, so a first request reads as a miss unless another conversation already cached almost all of it.
func MissReason(usage Usage, policy CachePolicy, previous *PreviousRequest, rebuilt bool) string {
	if usage.InputUnknown || usage.Cached == nil {
		return MissUnknown
	}
	read := *usage.Cached
	if previous == nil {
		switch {
		case read+cacheTolerance(usage.Input) >= usage.Input:
			return ""
		case rebuilt:
			return MissRebuilt
		}
		return MissFirst
	}
	if previous.Usage.InputUnknown {
		return MissUnknown
	}
	expected := previous.Usage.Input
	switch {
	case read+cacheTolerance(expected) >= expected:
		return ""
	case rebuilt:
		return MissRebuilt
	case policy.MinTokens == 0:
		return MissUnknown
	case expected < policy.MinTokens:
		return MissBelowMinimum
	case policy.LifetimeMS == 0:
		return MissUnknown
	case previous.GapMS > policy.LifetimeMS:
		return MissExpired
	}
	return MissUnexplained
}

// cacheTolerance is how far a read may fall short of the expected prefix and still count as a full hit. Providers leave a few tokens after the last cache boundary uncached, and some round reads down to 128-token blocks, so a strict comparison would report misses that cost almost nothing. The ChatGPT subscription has been seen reading one block less than the rounded-down previous input (up to 239 tokens short), so two blocks are allowed.
func cacheTolerance(expected int64) int64 {
	return max(256, expected/100)
}
