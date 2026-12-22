package usecase

import (
	"context"
	"fmt"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// effectiveDensity returns the model's tokenizer density, using the learned prompt-token-to-byte ratio from earlier requests when the model has no known tokenizer.
func effectiveDensity(conversationStore *store.Store, model, tokenizer string) core.Density {
	if tokenizer == "" && conversationStore != nil && model != "" {
		if learned, ok, err := conversationStore.LearnedDensity(context.Background(), model); err == nil && ok {
			return learned
		}
	}
	return core.DensityFor(tokenizer)
}

// newLoop builds the agent loop of a run from what admission decided and the model's plan, so a prompt, a compaction and recovery all start from the same loop. Recovery only finalizes a run that died, so it passes a zero admission and plan, which leave the limits and prices unset.
func newLoop(dependencies Dependencies, tool core.Tool, admission core.Admission, catalog models.Catalog, plan models.RunPlan) core.Loop {
	loop := core.Loop{Store: dependencies.Store, Pause: dependencies.at, Tool: tool, Interrupted: interrupted}
	if plan.Model == "" {
		return loop
	}
	loop.Density = effectiveDensity(dependencies.Store, plan.Model, plan.Capability.Tokenizer)
	loop.LearnDensity = plan.Capability.Tokenizer == ""
	loop.Limits = core.LoopLimits{MaxSteps: admission.MaxSteps, TokenLimit: admission.TokenLimit, MaxOutput: int64(plan.MaxOutput), MaxCommands: catalog.Tools.MaxParallel}
	if dependencies.Presentation != nil && !catalog.Quiet() {
		loop.OutputLowered = func(requested, lowered int64) {
			_ = dependencies.Presentation.Line(output.Metadata, fmt.Sprintf("uio: lowered output ceiling from %d to %d tokens to fit the remaining token budget", requested, lowered))
		}
	}
	loop.AllowUnknownUsage = admission.AllowUnknownUsage
	loop.Cost, loop.Equivalent = plan.Estimate, equivalentPrice(catalog, plan)
	loop.EarlyResults = catalog.Tools.ParallelResults != "all"
	return loop
}
