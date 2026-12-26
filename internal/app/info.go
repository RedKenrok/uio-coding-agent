package app

import (
	"fmt"
	"runtime"
	"strings"

	"github.com/mattn/go-sqlite3"

	"github.com/RedKenrok/uio-coding-agent/internal/buildinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/report"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// overview is "uio help". It fits on one screen (at most 40 lines), names every public command, includes three examples and links to the topics.
var overview = overviewCommands + "\n" + topicSection() + "\n" + overviewFooter

// overviewCommands is the part of the overview that lists the command forms and examples.
const overviewCommands = `uio: a coding agent with durable shell conversations

Usage:
  uio "PROMPT" | uio -- PROMPT WORDS    continue this shell's conversation
  uio --new | --name NAME | -c REF "PROMPT"
  uio --edit ["PROMPT"] | --edit-file PATH
  uio retry [--repeat]                  send the latest prompt again

Examples:
  git diff | uio --no-tools "explain the risk"
  uio --schema result.json "classify this failure"
  uio diff --stat && uio undo --dry-run

Commands:
  status [--files] [--instructions] [--requests]   conversation, context, cost
  list [--active] [--project]                      conversations or active runs
  history [--events] [--runs] [--reasoning]        turns, events or runs
  last [--run RUN_ID]                              last successful answer
  search QUERY [--project] [--commands]            search conversations
  name NAME | clear | continue REF | fork [NAME] [--at ID] [--here]
  compact | diff [--run ID | --all] | undo | redo | rewind
  delete REF [--purge] | restore ID [NAME] | cleanup [--older-than AGE]
  usage [cache] [--by GROUP] [--since AGE]         tokens, cost and cache
  settings [describe | get | set | unset]          inspect or change settings
  models [PROVIDER | refresh] | trust [list | remove DIR] | doctor
  login PROVIDER | logout PROVIDER | init SHELL | apply_patch | help | --version
`

// overviewFooter ends the overview after the topics.
const overviewFooter = `Run "uio help COMMAND" for details, or "uio help prompt" for every option
(--model, --file, --set KEY=VALUE, --schema, --json, --json-stream, ...).
Bash commands run in the shell sandbox (uio help permissions).
`

// agentOverview is "uio help" for a primary agent. It lists only what an agent may run, grouped by task, so the agent never spends a step on a command that is refused. A test checks that it names exactly the commands with an agent policy. --version is left out on purpose: it stays allowed, but it is not part of delegating or inspecting.
const agentOverview = `uio inside an agent run: delegate work to subagents and inspect their conversations.

Delegating:
  uio --name NAME "TASK"        start the subagent NAME, or continue it
  uio --name a "..." & uio --name b "..." & wait
                                run subagents in parallel
  Options: --model MODEL, --effort LEVEL, --no-tools, --file PATH, --references,
  --max-steps N, --max-tokens N, --timeout SECONDS, --json.
  A subagent starts without this conversation, so give it every fact it needs.
  Its limits can only be lower than this run's. Its answer is printed on stdout.

Inspecting:
  uio status [-c NAME] [--files] [--instructions] [--requests]
                                this run's conversation, live context or subagent
  uio agent checks | agent usage | agent diff [-- PATH...]
                                active primary run checks, limits and live diff
  uio list [--active [--name NAME]] [--project]
                                conversations or active subagents of this run
  uio history [-c NAME] [--events | --runs | --reasoning]
  uio diff [--run RUN_ID | --all | --since RUN_ID] [-- PATH...]
  uio undo --dry-run [--run RUN_ID] [-- PATH...]
  uio redo --dry-run [--run RUN_ID] [-- PATH...]
                                preview only; ask the user to restore files
  uio last [-c NAME] [--run RUN_ID]   retrieve an earlier answer
  uio search QUERY [--commands]       find historical evidence
  uio usage | usage cache
  uio settings [get KEY] | models [PROVIDER] | doctor

Editing:
  apply_patch [--check] [--allow-outside] [PATCH]
                                edit files with a patch; uio apply_patch is the
                                same command, and apply_patch --help shows the formats

Run "uio help COMMAND" for details. Exit 5 means a command is not available
to agents; exit 6 means settings writes are refused.
`

// subagentOverview is "uio help" for a subagent. It lists only what a subagent may run. A test checks that it names exactly the commands with a subagent policy.
const subagentOverview = `uio inside a subagent run: inspect your own conversation.

  uio agent usage               steps, tokens and time that remain
  uio status [--files] [--instructions] [--requests]
                                context use, model and cost
  uio history [--events | --runs | --reasoning]
                                earlier turns, also after a compaction
  uio search QUERY [--commands] find earlier evidence

Run "uio help COMMAND" for details. Exit 5 means a command is not available
to subagents. You cannot start subagents; report back to the primary agent.
`

// handleHelp prints the overview, the help of one command or a topic. A subagent reads the subagent variants and no topics. A primary agent reads the agent variants of commands and only the topics marked for agents, so everything it reads mentions only what it may run.
func handleHelp(invocation *invocation) error {
	text := overview
	if invocation.parent != nil {
		text = agentOverview
		if invocation.parent.Role == core.RoleSubagent {
			text = subagentOverview
		}
	}
	if name := invocation.options.Topic; name != "" {
		var err error
		if text, err = helpText(invocation, name); err != nil {
			return err
		}
	}
	if err := invocation.presentation.Print(text); err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	return nil
}

// helpText finds the help of a command or topic by name, and names the nearest match of a misspelled one.
func helpText(invocation *invocation, name string) (string, error) {
	subagent := invocation.parent != nil && invocation.parent.Role == core.RoleSubagent
	if topic := findTopic(name); topic != nil {
		if subagent {
			// Every topic names commands that only a primary agent or a person may run.
			return "", exitcode.With(core.ExitRefused, subagentRefusal("uio help "+topic.Name))
		}
		if invocation.parent != nil && !topic.Agent {
			return "", exitcode.With(core.ExitRefused, agentRefusal("uio help "+topic.Name))
		}
		if detail := invocation.options.TopicDetail; detail != "" {
			return jsonHelp(invocation, detail)
		}
		return topic.Text, nil
	}
	topicCommand := findCommand(invocation.commands, name)
	if topicCommand == nil {
		return "", exitcode.With(core.ExitUsage, unknownHelpWord(invocation.commands, name))
	}
	if invocation.parent == nil {
		if topicCommand.Hidden {
			return "", exitcode.With(core.ExitUsage, unknownHelpWord(invocation.commands, name))
		}
		return topicCommand.Help, nil
	}
	if subagent {
		if topicCommand.subagent == nil {
			return "", exitcode.With(core.ExitRefused, subagentRefusal("uio "+topicCommand.Name))
		}
		return topicCommand.subagentHelp, nil
	}
	if topicCommand.agent == nil {
		return "", exitcode.With(core.ExitRefused, agentRefusal("uio "+topicCommand.Name))
	}
	return topicCommand.agentHelp, nil
}

// jsonHelp is "uio help json COMMAND": the fields of one command's JSON result. A primary agent only reads about commands it may run.
func jsonHelp(invocation *invocation, name string) (string, error) {
	selected := findCommand(invocation.commands, name)
	if selected == nil {
		return "", exitcode.With(core.ExitUsage, unknownHelpWord(invocation.commands, name))
	}
	if invocation.parent != nil && selected.agent == nil {
		return "", exitcode.With(core.ExitRefused, agentRefusal("uio "+selected.Name))
	}
	result, ok := jsonResults[selected.Name]
	if !ok {
		return "", exitcode.With(core.ExitUsage, fmt.Errorf("uio %s has no JSON output; run \"uio help json\" to list the commands that do", selected.Name))
	}
	if invocation.parent != nil && (selected.Name == "undo" || selected.Name == "redo") {
		return fmt.Sprintf("uio %s --dry-run --json prints %s\n\nPreview only. dry_run is true and state is unchanged. files lists selected paths and proposed actions. kept_count counts conflicts. Overlap details, commits, reset and fork suggestions are omitted.\n", selected.Name, result.Shape), nil
	}
	return fmt.Sprintf("uio %s --json prints %s\n\n%s", selected.Name, result.Shape, result.Fields), nil
}

// unknownHelpWord refuses a word that is neither a command nor a topic, suggesting the nearest of either.
func unknownHelpWord(table []command, word string) error {
	var names []string
	for _, candidate := range table {
		if candidate.Hidden {
			continue
		}
		names = append(names, candidate.Name)
		names = append(names, candidate.Aliases...)
	}
	for _, topic := range helpTopics {
		names = append(names, topic.Name)
	}
	if nearest := textutil.Nearest(word, names); nearest != "" {
		return fmt.Errorf("unknown command or topic %q; did you mean %s? Run \"uio help\" to list them", word, nearest)
	}
	return fmt.Errorf("unknown command or topic %q; run \"uio help\" to list them", word)
}

// handleVersion prints the version, with build, runtime and schema details when verbose output is selected.
func handleVersion(invocation *invocation) error {
	sqlite, _, _ := sqlite3.Version()
	// The JSON form always holds every detail, because a script has no use for a shorter form.
	result := struct {
		Version        string `json:"version"`
		Revision       string `json:"revision"`
		Target         string `json:"target"`
		Go             string `json:"go"`
		SQLite         string `json:"sqlite"`
		DatabaseSchema int    `json:"database_schema"`
		Renderer       int    `json:"renderer"`
		ToolSchema     int    `json:"tool_schema"`
	}{buildinfo.Version, buildinfo.Revision, runtime.GOOS + "/" + runtime.GOARCH, strings.TrimPrefix(runtime.Version(), "go"), sqlite, buildinfo.Schema, buildinfo.Renderer, buildinfo.ToolSchema}
	return invocation.reporter().Write(result, func() error {
		version := "uio " + result.Version
		if invocation.options.Overrides.Verbosity == "verbose" {
			rows := [][]string{
				{"  revision:", result.Revision},
				{"  target:", result.Target},
				{"  go:", result.Go},
				{"  sqlite:", result.SQLite},
				{"  database schema:", fmt.Sprint(result.DatabaseSchema)},
				{"  renderer:", fmt.Sprint(result.Renderer)},
				{"  tool schema:", fmt.Sprint(result.ToolSchema)},
			}
			version += "\n" + strings.Join(report.Table(rows), "\n")
		}
		invocation.presentation.Println(version)
		return nil
	})
}
