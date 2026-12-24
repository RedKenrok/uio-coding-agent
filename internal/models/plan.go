package models

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// ErrCacheTTL reports a cache lifetime the selected endpoint profile cannot honor.
var ErrCacheTTL = errors.New("cache.ttl is not supported by this verified endpoint profile")

// RunPlan is the resolved model choice that runs, compaction, fork suggestions and "uio settings" all read. Deriving these values in one place keeps the output ceiling, cache lifetime and prices from drifting apart between commands.
type RunPlan struct {
	Model    string
	Provider string
	ModelID  string
	Protocol core.Protocol
	// Capability carries the prices that apply under CacheTTL.
	Capability config.Capability
	// MaxOutput is the output token ceiling for limits.max_output_tokens.
	MaxOutput int
	// WindowAssumed marks a context window that nothing states, so uio assumed it (see assumedLimits). A lower limits.max_context_tokens replaces the assumption.
	WindowAssumed bool
	CacheTTL      string
	// Subscription marks a provider billed by subscription (see Catalog.Subscription).
	Subscription bool
}

// Plan resolves model and effort against the catalog and the settings' limits.
func (catalog Catalog) Plan(model, effort string) (RunPlan, error) {
	plan := RunPlan{CacheTTL: catalog.Cache.TTL}
	var err error
	plan.Model, plan.Capability, err = catalog.Resolve(model, effort)
	if err != nil {
		return RunPlan{}, err
	}
	plan.Provider, plan.ModelID, _ = strings.Cut(plan.Model, "/")
	plan.Protocol = catalog.Providers[plan.Provider].Protocol
	plan.Subscription = catalog.Subscription(plan.Provider)
	if plan.Provider == FakeProvider {
		plan.Protocol = fakeProtocol
	}
	if plan.CacheTTL != "" && (!plan.Capability.CacheBreakpoints || !slices.Contains(config.CacheTTLs, plan.CacheTTL)) {
		return RunPlan{}, ErrCacheTTL
	}
	if plan.CacheTTL == "1h" && plan.Capability.CacheWrite1hPrice == nil {
		// The record has no TTL-specific schedule, so a longer write cannot be repriced by an assumed multiplier.
		plan.Capability.CacheWritePrice = nil
	}
	plan.WindowAssumed = catalog.assumesWindow(plan.Model)
	if catalog.Limits.MaxContext > 0 && catalog.Limits.MaxContext < plan.Capability.Context {
		// Everything that sizes a request reads the capped window, so compaction, the transport's overflow check and the context fill all agree on it.
		plan.Capability.Context = catalog.Limits.MaxContext
		plan.WindowAssumed = false
	}
	if plan.Capability.LongContextCap && plan.Capability.LongContextThreshold > 0 && plan.Capability.LongContextThreshold < plan.Capability.Context {
		// The window holds input and output, so capping it at the threshold keeps every request's input within the standard price tier.
		plan.Capability.Context = plan.Capability.LongContextThreshold
	}
	plan.MaxOutput = plan.OutputCeiling(catalog.Limits.MaxOutput)
	return plan, nil
}

// Subscription reports whether provider is used through a subscription, which is not billed per token, so reports price its requests at their API equivalent instead.
func (catalog Catalog) Subscription(provider string) bool {
	return catalog.Providers[provider].Auth == config.AuthChatGPT
}

// APIEquivalent returns the price record of the API model that a subscription model is sold as, for example openai/gpt-6-sol for chatgpt/gpt-6-sol. It goes through the same record lookup as any model, so local [models] tables and a redirected API endpoint apply. It reports false when the model is not a subscription model or the API record is missing or has no input and output prices.
func (catalog Catalog) APIEquivalent(model string) (config.Capability, bool, error) {
	provider, id, _ := strings.Cut(model, "/")
	apiProvider := catalog.Providers[provider].APIEquivalent
	if apiProvider == "" || id == "" {
		return config.Capability{}, false, nil
	}
	record, _, ok, err := catalog.record(apiProvider + "/" + id)
	if err != nil || !ok || record.InputPrice == nil || record.OutputPrice == nil {
		return config.Capability{}, false, err
	}
	return record, true, nil
}

// Estimate prices one request's usage with the plan's prices, which already reflect the requested cache lifetime. A cost the provider reported replaces the estimate, because it is what the request was billed.
func (plan RunPlan) Estimate(usage core.Usage) *float64 {
	if usage.ReportedCostUSD != nil {
		return usage.ReportedCostUSD
	}
	return Estimate(plan.Capability, usage)
}

// OutputCeiling bounds output tokens by limit and by what the model can produce.
func (plan RunPlan) OutputCeiling(limit int) int {
	if plan.Subscription {
		// The subscription endpoint controls output length and ignores client bounds, so budgets must reserve its full ceiling rather than the smaller configured one.
		return plan.Capability.Output
	}
	return min(limit, plan.Capability.Output)
}

// CachePolicy is the prompt cache the run's requests can rely on. A requested cache.ttl is the lifetime the provider was asked for, so it replaces the record's default.
func (plan RunPlan) CachePolicy() core.CachePolicy {
	var policy core.CachePolicy
	if plan.Capability.CacheMinTokens != nil {
		policy.MinTokens = *plan.Capability.CacheMinTokens
	}
	if plan.Capability.CacheLifetime != nil {
		policy.LifetimeMS = *plan.Capability.CacheLifetime * 1000
	}
	switch plan.CacheTTL {
	case "5m":
		policy.LifetimeMS = 5 * 60 * 1000
	case "1h":
		policy.LifetimeMS = 60 * 60 * 1000
	}
	return policy
}

// ReplayFingerprint identifies the endpoint and record details that replayed request bytes depend on: the endpoint's address, protocol and kind, its replay fields and wire field names, and the record's thinking mode, tool choice, effort map and tool support. A run whose fingerprint differs from its conversation's current epoch starts a new projection epoch, while a change of limits or prices keeps the epoch.
func (catalog Catalog) ReplayFingerprint(model string, record config.Capability) string {
	provider, _, _ := strings.Cut(model, "/")
	endpoint := catalog.Providers[provider]
	identity, _ := json.Marshal(struct{ Protocol, URL, Kind string }{string(endpoint.Protocol), strings.TrimRight(endpoint.URL, "/"), config.ProfileKind(provider, endpoint)})
	identityHash := sha256.Sum256(identity)
	fields := append([]string(nil), endpoint.ReplayFields...)
	sort.Strings(fields)
	// Whether requests declare tools or read images and PDFs decides how earlier tool activity and media are replayed, so a profile that gains or loses them needs a rebuilt epoch.
	semantic, _ := json.Marshal(struct {
		Identity                                       string
		Replay                                         []string
		Thinking, ToolChoice, OutputField, EffortField string
		EffortMap                                      map[string]string
		ToolsDeclared                                  bool
		ReadsImages, ReadsDocuments                    bool
	}{hex.EncodeToString(identityHash[:]), fields, record.Thinking, record.ToolChoice, endpoint.Chat.OutputField(), endpoint.Chat.EffortField(), record.EffortMap, DeclaresTools(record), record.ImageInput == "supported", record.PDFInput == "supported"})
	hash := sha256.Sum256(semantic)
	return hex.EncodeToString(hash[:])
}
