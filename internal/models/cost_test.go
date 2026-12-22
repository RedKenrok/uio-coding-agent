package models

import (
	"math"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestMixedLifetimeCreationPrices protects exact pricing of cache writes that mix five-minute and one-hour lifetimes, and checks that every missing, inconsistent or unpriced subdivision yields no estimate instead of a guess.
func TestMixedLifetimeCreationPrices(t *testing.T) {
	input, output, read, fivePrice, hourPrice := 2.0, 10.0, 0.2, 2.5, 4.0
	capability := config.Capability{InputPrice: &input, OutputPrice: &output, CachePrice: &read, CacheWritePrice: &fivePrice, CacheWrite1hPrice: &hourPrice}
	zero, five, hour, total := int64(0), int64(100), int64(50), int64(150)
	usage := core.Usage{Input: 160, Output: 20, Cached: &zero, CacheWrite: &total, CacheWrite5m: &five, CacheWrite1h: &hour}
	cost := Estimate(capability, usage)
	if cost == nil || math.Abs(*cost-0.000670) > 1e-12 {
		t.Fatal("mixed lifetime cost", cost)
	}
	usage.CacheWrite1h = nil
	if Estimate(capability, usage) != nil {
		t.Fatal("missing lifetime counter was priced")
	}
	usage.CacheWrite1h = &five
	if Estimate(capability, usage) != nil {
		t.Fatal("inconsistent subdivisions were priced")
	}
	usage.CacheWrite1h = &hour
	capability.CacheWrite1hPrice = nil
	if Estimate(capability, usage) != nil {
		t.Fatal("unknown lifetime price was inferred")
	}
}

// TestLongContextFactorsComeFromTheRecord protects the long-context tier: above the threshold the record's factors multiply the input and output prices, and a record without factors leaves the request unpriced rather than guessing the tier.
func TestLongContextFactorsComeFromTheRecord(t *testing.T) {
	input, output, inputFactor, outputFactor := 2.0, 10.0, 2.0, 1.5
	capability := config.Capability{InputPrice: &input, OutputPrice: &output, LongContextThreshold: 1000}
	usage := core.Usage{Input: 2000, Output: 100}
	if Estimate(capability, usage) != nil {
		t.Fatal("a request above the threshold was priced without factors")
	}
	capability.LongContextInputFactor, capability.LongContextOutputFactor = &inputFactor, &outputFactor
	if cost := Estimate(capability, usage); cost == nil || math.Abs(*cost-(2000*4+100*15)/1e6) > 1e-12 {
		t.Fatal("long-context cost", cost)
	}
	usage.Input = 1000
	if cost := Estimate(capability, usage); cost == nil || math.Abs(*cost-(1000*2+100*10)/1e6) > 1e-12 {
		t.Fatal("cost at the threshold", cost)
	}
}
