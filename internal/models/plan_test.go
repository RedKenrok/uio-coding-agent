package models

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestPlanOutputCeiling protects the output token ceiling of a plan: the configured limit bounds it, the model's own output limit caps it, an unknown model gets the conservative fallback, and the subscription endpoint always reserves its full ceiling.
func TestPlanOutputCeiling(t *testing.T) {
	for _, test := range []struct {
		name, model string
		limit, want int
		protocol    core.Protocol
	}{
		{name: "default", model: "openai/gpt-6-sol", want: 32768, protocol: core.ProtocolResponses},
		{name: "configured lower than capability", model: "openai/gpt-6-sol", limit: 1000, want: 1000, protocol: core.ProtocolResponses},
		{name: "configured higher than capability", model: "openai/gpt-6-sol", limit: 500000, want: 128000, protocol: core.ProtocolResponses},
		{name: "unknown capability", model: "openai/unlisted", limit: 8192, want: 4096, protocol: core.ProtocolResponses},
		{name: "codex", model: "chatgpt/gpt-6-sol", limit: 1000, want: 128000, protocol: core.ProtocolResponses},
		{name: "fake", model: FakeModel, limit: 1234, want: 1234, protocol: core.ProtocolChat},
	} {
		t.Run(test.name, func(t *testing.T) {
			catalog := embeddedCatalog(t)
			if test.limit != 0 {
				catalog.Limits.MaxOutput = test.limit
			}
			plan, err := catalog.Plan(test.model, "")
			if err != nil {
				t.Fatal(err)
			}
			if plan.Model != test.model || plan.Protocol != test.protocol || plan.MaxOutput != test.want {
				t.Fatalf("plan %+v, want model %s protocol %s ceiling %d", plan, test.model, test.protocol, test.want)
			}
		})
	}
}

// TestPlanWindowCaps protects the window a run uses: limits.max_context_tokens caps every model, and a record with long_context_cap also stops at its long-context threshold, unless the record turns the cap off.
func TestPlanWindowCaps(t *testing.T) {
	for _, test := range []struct {
		name, model string
		limit       int64
		uncapped    bool
		want        int64
	}{
		{name: "default limit below the gpt tier", model: "openai/gpt-6-sol", limit: 272000, want: 272000},
		{name: "raised limit on a model without the cap", model: "openai/gpt-6-sol", limit: 2000000, want: 1050000},
		{name: "haiku stops at its tier", model: "anthropic/claude-haiku-5-5", limit: 272000, want: 100000},
		{name: "a lower limit still wins", model: "anthropic/claude-haiku-5-5", limit: 65536, want: 65536},
		{name: "the cap turned off", model: "anthropic/claude-haiku-5-5", limit: 272000, uncapped: true, want: 272000},
	} {
		t.Run(test.name, func(t *testing.T) {
			catalog := embeddedCatalog(t)
			catalog.Limits.MaxContext = test.limit
			if test.uncapped {
				record := catalog.Models[test.model]
				record.LongContextCap = false
				catalog.Models[test.model] = record
			}
			plan, err := catalog.Plan(test.model, "")
			if err != nil {
				t.Fatal(err)
			}
			if plan.Capability.Context != test.want {
				t.Fatalf("window %d, want %d", plan.Capability.Context, test.want)
			}
		})
	}
}

// TestPlanCachePolicy protects the cache lifetime rules of a plan: endpoints without cache breakpoints refuse a lifetime, a one-hour lifetime keeps its own write price or drops the five-minute one, and planning never edits the catalog record.
func TestPlanCachePolicy(t *testing.T) {
	catalog := embeddedCatalog(t)
	catalog.Cache.TTL = "1h"
	if _, err := catalog.Plan("openai/gpt-6-sol", ""); !errors.Is(err, ErrCacheTTL) {
		t.Fatalf("endpoint without cache breakpoints accepted a TTL: %v", err)
	}
	if _, err := catalog.Plan(FakeModel, ""); !errors.Is(err, ErrCacheTTL) {
		t.Fatalf("fake model accepted a TTL: %v", err)
	}
	plan, err := catalog.Plan("anthropic/claude-sonnet-5-5", "")
	if err != nil || plan.Capability.CacheWritePrice == nil {
		t.Fatalf("priced 1h schedule lost its write price: %+v %v", plan, err)
	}
	record := catalog.Models["anthropic/claude-sonnet-5-5"]
	record.CacheWrite1hPrice = nil
	catalog.Models["anthropic/claude-sonnet-5-5"] = record
	plan, err = catalog.Plan("anthropic/claude-sonnet-5-5", "")
	if err != nil || plan.Capability.CacheWritePrice != nil {
		t.Fatalf("unpriced 1h schedule kept the 5m write price: %+v %v", plan, err)
	}
	if catalog.Models["anthropic/claude-sonnet-5-5"].CacheWritePrice == nil {
		t.Fatal("planning changed the catalog record")
	}
}

// TestAPIEquivalent protects the lookup of the per-token price record behind a subscription model, including local overrides of that record and the cases that must report no equivalent.
func TestAPIEquivalent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	settings := `[models."openai/gpt-6.1-sol"]
input_price = 3
[models."openai/local-unpriced"]
context_window = 1000
max_output_tokens = 100
`
	if err := os.WriteFile(path, []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	catalog, err := loadPaths(path, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, model string
		ok          bool
		input       float64
	}{
		{name: "embedded API record", model: "chatgpt/gpt-6-sol", ok: true, input: 2},
		{name: "local override of the API record", model: "chatgpt/gpt-6.1-sol", ok: true, input: 3},
		{name: "no API record", model: "chatgpt/absent", ok: false},
		{name: "API record without prices", model: "chatgpt/local-unpriced", ok: false},
		// An API model already has its own prices, so it has no equivalent to borrow.
		{name: "not a subscription model", model: "openai/gpt-6-sol", ok: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			record, ok, err := catalog.APIEquivalent(test.model)
			if err != nil || ok != test.ok {
				t.Fatalf("ok %v err %v, want ok %v", ok, err, test.ok)
			}
			if ok && *record.InputPrice != test.input {
				t.Fatalf("input price %v, want %v", *record.InputPrice, test.input)
			}
		})
	}
}
