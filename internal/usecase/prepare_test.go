package usecase

import (
	"context"
	"errors"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// TestPrepareRunChoicesAndBudgets protects what a prepared run records: a primary run takes the configured choice, limits and delegation defaults, a subagent inherits its root's choice without delegation rights, and invalid effort or cache settings are usage errors.
func TestPrepareRunChoicesAndBudgets(t *testing.T) {
	dependencies, conversation := testDependencies(t)
	dependencies.Catalog.Model = "openai/gpt-6-sol"
	dependencies.Catalog.Effort = "low"
	dependencies.Catalog.Limits.TokenBudget = 1234
	prepared, err := prepareRun(context.Background(), dependencies, config.Overrides{}, conversation, core.Run{})
	if err != nil {
		t.Fatal(err)
	}
	admission := prepared.admission
	if admission.Model != dependencies.Catalog.Model || admission.Protocol != core.ProtocolResponses || admission.Role != core.RolePrimary || admission.TokenLimit != 1234 || admission.MaxSteps != 7 || admission.SubagentModel != admission.Model || admission.SubagentEffort != "low" {
		t.Fatalf("incorrect primary defaults: %+v", admission)
	}
	dependencies.Parent = &store.Parent{Run: "root", Model: "fake/echo", Effort: ""}
	prepared, err = prepareRun(context.Background(), dependencies, config.Overrides{}, conversation, core.Run{})
	if err != nil {
		t.Fatal(err)
	}
	admission = prepared.admission
	if admission.Model != "fake/echo" || admission.Role != core.RoleSubagent || admission.RootRunID != "root" || admission.SubagentModel != "" || admission.SubagentEffort != "" || admission.SubagentTokenLimit != 0 || admission.MaxSubagents != 0 {
		t.Fatalf("child inherited delegation settings: %+v", admission)
	}
	dependencies.Parent = nil
	dependencies.Catalog.Effort = "minimal"
	var exitError *exitcode.Error
	if _, err := prepareRun(context.Background(), dependencies, config.Overrides{}, conversation, core.Run{}); !errors.As(err, &exitError) || exitError.Code != core.ExitUsage {
		t.Fatalf("invalid effort accepted: %v", err)
	}
	dependencies.Catalog.Effort = "low"
	dependencies.Catalog.Cache.TTL = "1h"
	if _, err := prepareRun(context.Background(), dependencies, config.Overrides{}, conversation, core.Run{}); !errors.As(err, &exitError) || exitError.Code != core.ExitUsage {
		t.Fatalf("unsupported cache policy accepted: %v", err)
	}
}

// TestOutputCeilingAgreesAcrossCommands protects the rule that runs, compaction, fork suggestions and "uio settings" report the same output ceiling for every model class.
func TestOutputCeilingAgreesAcrossCommands(t *testing.T) {
	for _, testCase := range []struct {
		model       string
		limit, want int
	}{
		{"openai/gpt-6-sol", 0, 32768},
		{"openai/gpt-6-sol", 1000, 1000},
		{"openai/gpt-6-sol", 500000, 128000},
		{"openai/unlisted", 8192, 4096},
		{"chatgpt/gpt-6-sol", 1000, 128000},
		{models.FakeModel, 1234, 1234},
	} {
		dependencies, conversation := testDependencies(t)
		dependencies.Catalog.Model, dependencies.Catalog.Effort = testCase.model, ""
		if testCase.limit != 0 {
			dependencies.Catalog.Limits.MaxOutput = testCase.limit
		}
		prepared, err := prepareRun(context.Background(), dependencies, config.Overrides{}, conversation, core.Run{})
		if err != nil {
			t.Fatal(testCase.model, err)
		}
		derived := prepared.catalog.Derived(prepared.plan)
		if prepared.plan.MaxOutput != testCase.want || derived["output_ceiling_tokens"] != testCase.want {
			t.Fatalf("%s with limit %d: plan %d, settings %v, want %d", testCase.model, testCase.limit, prepared.plan.MaxOutput, derived["output_ceiling_tokens"], testCase.want)
		}
	}
}

// TestEditFormatDefault protects the edit format a model is shown when its record names none: Claude models get search_replace wherever they are served, every other model gets apply_patch, and a record value always wins.
func TestEditFormatDefault(t *testing.T) {
	for _, current := range []struct {
		plan models.RunPlan
		want string
	}{
		{models.RunPlan{ModelID: "gpt-6-sol"}, "apply_patch"},
		{models.RunPlan{ModelID: "nvidia/nemotron-3-ultra"}, "apply_patch"},
		{models.RunPlan{ModelID: "claude-sonnet-5-5"}, "search_replace"},
		{models.RunPlan{ModelID: "anthropic/Claude-Haiku-5.5"}, "search_replace"},
		{models.RunPlan{ModelID: "custom", Capability: config.Capability{Tokenizer: "claude"}}, "search_replace"},
		{models.RunPlan{ModelID: "claude-sonnet-5-5", Capability: config.Capability{EditFormat: "apply_patch"}}, "apply_patch"},
		{models.RunPlan{ModelID: "gpt-6-sol", Capability: config.Capability{EditFormat: "search_replace"}}, "search_replace"},
	} {
		if got := editFormat(current.plan); got != current.want {
			t.Error(current.plan.ModelID, current.plan.Capability.EditFormat, got)
		}
	}
}
