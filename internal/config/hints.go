package config

import (
	"cmp"
	"slices"
	"strings"
)

// The built-in executable hints name commands worth telling the model about. Utilities every system has, such as cp or mv, are left out because naming them costs prompt tokens without changing what the model does. timeout and parallel are left out too: the Bash tool's timeout_seconds and command list do their main jobs with separate results and enforced limits, and naming the programs would steer the model past those. patch is left out because the system prompt already explains how to edit files, with git apply or apply_patch.
var (
	// RequiredHints cannot be missing: every tool call runs through bash.
	RequiredHints = []string{"bash"}
	// CoreHints are the commands the model's habits rely on and that a working system has, so a missing one is worth a doctor warning.
	CoreHints = []string{"cat", "head", "tail", "find", "grep", "sed", "awk"}
	// ProvidedHints are commands uio itself links to its own binary, first on the PATH of every run with tools, so they are named without a PATH lookup and always exist. Linking uio makes subagents run the same build as their parent. apply_patch is named but not explained; its --help explains the formats to a model that tries it. Hints leaves it out when its setting is false. The command bash_session is linked too but never named, because the model has a tool of that name; the command only catches a call through Bash.
	ProvidedHints = []string{"uio", "apply_patch"}
	// OptionalHints improve the model's work when present but are often missing, so their absence is listed without raising doctor's status. There is one tool per job (content search, file search, replacement, structural edits, JSON, processes): overlapping tools only make the model switch between them, and every name here adds to the Missing line of doctor on systems without it.
	OptionalHints = []string{"rg", "fd", "sd", "ast-grep", "jq", "pgrep"}
)

// Hint sources, from most to least important when a command is missing.
const (
	HintRequired = "required"
	HintCore     = "core"
	HintProvided = "provided"
	HintOptional = "optional"
	HintUser     = "user"
	HintProject  = "project"
)

// Hint is one command of the effective hint list with the reason it is on the list.
type Hint struct {
	Name   string
	Source string
}

// Hints is the effective hint list in alphabetical order: the built-in commands and the configured tools.executable_hints, without duplicates. A name on both lists counts as built in. The configured names are labeled with the settings file they came from, so doctor can say where to remove one.
func (loaded Loaded) Hints() []Hint {
	var hints []Hint
	add := func(source string, names []string) {
		for _, name := range names {
			if !slices.ContainsFunc(hints, func(existing Hint) bool { return existing.Name == name }) {
				hints = append(hints, Hint{Name: name, Source: source})
			}
		}
	}
	add(HintRequired, RequiredHints)
	if loaded.Tools.BuiltinHints {
		add(HintCore, CoreHints)
		provided := slices.DeleteFunc(slices.Clone(ProvidedHints), func(name string) bool {
			return name == "apply_patch" && !loaded.Tools.ApplyPatch
		})
		add(HintProvided, provided)
		add(HintOptional, OptionalHints)
	}
	source := HintUser
	if loaded.Origins["tools.executable_hints"].Kind == "project_config" {
		source = HintProject
	}
	add(source, loaded.Tools.ExecutableHints)
	slices.SortFunc(hints, func(left, right Hint) int {
		return cmp.Or(cmp.Compare(strings.ToLower(left.Name), strings.ToLower(right.Name)), cmp.Compare(left.Name, right.Name))
	})
	return hints
}

// HintNames lists the names of hints in order.
func HintNames(hints []Hint) []string {
	names := make([]string, len(hints))
	for index, hint := range hints {
		names[index] = hint.Name
	}
	return names
}
