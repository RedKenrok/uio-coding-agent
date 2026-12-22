package usecase

import (
	"math"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestEquivalentPriceOnlyForSubscriptions protects the API-equivalent price a turn stores: a subscription model gets the price of the API model it is sold as, and a model billed per token gets none, because its own cost is already stored.
func TestEquivalentPriceOnlyForSubscriptions(t *testing.T) {
	dependencies, _ := testDependencies(t)
	// 100,000 uncached input tokens, below the long-context tier, cost a tenth of the API record's input price of 2 dollars per million.
	usage := core.Usage{Input: 100000, Cached: new(int64), CacheWrite: new(int64)}
	for model, want := range map[string]bool{"chatgpt/gpt-6-sol": true, "openai/gpt-6-sol": false} {
		plan, err := dependencies.Catalog.Plan(model, "")
		if err != nil {
			t.Fatal(err)
		}
		price := equivalentPrice(dependencies.Catalog, plan)
		if (price != nil) != want {
			t.Fatal(model, "has an equivalent price:", price != nil)
		}
		if price != nil {
			if amount := price(usage); amount == nil || math.Abs(*amount-0.2) > 1e-9 {
				t.Fatal(model, amount)
			}
		}
	}
}
