package app

import (
	"errors"
	"fmt"

	"github.com/RedKenrok/uio-coding-agent/internal/applypatch"
	"github.com/RedKenrok/uio-coding-agent/internal/cli"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// command is one row of the command table. Parsing, "uio help", dispatch, the agent policy, the shell completions and the reference docs all read this table, so adding a command means adding a row and its handler.
type command struct {
	cli.Spec
	// agent decides whether a run's Bash tool may invoke the command; nil refuses it.
	agent func(cli.Options) error
	// agentHelp replaces Help when a primary agent asks, so the agent only reads about the forms it may run. It is set exactly when agent is.
	agentHelp string
	// subagent decides whether a subagent's Bash tool may invoke the command; nil refuses it. A subagent only inspects its own conversation, so a command that agent allows stays refused here until it gets its own policy.
	subagent func(cli.Options) error
	// subagentHelp replaces Help when a subagent asks. It is set exactly when subagent is.
	subagentHelp string
	// prepare opens what the handler needs, such as settings and the database. It runs before the agent check that depends on the verified parent run.
	prepare func(*invocation) error
	run     func(*invocation) error
	// diagnostic commands report an unverifiable shell instead of failing on it.
	diagnostic bool
}

// commandTable lists every command. The forms in each embedded Help text come first, then what a user needs to choose between them, so the text stays readable without the reference docs.
var commandTable = []command{
	{Spec: cli.Spec{Name: "prompt", Implicit: true, Summary: "send a turn to the conversation attached to this shell",
		Flags: cli.With("--new", "--name", "--conversation", "--trust", "--no-tools", "--tools", "--set", "--network", "--edit", "--edit-file", "--file", "--no-stdin", "--references", "--model", "--effort", "--subagent-model", "--subagent-effort", "--schema", "--max-steps", "--max-tokens", "--timeout", "--wait", "--output", "--dry-run", "--json", "--json-stream"),
		Args:  promptArguments,
		Help:  embeddedHelpText("prompt")}, agent: agentAllowed, agentHelp: embeddedHelpText("prompt.agent"), prepare: openStorage, run: handlePrompt},
	{Spec: cli.Spec{Name: "status", Summary: "show the attached conversation, context use and cost", Flags: cli.With("--conversation", "--files", "--instructions", "--requests", "--refresh", "--json"), Args: cli.StatusArgs, Help: embeddedHelpText("status")}, agent: agentStatus, agentHelp: embeddedHelpText("status.agent"), subagent: agentStatus, subagentHelp: embeddedHelpText("status.subagent"), prepare: openStatus, run: conversationCommand(handleStatus)},
	{Spec: cli.Spec{Name: "name", Summary: "name the attached conversation, or rename it", Flags: cli.With("--conversation", "--json"), Args: cli.Required(cli.SetNewName), Help: embeddedHelpText("name")}, prepare: openStorage, run: handleName},
	{Spec: cli.Spec{Name: "clear", Summary: "attach this shell to a new, empty conversation", Flags: cli.With("--json"), Args: cli.NoArgs, Help: embeddedHelpText("clear")}, prepare: openStorage, run: handleClear},
	{Spec: cli.Spec{Name: "continue", Summary: "attach this shell to a conversation", Flags: cli.With("--last", "--json"), Words: []string{"-"}, Args: cli.ContinueArgs, Help: embeddedHelpText("continue")}, prepare: openStorage, run: handleList},
	{Spec: cli.Spec{Name: "list", Summary: "list conversations or active runs", Flags: cli.With("--active", "--name", "--project", "--json"), Args: cli.ListArgs, Help: embeddedHelpText("list")}, agent: agentAllowed, agentHelp: embeddedHelpText("list.agent"), prepare: openList, run: handleList},
	{Spec: cli.Spec{Name: "agent", Hidden: true, Summary: "inspect or compact the current agent run", Flags: cli.With("--dry-run", "--stat", "--name-only", "--json"), Words: []string{"checks", "usage", "diff", "compact"}, Args: cli.AgentArgs, Help: embeddedHelpText("agent")}, agent: agentAllowed, agentHelp: embeddedHelpText("agent.agent"), subagent: subagentLiveRun, subagentHelp: embeddedHelpText("agent.subagent"), prepare: openInspection, run: handleAgent},
	{Spec: cli.Spec{Name: "history", Summary: "print a conversation's turns, events or runs", Flags: cli.With("--conversation", "--events", "--runs", "--reasoning", "--settings", "--run", "--after", "--limit", "--json"), Args: cli.HistoryArgs, Help: embeddedHelpText("history")}, agent: agentAllowed, agentHelp: embeddedHelpText("history.agent"), subagent: agentAllowed, subagentHelp: embeddedHelpText("history.subagent"), prepare: openReports, run: handleHistory},
	{Spec: cli.Spec{Name: "last", Summary: "print the last successful answer", Flags: cli.With("--conversation", "--run", "--json"), Args: cli.NoArgs, Unique: true, Help: embeddedHelpText("last")}, agent: agentAllowed, agentHelp: embeddedHelpText("last.agent"), prepare: openInspection, run: handleLast},
	{Spec: cli.Spec{Name: "usage", Summary: "total tokens and cost across conversations", Flags: cli.With("--by", "--since", "--json"), Words: []string{"cache"}, Args: cli.UsageArgs, Help: embeddedHelpText("usage")}, agent: agentUsage, agentHelp: embeddedHelpText("usage.agent"), prepare: openReports, run: handleUsage},
	{Spec: cli.Spec{Name: "search", Summary: "find the conversations where something was discussed", Flags: cli.With("--conversation", "--project", "--commands", "--after", "--limit", "--json"), Args: cli.SearchArgs, Help: embeddedHelpText("search")}, agent: agentSearch, agentHelp: embeddedHelpText("search.agent"), subagent: agentSearch, subagentHelp: embeddedHelpText("search.subagent"), prepare: openReports, run: handleSearch},
	{Spec: cli.Spec{Name: "fork", Summary: "branch at a completed run and attach to the branch", Flags: cli.With("--conversation", "--at", "--here", "--json"), Args: cli.Optional(cli.SetNewName), Help: embeddedHelpText("fork")}, prepare: openStorage, run: handleMaintenance},
	{Spec: cli.Spec{Name: "retry", Summary: "send the latest prompt again as a new run", Flags: cli.With("--conversation", "--repeat", "--expect", "--wait", "--output", "--trust", "--no-tools", "--tools", "--set", "--network", "--max-steps", "--max-tokens", "--timeout", "--json", "--json-stream"), Args: retryArguments, Unique: true,
		Misuse: retryRefuses, Help: embeddedHelpText("retry")}, prepare: openStorage, run: handleRetry},
	{Spec: cli.Spec{Name: "compact", Summary: "compact the attached conversation now", Flags: []string{"--conversation", "--json"}, Args: cli.CompactArgs,
		Misuse: func(string) error { return errors.New("compact accepts only -c and --json") }, Help: embeddedHelpText("compact")}, prepare: openStorage, run: handleCompact},
	{Spec: cli.Spec{Name: "undo", Summary: "restore the files as they were before the latest run", Flags: cli.With("--conversation", "--run", "--dry-run", "--force", "--json"), Args: cli.NoArgs, Unique: true, Help: embeddedHelpText("undo")}, agent: agentFileReport, agentHelp: embeddedHelpText("undo.agent"), prepare: openFileReport, run: handleUndo},
	{Spec: cli.Spec{Name: "diff", Summary: "show the file changes of runs as a patch", Flags: cli.With("--conversation", "--run", "--all", "--since", "--until", "--stat", "--name-only", "-z", "--json"), Args: cli.DiffArgs, Unique: true, Help: embeddedHelpText("diff")}, agent: agentFileReport, agentHelp: embeddedHelpText("diff.agent"), prepare: openFileReport, run: handleDiff},
	{Spec: cli.Spec{Name: "redo", Summary: "take back the latest undo", Flags: cli.With("--conversation", "--run", "--dry-run", "--force", "--json"), Args: cli.NoArgs, Unique: true, Help: embeddedHelpText("redo")}, agent: agentFileReport, agentHelp: embeddedHelpText("redo.agent"), prepare: openFileReport, run: handleUndo},
	{Spec: cli.Spec{Name: "rewind", Summary: "undo a run and fork the conversation before it", Flags: cli.With("--conversation", "--run", "--dry-run", "--force", "--json"), Args: cli.NoArgs, Unique: true, Help: embeddedHelpText("rewind")}, prepare: openStorage, run: handleRewind},
	{Spec: cli.Spec{Name: "delete", Summary: "delete a conversation until cleanup purges it", Flags: cli.With("--purge", "--json"), Args: cli.Required(cli.SetConversation), Help: embeddedHelpText("delete")}, prepare: openStorage, run: handleMaintenance},
	{Spec: cli.Spec{Name: "restore", Summary: "restore a deleted conversation", Flags: cli.With("--json"), Args: cli.RestoreArgs, Help: embeddedHelpText("restore")}, prepare: openStorage, run: handleMaintenance},
	{Spec: cli.Spec{Name: "cleanup", Summary: "remove old conversations and stale usage records", Flags: cli.With("--older-than", "--dry-run", "--json"), Args: cli.NoArgs, Help: embeddedHelpText("cleanup")}, prepare: openStorage, run: handleCleanup},
	{Spec: cli.Spec{Name: "trust", Summary: "list trusted directories or stop trusting one", Flags: cli.With("--json"), Words: []string{"list", "remove"}, Args: cli.TrustArgs, Help: embeddedHelpText("trust")}, prepare: openStorage, run: handleTrust},
	{Spec: cli.Spec{Name: "models", Summary: "list models and effort levels, or refresh model lists", Flags: cli.With("--json"), Words: []string{"refresh"}, Args: cli.ModelsArgs, Help: embeddedHelpText("models")}, agent: agentListsModels, agentHelp: embeddedHelpText("models.agent"), prepare: modelsStorage, run: handleModels},
	{Spec: cli.Spec{Name: "settings", Summary: "inspect settings and their origins, or change one",
		Flags: cli.With("--all", "--scope", "--conversation", "--json", "--no-tools", "--tools", "--set", "--network", "--model", "--effort", "--subagent-model", "--subagent-effort", "--max-steps", "--max-tokens", "--timeout"),
		Words: []string{"describe", "get", "set", "add", "remove", "unset"}, Args: cli.SettingsArgs,
		Help: embeddedHelpText("settings")}, agent: agentInspectsSettings, agentHelp: embeddedHelpText("settings.agent"), prepare: openInspection, run: handleSettings},
	{Spec: cli.Spec{Name: "doctor", Summary: "check shell continuity, project, paths, credentials and Bash commands", Flags: []string{"--json"}, Args: cli.NoArgs,
		Misuse: func(string) error { return errors.New("doctor accepts only --json") }, Help: embeddedHelpText("doctor")}, agent: agentAllowed, agentHelp: embeddedHelpText("doctor.agent"), diagnostic: true, run: handleDoctor},
	{Spec: cli.Spec{Name: "login", Summary: "sign in to a subscription provider", Flags: cli.With("--port", "--no-browser", "--json"), Words: []string{"chatgpt"}, Args: cli.Required(cli.SetProvider), Help: embeddedHelpText("login")}, prepare: openStorage, run: handleAuthentication},
	{Spec: cli.Spec{Name: "logout", Summary: "remove a stored provider sign-in", Flags: cli.With("--json"), Words: []string{"chatgpt"}, Args: cli.Required(cli.SetProvider), Help: embeddedHelpText("logout")}, prepare: openStorage, run: handleAuthentication},
	{Spec: cli.Spec{Name: "init", Summary: "print shell integration script for zsh, bash or fish", Words: []string{"zsh", "bash", "fish"}, Args: cli.InitArgs, Help: embeddedHelpText("init")}, run: handleInit},
	{Spec: cli.Spec{Name: "apply_patch", Summary: "edit files with a patch; Bash runs also find it when tools.apply_patch is true", Args: applyPatchArguments,
		Help: applyPatchHelp}, agent: agentAllowed, agentHelp: applyPatchHelp, run: handleApplyPatch},
	{Spec: cli.Spec{Name: "help", Summary: "show the overview or explain one command or topic", Args: cli.HelpArgs, Help: embeddedHelpText("help")}, agent: agentAllowed, agentHelp: embeddedHelpText("help.agent"), subagent: agentAllowed, subagentHelp: embeddedHelpText("help.subagent"), run: handleHelp},
	{Spec: cli.Spec{Name: "version", Implicit: true, Summary: "print the version", Flags: cli.With("--version", "--json"), Args: cli.NoArgs, Help: embeddedHelpText("version")}, agent: agentAllowed, agentHelp: embeddedHelpText("version.agent"), run: handleVersion},
}

// applyPatchHelp is the command's own help with the uio form in front, so "uio help apply_patch" and "apply_patch --help" explain the same formats.
var applyPatchHelp = "uio apply_patch [--check] [--allow-outside] [PATCH]\n" + applypatch.Help("")

// applyPatchArguments accepts any arguments: the row exists for help and the command list, and internalHelper runs the command before parsing.
func applyPatchArguments(*cli.Options, []string) error { return nil }

// handleApplyPatch is reached only when options come before the command word, which apply_patch does not read; internalHelper runs every other form before the command line is parsed.
func handleApplyPatch(*invocation) error {
	return exitcode.With(core.ExitUsage, errors.New("apply_patch must be the first word: uio apply_patch [--check] [--allow-outside] [PATCH]"))
}

// findCommand looks up a command by name or alias in table.
func findCommand(table []command, word string) *command {
	for index := range table {
		if table[index].Name == word {
			return &table[index]
		}
		for _, alias := range table[index].Aliases {
			if alias == word {
				return &table[index]
			}
		}
	}
	return nil
}

// grammar adapts a table to the parser, which knows specs but not handlers.
func grammar(table []command) cli.Lookup {
	return func(word string) *cli.Spec {
		if found := findCommand(table, word); found != nil {
			return &found.Spec
		}
		return nil
	}
}

// agentAllowed is the agent policy of commands that an agent may run with any options.
func agentAllowed(cli.Options) error { return nil }

// helpPointer is part of every refusal an agent reads, so a refused agent learns where the commands it may run are listed instead of guessing at the next one.
const helpPointer = `Run "uio help" for what is.`

// subagentRefusal names the refused operation and what a subagent does instead. A subagent's job is to finish its task or report back; delegating or inspecting other conversations would make it coordinate instead.
func subagentRefusal(operation string) error {
	return fmt.Errorf("%s is not available to subagents. %s Otherwise do the work directly, or report back to the primary agent", operation, helpPointer)
}

// agentRefusal names the refused operation, so the agent knows which step to drop.
func agentRefusal(operation string) error {
	return fmt.Errorf("%s is not available to agents. %s", operation, helpPointer)
}

// agentInspectsSettings is the agent policy of "uio settings". Agents may inspect settings, which helps them explain their own limits, but writing settings would let a run change the policy that bounds it.
func agentInspectsSettings(options cli.Options) error {
	if options.SettingsOperation == "set" || options.SettingsOperation == "unset" || options.SettingsOperation == "add" || options.SettingsOperation == "remove" {
		return exitcode.With(core.ExitRefused, agentRefusal("uio settings "+options.SettingsOperation))
	}
	return nil
}

// agentUsage allows conversation totals but never a global breakdown.
func agentUsage(options cli.Options) error {
	if options.UsageBy != "" || options.UsageSince != "" {
		return exitcode.With(core.ExitRefused, agentRefusal("global usage"))
	}
	return nil
}

// agentListsModels is the agent policy of "uio models". Agents may list models, but a refresh replaces catalog data every run relies on.
func agentListsModels(options cli.Options) error {
	if options.Refresh {
		return exitcode.With(core.ExitRefused, agentRefusal("uio models refresh"))
	}
	return nil
}

// agentStatus is the agent policy of "uio status". Agents may inspect status, but refreshing instructions modifies conversation state.
func agentStatus(options cli.Options) error {
	if options.Refresh {
		return exitcode.With(core.ExitRefused, agentRefusal("uio status --refresh"))
	}
	return nil
}

// agentSearch allows agents to search their own conversation family without selecting an arbitrary conversation via -c.
func agentSearch(options cli.Options) error {
	if options.Conversation != "" {
		return exitcode.With(core.ExitRefused, agentRefusal("uio search -c"))
	}
	return nil
}

// subagentLiveRun is the subagent policy of "uio agent". A subagent may read its own limits and compact its own history. Checks and file changes belong to the primary run, so their inspection stays there.
func subagentLiveRun(options cli.Options) error {
	if options.AgentCommand != "usage" && options.AgentCommand != "compact" {
		return exitcode.With(core.ExitRefused, subagentRefusal("uio agent "+options.AgentCommand))
	}
	return nil
}

// authorize applies the agent rules when an agent's Bash tool started this process, judged by the routing hint before storage opens and by the verified parent run after. A verified subagent is judged by the subagent policy alone, which refuses a command that has none, so no command can forget the subagent rule.
func authorize(invocation *invocation, selected *command) error {
	if !invocation.route.Agent && invocation.parent == nil {
		return nil
	}
	if invocation.parent != nil && invocation.parent.Role == core.RoleSubagent {
		if selected.subagent == nil {
			operation := "uio " + selected.Name
			if selected.Name == "prompt" {
				// A subagent that delegates writes no command word, so the refusal names what it tried to do.
				operation = "delegating"
			}
			return exitcode.With(core.ExitRefused, subagentRefusal(operation))
		}
		return selected.subagent(invocation.options)
	}
	if selected.agent == nil {
		return exitcode.With(core.ExitRefused, agentRefusal("uio "+selected.Name))
	}
	return selected.agent(invocation.options)
}

// commandNames lists the command words and aliases. It is filled by init rather than by its declaration, because promptArguments reads it and is itself part of commandTable, which would make an initialization cycle.
var commandNames []string

// init gathers commandNames once the command table exists.
func init() {
	for _, candidate := range commandTable {
		if !candidate.Implicit && !candidate.Hidden {
			commandNames = append(commandNames, candidate.Name)
			commandNames = append(commandNames, candidate.Aliases...)
		}
	}
}

// removedCommands maps a word users may type as a command that is not one to the command that does that work, so a habit or an old script fails with a pointer instead of sending the word to the model as a prompt.
var removedCommands = map[string]string{
	"gc":      "cleanup",
	"ps":      "list --active",
	"ls":      "list",
	"context": "status",
}

// promptArguments reads a prompt as cli.PromptArgs does, but refuses a lone removed command word. A prompt given after -- is sent unchanged, which is how a user asks the model about that word. Several unquoted words whose first is close to a command word are most likely a misspelled command, so the refusal names that command.
func promptArguments(options *cli.Options, arguments []string) error {
	if len(arguments) == 1 {
		if replacement := removedCommands[arguments[0]]; replacement != "" {
			return fmt.Errorf("uio %s is not a command; use uio %s, or uio -- %s to send it as a prompt", arguments[0], replacement, arguments[0])
		}
	}
	if len(arguments) > 1 {
		if nearest := textutil.Nearest(arguments[0], commandNames); nearest != "" {
			return fmt.Errorf("unknown command %q; did you mean uio %s? To send a prompt, quote it or put it after --", arguments[0], nearest)
		}
	}
	return cli.PromptArgs(options, arguments)
}

// retryRefuses explains why retry does not accept a flag that changes the prompt or its model.
func retryRefuses(flag string) error {
	return fmt.Errorf("uio retry sends the stored prompt unchanged with the conversation's model, so it does not accept %s; send a new prompt instead", flag)
}

// retryArguments takes no positional arguments and refuses --set of a model or effort like the flags of the same settings.
func retryArguments(options *cli.Options, arguments []string) error {
	for _, choice := range []struct {
		value *string
		key   string
	}{{options.Overrides.Model, "model"}, {options.Overrides.Effort, "effort"}, {options.Overrides.SubagentModel, "subagents.model"}, {options.Overrides.SubagentEffort, "subagents.effort"}} {
		if choice.value != nil {
			return retryRefuses("--set " + choice.key)
		}
	}
	return cli.NoArgs(options, arguments)
}

// agentFileReport permits inspection of the current conversation only. A preview must not override conflict checks.
func agentFileReport(options cli.Options) error {
	if options.Conversation != "" || options.Force || options.Command != "diff" && !options.DryRun {
		return exitcode.With(core.ExitRefused, agentRefusal("uio "+options.Command+" with these options"))
	}
	return nil
}
