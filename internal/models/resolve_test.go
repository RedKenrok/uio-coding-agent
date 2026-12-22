package models

import (
	"math"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestFreeFallbackDoesNotInventEffortLevels protects the rule that free routed models, whose providers document no effort levels, accept no explicit effort.
func TestFreeFallbackDoesNotInventEffortLevels(t *testing.T) {
	catalog := embeddedCatalog(t)
	for _, model := range []string{"openrouter/qwen/qwen3.8-27b:free", "openrouter/nvidia/nemotron-3-ultra-550b-a55b:free"} {
		if _, _, err := catalog.Resolve(model, ""); err != nil {
			t.Fatal(err)
		}
		if _, _, err := catalog.Resolve(model, "medium"); err == nil {
			t.Fatal("undocumented effort admitted", model)
		}
	}
}

// TestGPT61SolEffortsAndPricing protects the effort lists of both GPT-6.1 providers, the exact cached-input price of the API record, and the absence of any price for the subscription record.
func TestGPT61SolEffortsAndPricing(t *testing.T) {
	catalog := embeddedCatalog(t)
	for _, provider := range []string{"openai", "chatgpt"} {
		model := provider + "/gpt-6.1-sol"
		for _, effort := range []string{"low", "medium", "high", "xhigh", "max"} {
			if _, _, err := catalog.Resolve(model, effort); err != nil {
				t.Fatal(model, effort, err)
			}
		}
		for _, effort := range []string{"none", "minimal"} {
			if _, _, err := catalog.Resolve(model, effort); err == nil || !strings.Contains(err.Error(), "low medium high xhigh max") {
				t.Fatal("accepted unsupported effort", model, effort, err)
			}
		}
	}
	cached := int64(80)
	zero := int64(0)
	usage := core.Usage{Input: 100, Output: 10, Cached: &cached, CacheWrite: &zero}
	price := Estimate(catalog.Models["openai/gpt-6.1-sol"], usage)
	if price == nil || math.Abs(*price-0.000148) > 1e-12 {
		t.Fatal("wrong cached-input price", price)
	}
	if price := Estimate(catalog.Models["chatgpt/gpt-6.1-sol"], usage); price != nil {
		t.Fatal("subscription usage received an API price", price)
	}
	if _, _, err := catalog.Resolve("openai/unrecorded-model", "low"); err == nil || !strings.Contains(err.Error(), "no effort capability record") {
		t.Fatal("unknown effort was guessed", err)
	}
}

// TestProviderCapabilityCostsAndEfforts protects the Anthropic effort lists and the pricing rules for cache counters, including that the OpenAI long-context tier never applies to an Anthropic record.
func TestProviderCapabilityCostsAndEfforts(t *testing.T) {
	catalog := embeddedCatalog(t)
	for _, model := range []string{"anthropic/claude-sonnet-5-5", "anthropic/claude-sonnet-5-6", "anthropic/claude-opus-5-6", "openrouter/anthropic/claude-sonnet-5.5"} {
		for _, effort := range []string{"low", "medium", "high", "xhigh", "max"} {
			if _, _, err := catalog.Resolve(model, effort); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := catalog.Resolve(model, "none"); err == nil {
			t.Fatal("none accepted")
		}
	}
	capability := catalog.Models["anthropic/claude-sonnet-5-5"]
	cached, written, uncached := int64(30), int64(20), int64(10)
	hour := int64(0)
	cost := Estimate(capability, core.Usage{Input: 60, Output: 20, Cached: &cached, CacheWrite: &written, CacheWrite5m: &written, CacheWrite1h: &hour, Uncached: &uncached})
	if cost == nil || math.Abs(*cost-0.000273) > 1e-12 {
		t.Fatal(cost)
	}
	if Estimate(capability, core.Usage{Input: 300000, Output: 10}) != nil {
		t.Fatal("missing cache counters produced a precise estimate")
	}
	zero := int64(0)
	large := Estimate(capability, core.Usage{Input: 300000, Output: 10, Cached: &zero, CacheWrite: &zero})
	if large == nil || math.Abs(*large-0.6001) > 1e-12 {
		t.Fatal("OpenAI long-context tier applied to Anthropic", large)
	}
}
