package usecase

import (
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// PrimaryChoice resolves the model and effort a conversation runs with, and those it gives new subagents. Admission and offline inspection share it so sticky defaults cannot diverge. A conversation keeps its stored choice unless a flag replaces it; loaded already holds the flags. subagents are the choices that an earlier flag made for new subagents, or nil. A subagent starts none, so it has no such choice.
func PrimaryChoice(loaded *config.Loaded, overrides config.Overrides, model, effort string, subagents *store.SubagentFlags, id string, parent *store.Parent) {
	if parent != nil {
		childChoice(loaded, overrides, model, effort, id, parent)
		return
	}
	if subagents != nil {
		if subagents.Model != nil && overrides.SubagentModel == nil {
			loaded.Subagents.Model = *subagents.Model
			loaded.Mark("subagents.model", "conversation", id)
		}
		if subagents.Effort != nil && overrides.SubagentEffort == nil {
			loaded.Subagents.Effort = *subagents.Effort
			loaded.Mark("subagents.effort", "conversation", id)
		}
	}
	configuredModel, configuredEffort := loaded.Model, loaded.Effort
	if model != "" {
		loaded.Model = model
		loaded.Effort = effort
		if overrides.Model == nil {
			loaded.Mark("model", "conversation", id)
		}
		if overrides.Effort == nil {
			loaded.Mark("effort", "conversation", id)
		}
	}
	// A flag wins over the stored choice, so the configured value (which already holds the flag) is restored.
	if overrides.Model != nil {
		loaded.Model = configuredModel
	}
	if overrides.Effort != nil {
		loaded.Effort = configuredEffort
	}
}

// childChoice applies the root run's defaults only to fresh children; follow-ups keep their admitted choices, and flags still win.
func childChoice(loaded *config.Loaded, overrides config.Overrides, savedModel, savedEffort, id string, parent *store.Parent) {
	if parent.Model == "" {
		return
	}
	loaded.Model, loaded.Effort = parent.Model, parent.Effort
	loaded.Mark("model", "root_run", parent.Run)
	loaded.Mark("effort", "root_run", parent.Run)
	if savedModel != "" {
		loaded.Model, loaded.Effort = savedModel, savedEffort
		loaded.Mark("model", "conversation", id)
		loaded.Mark("effort", "conversation", id)
	}
	if overrides.Model != nil {
		loaded.Model = *overrides.Model
		loaded.Mark("model", "flag", "--model")
	}
	if overrides.Effort != nil {
		loaded.Effort = *overrides.Effort
		loaded.Mark("effort", "flag", "--effort")
	}
}

// keptSubagents is the subagent choice that a prompt leaves for the next one: the flags of this prompt, and what earlier flags chose where it has none. It is nil when no flag ever chose one.
func keptSubagents(earlier *store.SubagentFlags, overrides config.Overrides) *store.SubagentFlags {
	kept := store.SubagentFlags{Model: overrides.SubagentModel, Effort: overrides.SubagentEffort}
	if earlier != nil {
		if kept.Model == nil {
			kept.Model = earlier.Model
		}
		if kept.Effort == nil {
			kept.Effort = earlier.Effort
		}
	}
	if kept.Model == nil && kept.Effort == nil {
		return nil
	}
	return &kept
}

// stricter reports whether limit bounds a run more than current does. Zero means no limit, for both.
func stricter(limit, current int64) bool {
	return limit > 0 && (current == 0 || current > limit)
}

// RootRestrictions keeps a child within its root run: it is quiet unless a flag of this prompt or of its first prompt asks otherwise, cannot re-enable tools, and cannot take more steps or tokens than the root allows.
func RootRestrictions(loaded *config.Loaded, parent *store.Parent) {
	if parent == nil {
		return
	}
	if origin := loaded.Origins["output.verbosity"].Kind; origin != "flag" && origin != "conversation_start" {
		loaded.Output.Verbosity = "quiet"
		loaded.Mark("output.verbosity", "derived", "child default")
	}
	if !parent.Tools {
		loaded.Tools.Enabled = false
		loaded.Mark("tools.enabled", "root_run", parent.Run)
	}
	if stricter(int64(parent.MaxSteps), int64(loaded.Limits.MaxSteps)) {
		loaded.Limits.MaxSteps = parent.MaxSteps
		loaded.Mark("limits.max_steps", "root_run", parent.Run)
	}
	if stricter(parent.Budget, loaded.Limits.TokenBudget) {
		loaded.Limits.TokenBudget = parent.Budget
		loaded.Mark("limits.max_tokens", "root_run", parent.Run)
	}
}
