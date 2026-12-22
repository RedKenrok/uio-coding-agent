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
			PrimaryChoice(&loaded, testCase.overrides, testCase.savedModel, testCase.savedEffort, "child", parent)
			if loaded.Model != testCase.model || loaded.Effort != testCase.effort || loaded.Origins["model"].Kind != testCase.modelOrigin || loaded.Origins["effort"].Kind != testCase.effortOrigin {
				t.Fatalf("wrong choice: %s %s %v", loaded.Model, loaded.Effort, loaded.Origins)
			}
		})
	}
}
