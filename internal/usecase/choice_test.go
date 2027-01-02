package usecase

import (
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// TestChildChoiceDefaultsOverridesAndStickyFields protects the order in which a child's model and effort are chosen: the root run's defaults for a fresh child, the stored choice for a follow-up, and flags over both. It also checks that the recorded origin of each field matches the source that won.
func TestChildChoiceDefaultsOverridesAndStickyFields(t *testing.T) {
	text := func(value string) *string { return &value }
	for _, testCase := range []struct {
		name                                     string
		savedModel, savedEffort                  string
		overrides                                config.Overrides
		model, effort, modelOrigin, effortOrigin string
	}{
		{"new", "", "", config.Overrides{}, "openai/gpt-6.1-sol", "low", "root_run", "root_run"},
		{"override", "", "", config.Overrides{Model: text("openai/gpt-6-sol"), Effort: text("high")}, "openai/gpt-6-sol", "high", "flag", "flag"},
		{"sticky", "openai/gpt-6-sol", "high", config.Overrides{}, "openai/gpt-6-sol", "high", "conversation", "conversation"},
		{"provider default", "openai/gpt-6-sol", "high", config.Overrides{Effort: text("")}, "openai/gpt-6-sol", "", "conversation", "flag"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			loaded := config.Loaded{Settings: config.Defaults()}
			// Values a child must ignore: the environment and an invalid effort must not leak into its choice.
			loaded.Model = "unrelated/environment"
			loaded.Effort = "invalid"
			parent := &store.Parent{Run: "root", Model: "openai/gpt-6.1-sol", Effort: "low"}
			PrimaryChoice(&loaded, testCase.overrides, testCase.savedModel, testCase.savedEffort, nil, "child", parent)
			if loaded.Model != testCase.model || loaded.Effort != testCase.effort || loaded.Origins["model"].Kind != testCase.modelOrigin || loaded.Origins["effort"].Kind != testCase.effortOrigin {
				t.Fatalf("wrong choice: %s %s %v", loaded.Model, loaded.Effort, loaded.Origins)
			}
		})
	}
}

// TestRootRestrictionsHoldStartValues protects that the limits of a root run win over what a subagent started with: no tools stay off although --tools started it, and a lower step limit applies. The verbosity it started with counts as chosen, while one from a settings file does not.
func TestRootRestrictionsHoldStartValues(t *testing.T) {
	steps, tools := 30, true
	start, _, err := config.Overrides{Tools: &tools, MaxSteps: &steps, Verbosity: "verbose"}.StartValues()
	if err != nil {
		t.Fatal(err)
	}
	loaded := config.Loaded{Settings: config.Defaults()}
	if err = loaded.ResolveSettings(start, config.Overrides{}); err != nil {
		t.Fatal(err)
	}
	RootRestrictions(&loaded, &store.Parent{Run: "root", MaxSteps: 10, Budget: 1000})
	if loaded.Tools.Enabled || loaded.Limits.MaxSteps != 10 || loaded.Limits.TokenBudget != 1000 || loaded.Output.Verbosity != "verbose" || loaded.Origins["tools.enabled"].Kind != "root_run" {
		t.Fatalf("%+v %+v %+v", loaded.Tools, loaded.Limits, loaded.Output)
	}
	// A subagent without a step limit of its own gets that of the root run, and has none when the root run has none.
	for _, limit := range []int{10, 0} {
		loaded = config.Loaded{Settings: config.Defaults()}
		RootRestrictions(&loaded, &store.Parent{Run: "root", MaxSteps: limit, Budget: 1000})
		if loaded.Limits.MaxSteps != limit {
			t.Fatal(limit, loaded.Limits.MaxSteps)
		}
	}
	loaded = config.Loaded{Settings: config.Defaults()}
	loaded.Output.Verbosity = "verbose"
	RootRestrictions(&loaded, &store.Parent{Run: "root", Tools: true})
	if loaded.Output.Verbosity != "quiet" {
		t.Fatal(loaded.Output.Verbosity)
	}
}
