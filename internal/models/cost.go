package models

import (
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// Estimate prices one request's usage with the prices of the capability record, or returns nil when the usage or the prices cannot give an exact amount. It applies the published long-context tier per request, rather than to a growing run total.
func Estimate(capability config.Capability, usage core.Usage) *float64 {
	if !usage.Known() || capability.InputPrice == nil || capability.OutputPrice == nil {
		return nil
	}
	inputPrice, outputPrice := *capability.InputPrice, *capability.OutputPrice
	if usage.Cached == nil && capability.CachePrice != nil && *capability.CachePrice != inputPrice {
		return nil
	}
	if usage.CacheWrite == nil && (capability.CacheBreakpoints || capability.CacheWritePrice != nil && *capability.CacheWritePrice != inputPrice) {
		return nil
	}
	if usage.Cached != nil && *usage.Cached > 0 && capability.CachePrice == nil {
		return nil
	}
	if usage.CacheWrite != nil && *usage.CacheWrite > 0 && capability.CacheWritePrice == nil {
		return nil
	}
	cachePrice := inputPrice
	if capability.CachePrice != nil {
		cachePrice = *capability.CachePrice
	}
	writePrice := inputPrice
	if capability.CacheWritePrice != nil {
		writePrice = *capability.CacheWritePrice
	}
	inputFactor, outputFactor := 1.0, 1.0
	if capability.LongContextThreshold > 0 && usage.Input > capability.LongContextThreshold {
		if capability.LongContextInputFactor == nil || capability.LongContextOutputFactor == nil {
			return nil
		}
		inputFactor, outputFactor = *capability.LongContextInputFactor, *capability.LongContextOutputFactor
	}
	inputPrice *= inputFactor
	cachePrice *= inputFactor
	writePrice *= inputFactor
	outputPrice *= outputFactor
	cached := int64(0)
	if usage.Cached != nil {
		cached = *usage.Cached
	}
	written := int64(0)
	if usage.CacheWrite != nil {
		written = *usage.CacheWrite
	}
	writeCost := float64(written) * writePrice
	if written > 0 && (capability.CacheWrite1hPrice != nil || usage.CacheWrite5m != nil || usage.CacheWrite1h != nil) {
		// Mixed lifetimes need reported subdivisions; the requested TTL cannot prove how every prefix was billed.
		if usage.CacheWrite5m == nil || usage.CacheWrite1h == nil || *usage.CacheWrite5m < 0 || *usage.CacheWrite1h < 0 || *usage.CacheWrite1h > written || *usage.CacheWrite5m != written-*usage.CacheWrite1h {
			return nil
		}
		if *usage.CacheWrite1h > 0 && capability.CacheWrite1hPrice == nil {
			return nil
		}
		writeCost = float64(*usage.CacheWrite5m) * writePrice
		if capability.CacheWrite1hPrice != nil {
			writeCost += float64(*usage.CacheWrite1h) * *capability.CacheWrite1hPrice * inputFactor
		}
	}
	value := (float64(usage.Input-cached-written)*inputPrice + writeCost + float64(cached)*cachePrice + float64(usage.Output)*outputPrice) / 1000000
	return &value
}
