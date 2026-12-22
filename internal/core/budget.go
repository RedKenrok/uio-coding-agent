package core

import (
	"errors"
)

// MinOutputCeiling is the smallest output ceiling a request may be lowered to when fitting a tight --max-tokens budget. Below this a model cannot reliably finish an answer or tool call, so the request is refused instead.
const MinOutputCeiling int64 = 256

// attemptBudget applies a billed-token limit to the physical attempts of one logical request. The first reserved attempts were paid for up front; any later retry must fit beside what earlier attempts of the request already billed.
type attemptBudget struct {
	limit int64
	// billed is what the run spent before this request.
	billed int64
	// reserve is the input estimate plus output ceiling of one attempt.
	reserve  int64
	reserved int
	// extra is what failed attempts of this request billed.
	extra     int64
	ambiguous bool
	// awaiting holds while the latest attempt got its response headers but has not reported usage. If the request then fails, that attempt may have billed anything.
	awaiting bool
}

// uncertain reports whether this request may have billed an amount the run cannot count: a failed attempt reported no usage, or the latest attempt never settled its usage.
func (budget *attemptBudget) uncertain() bool {
	return budget.ambiguous || budget.awaiting
}

// admit checks that the reserved attempts fit the limit before the first one is sent. A run that already billed an unknown amount cannot tell what is left, so it sends nothing.
func (budget *attemptBudget) admit() error {
	if budget.limit > 0 && budget.ambiguous {
		return &LimitError{Kind: LimitTokens, Message: "billed token accounting is unknown after a provider request"}
	}
	if budget.limit > 0 && budget.billed+budget.reserve*int64(budget.reserved) > budget.limit {
		return &LimitError{Kind: LimitTokens, Message: "estimated request exceeds run token limit"}
	}
	return nil
}

// begin refuses an unreserved retry that could exceed the limit. A failed attempt whose usage is unknown may have billed anything, so no unreserved retry may follow it.
func (budget *attemptBudget) begin(ordinal int) error {
	if budget.limit <= 0 || ordinal <= budget.reserved {
		return nil
	}
	if budget.uncertain() {
		return errors.New("physical retry refused after uncertain budgeted spending")
	}
	if budget.billed+budget.extra+budget.reserve > budget.limit {
		return &LimitError{Kind: LimitTokens, Message: "physical retry would exceed run token limit"}
	}
	return nil
}

// end counts a failed attempt's usage and prices it; a successful attempt is counted from the completed turn instead. equivalent gives the API-equivalent price of a subscription attempt and is nil for a model billed per token.
func (budget *attemptBudget) end(result *AttemptResult, cost, equivalent func(Usage) *float64) {
	budget.awaiting = result.Status == "awaiting_usage"
	if result.Status != "failed" {
		return
	}
	budget.ambiguous = budget.ambiguous || !result.Usage.Known()
	budget.extra += result.Usage.Billed()
	if cost != nil {
		result.CostUSD = cost(result.Usage)
	}
	if equivalent != nil {
		result.EquivalentUSD = equivalent(result.Usage)
	}
}
