package models

// Derived reports the values a run would use, read from the same plan the run itself is built from, so "uio settings" cannot disagree with the run.
func (catalog Catalog) Derived(plan RunPlan) map[string]any {
	capability := plan.Capability
	_, _, recordPresent, _ := catalog.record(plan.Model)
	evidence := catalog.EvidenceFor(plan.Model)
	derived := map[string]any{
		"selected_model":        plan.Model,
		"capability_record":     recordPresent,
		"model_evidence":        evidence,
		"supported_efforts":     capability.Efforts,
		"output_ceiling_tokens": plan.MaxOutput,
		"context_window_tokens": capability.Context,
		"cache_breakpoints":     capability.CacheBreakpoints,
		"cache_ttl":             plan.CacheTTL,
		"input_price":           capability.InputPrice,
		"output_price":          capability.OutputPrice,
		"cache_read_price":      capability.CachePrice,
		"cache_write_price":     capability.CacheWritePrice,
	}
	if !recordPresent {
		derived["model_record_source"] = "assumed for the service"
	}
	if plan.CacheTTL == "1h" {
		derived["cache_write_price"] = capability.CacheWrite1hPrice
	}
	return derived
}
