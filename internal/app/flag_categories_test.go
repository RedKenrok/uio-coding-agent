package app

import (
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
)

// How long a prompt flag counts. docs/configuration.md explains the categories.
const (
	countsOnce    = "one prompt only"
	keptFromStart = "sticks when it starts the conversation"
	keptUntil     = "sticks until another prompt changes it"
	noCategory    = "says nothing about how a prompt runs"
)

// promptFlagCategories gives every flag of a prompt its category. A new flag has to get one here, so nobody forgets to decide whether it sticks.
var promptFlagCategories = map[string]string{
	"--verbose": keptFromStart, "--quiet": keptFromStart, "--no-tools": keptFromStart, "--tools": keptFromStart, "--network": keptFromStart,
	"--max-steps": keptFromStart, "--max-tokens": keptFromStart, "--timeout": keptFromStart, "--set": keptFromStart,
	"--model": keptUntil, "--effort": keptUntil, "--subagent-model": keptUntil, "--subagent-effort": keptUntil,
	"--file": countsOnce, "--references": countsOnce, "--edit": countsOnce, "--edit-file": countsOnce, "--schema": countsOnce, "--output": countsOnce,
	"--json": countsOnce, "--json-stream": countsOnce, "--wait": countsOnce, "--no-stdin": countsOnce, "--dry-run": countsOnce,
	// The first three choose the conversation. --trust answers a question that uio remembers for the folder.
	"--new": noCategory, "--name": noCategory, "--conversation": noCategory, "--trust": noCategory,
}

// TestEveryPromptFlagHasACategory reads the flag table of the prompt command. Each flag needs a category, and the flags of each category must do what it says: only the second kind leaves start values, and only the third kind sets a choice.
func TestEveryPromptFlagHasACategory(t *testing.T) {
	samples := map[string]string{"--max-steps": "5", "--max-tokens": "5", "--timeout": "5", "--set": "tools.output_tokens=4000", "--output": "answer.txt", "--schema": "{}", "--file": "note.txt", "--edit-file": "note.txt", "--name": "worker", "--conversation": "abc", "--model": "fake/echo", "--effort": "low", "--subagent-model": "fake/echo", "--subagent-effort": "low"}
	accepted := findCommand(commandTable, "prompt").Flags
	for _, flag := range accepted {
		category, known := promptFlagCategories[flag]
		if !known {
			t.Errorf("%s has no category: decide whether it sticks, and add it to docs/configuration.md and uio help", flag)
			continue
		}
		arguments := []string{flag}
		if sample, takesValue := samples[flag]; takesValue {
			arguments = append(arguments, sample)
		}
		options, err := parse(append(arguments, "task"))
		if err != nil {
			t.Errorf("%s: %v", flag, err)
			continue
		}
		start, _, err := options.Overrides.StartValues()
		if err != nil || (len(start) == 1) != (category == keptFromStart) {
			t.Errorf("%s: %q, but it leaves the start values %v (%v)", flag, category, start, err)
		}
		chosen := options.Overrides.Model != nil || options.Overrides.Effort != nil || options.Overrides.SubagentModel != nil || options.Overrides.SubagentEffort != nil
		if chosen != (category == keptUntil) {
			t.Errorf("%s: %q, but it chooses a model or effort: %v", flag, category, chosen)
		}
		if category == countsOnce && !options.Overrides.Empty() {
			t.Errorf("%s changes a setting, so it needs another category: %+v", flag, options.Overrides)
		}
	}
	if len(promptFlagCategories) != len(accepted) {
		t.Errorf("%d flags have a category, but a prompt accepts %d", len(promptFlagCategories), len(accepted))
	}
}

// TestSetChoosesLikeTheFlags protects that --set of a model or effort setting reaches a prompt as the flag of the same setting would, and that retry refuses both.
func TestSetChoosesLikeTheFlags(t *testing.T) {
	options, err := parse([]string{"--set", "subagents.model=fake/echo", "--set", "model=fake/echo", "task"})
	if err != nil || options.Overrides.SubagentModel == nil || options.Overrides.Model == nil || len(options.Overrides.Set) != 0 {
		t.Fatal(options.Overrides, err)
	}
	for _, key := range []string{"model", "effort", "subagents.model", "subagents.effort"} {
		if _, err = parse([]string{"retry", "--set", key + "=low"}); err == nil {
			t.Error("retry accepts --set", key)
		}
	}
	if _, err = parse([]string{"retry", "--set", "limits.max_steps=5"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = (config.Overrides{Set: []string{"unknown.key=1"}}).StartValues(); err == nil {
		t.Fatal("an unknown key must be refused")
	}
}
