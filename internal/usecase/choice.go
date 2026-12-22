package usecase

import (
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// PrimaryChoice resolves the model and effort a conversation runs with. Admission and offline inspection share it so sticky defaults cannot diverge. A conversation keeps its stored choice unless a flag replaces it; loaded already holds the flags.
func PrimaryChoice(loaded *config.Loaded, overrides config.Overrides, model, effort, id string, parent *store.Parent) {
	if parent != nil {
		childChoice(loaded, overrides, model, effort, id, parent)
		return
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

// RootRestrictions keeps a child within its root run: it is quiet unless asked otherwise, cannot re-enable tools, and cannot take more steps or tokens than the root allows.
func RootRestrictions(loaded *config.Loaded, verbosityChosen bool, parent *store.Parent) {
	if parent == nil {
		return
	}
	if !verbosityChosen {
		loaded.Output.Verbosity = "quiet"
		loaded.Mark("output.verbosity", "derived", "child default")
	}
	if !parent.Tools {
		loaded.Tools.Enabled = false
		loaded.Mark("tools.enabled", "root_run", parent.Run)
	}
	if parent.MaxSteps > 0 && loaded.Limits.MaxSteps > parent.MaxSteps {
		loaded.Limits.MaxSteps = parent.MaxSteps
		loaded.Mark("limits.max_steps", "root_run", parent.Run)
	}
	if loaded.Limits.TokenBudget == 0 || loaded.Limits.TokenBudget > parent.Budget {
		loaded.Limits.TokenBudget = parent.Budget
		loaded.Mark("limits.max_tokens", "root_run", parent.Run)
	}
}
