package cli

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
)

// Flag is one command-line option. Commands accept it by its first name.
type Flag struct {
	// Names lists the canonical long name first, then any short alias.
	Names []string
	// Value is the placeholder of the flag's argument; switches have none.
	Value string
	// OptionalValue allows a flag to be given bare (--wait) or with an inline value (--wait=SECONDS) without consuming a following positional argument.
	OptionalValue bool
	// Help is the description shown by shell completion.
	Help string
	// Choices are the allowed or suggested values offered by shell completion.
	Choices []string
	// Path is "file" or "directory" when shell completion should offer paths.
	Path string
	// misuse explains a command that does not accept the flag; %s is that command.
	misuse string
	set    func(options *Options, value string) error
}

// errStreamAndJSON refuses both JSON forms at once, because stdout can hold only one of them.
var errStreamAndJSON = errors.New("--json and --json-stream are mutually exclusive: --json prints one result at the end, --json-stream prints events as they happen")

// Error formats shared by the flags that only some commands accept.
const (
	runOption   = "invalid options for %s"
	modelOption = "model options require a prompt or settings"
)

// Verbosity are the flags every command that prints progress accepts.
var Verbosity = []string{"--verbose", "--quiet"}

// With returns the verbosity flags followed by names, for a command's flag list.
func With(names ...string) []string { return append(slices.Clone(Verbosity), names...) }

// Flags is every option uio understands, in the order help and completions list them.
var Flags = []Flag{
	{Names: []string{"--help", "-h"}, Help: "show usage"},
	{Names: []string{"--version"}, Help: "show the version", misuse: "--version takes no command", set: func(*Options, string) error { return nil }},
	{Names: []string{"--new"}, Help: "start a new conversation", misuse: runOption, set: func(options *Options, _ string) error { options.New = true; return nil }},
	{Names: []string{"--name"}, Value: "NAME", Help: "select or create a named conversation", misuse: runOption, set: func(options *Options, value string) error {
		if options.Command == "list" && value == "" {
			return errors.New("--name requires a nonempty name")
		}
		options.Name = value
		return nil
	}},
	{Names: []string{"--conversation", "-c"}, Value: "REF", Help: "use another conversation", misuse: runOption, set: func(options *Options, value string) error { options.Conversation = value; return nil }},
	{Names: []string{"--trust"}, Help: "trust this directory", misuse: runOption, set: func(options *Options, _ string) error { options.Trust = true; return nil }},
	{Names: []string{"--tools"}, Value: "MODE", OptionalValue: true, Choices: []string{"on", "off"}, Help: "turn Bash on, whatever the settings or the start of the conversation say (or --tools=off to turn it off)", misuse: runOption, set: setTools},
	{Names: []string{"--set"}, Value: "KEY=VALUE", Help: "override a setting without changing the settings files (repeatable)", misuse: runOption, set: func(options *Options, value string) error {
		options.Overrides.Set = append(options.Overrides.Set, value)
		return nil
	}},
	{Names: []string{"--network"}, Value: "MODE", OptionalValue: true, Choices: config.NetworkModes, Help: "let sandboxed commands use the proxy network (or --network=on for full access)", misuse: runOption, set: setNetwork},
	{Names: []string{"--edit", "-e"}, Help: "write the prompt in your editor", misuse: runOption, set: func(options *Options, _ string) error { options.Edit = true; return nil }},
	{Names: []string{"--edit-file"}, Value: "PATH", Path: "file", Help: "edit and send a saved prompt", misuse: runOption, set: func(options *Options, value string) error { options.EditFile = value; return nil }},
	{Names: []string{"--file", "-f"}, Value: "PATH", Path: "file", Help: "attach PATH, PATH:N or PATH:N-M", misuse: runOption, set: func(options *Options, value string) error { options.Files = append(options.Files, value); return nil }},
	{Names: []string{"--no-stdin"}, Help: "leave standard input unread", misuse: runOption, set: func(options *Options, _ string) error { options.NoStdin = true; return nil }},
	{Names: []string{"--references"}, Help: "attach @path references in the prompt", misuse: runOption, set: func(options *Options, _ string) error { options.References = true; return nil }},
	{Names: []string{"--model"}, Value: "MODEL", Help: "provider/model", misuse: modelOption, set: func(options *Options, value string) error { options.Overrides.Model = &value; return nil }},
	{Names: []string{"--effort"}, Value: "LEVEL", Choices: config.EffortLevels, Help: "reasoning effort", misuse: modelOption, set: func(options *Options, value string) error { options.Overrides.Effort = &value; return nil }},
	{Names: []string{"--subagent-model"}, Value: "MODEL", Help: "starting subagent provider/model", misuse: modelOption, set: func(options *Options, value string) error { options.Overrides.SubagentModel = &value; return nil }},
	{Names: []string{"--subagent-effort"}, Value: "LEVEL", Choices: config.EffortLevels, Help: "starting subagent reasoning effort", misuse: modelOption, set: func(options *Options, value string) error { options.Overrides.SubagentEffort = &value; return nil }},
	{Names: []string{"--schema"}, Value: "FILE", Path: "file", Help: "answer with one JSON value matching this JSON Schema file or inline schema", misuse: "--schema requires a prompt", set: func(options *Options, value string) error {
		// Standard input already carries the prompt's attached input, so it cannot carry the schema too.
		if value == "-" {
			return errors.New("--schema - is not supported, because standard input carries the prompt input; pass a file or an inline schema that starts with {")
		}
		options.Schema = value
		return nil
	}},
	{Names: []string{"--max-steps"}, Value: "N", Help: "step limit, 0 for none", misuse: runOption, set: setMaxSteps},
	{Names: []string{"--max-tokens"}, Value: "N", Help: "billed token limit, 0 for none", misuse: runOption, set: setMaxTokens},
	{Names: []string{"--timeout"}, Value: "SECONDS", Help: "run timeout, 0 for none", misuse: runOption, set: setTimeout},
	{Names: []string{"--wait"}, Value: "SECONDS", OptionalValue: true, Help: "wait for a busy conversation up to SECONDS (default 60)", misuse: runOption, set: setWait},
	{Names: []string{"--output"}, Value: "FILE", Path: "file", Help: "write the final answer to FILE on success", misuse: "--output requires a prompt or retry", set: func(options *Options, value string) error {
		if value == "" {
			return errors.New("--output requires a nonempty file path")
		}
		if options.JSONStream {
			return errors.New("--output cannot be combined with --json-stream")
		}
		options.Output = value
		return nil
	}},
	{Names: []string{"--json"}, Help: "write JSON", misuse: "--json is unsupported for %s", set: func(options *Options, _ string) error {
		if options.JSONStream {
			return errStreamAndJSON
		}
		options.JSON = true
		return nil
	}},
	{Names: []string{"--json-stream"}, Help: "write one JSON event per line while the run works", misuse: "--json-stream requires a prompt or retry", set: func(options *Options, _ string) error {
		if options.JSON {
			return errStreamAndJSON
		}
		if options.Output != "" {
			return errors.New("--output cannot be combined with --json-stream")
		}
		options.JSONStream = true
		return nil
	}},
	{Names: []string{"--verbose", "-v"}, Help: "show commands and timings", misuse: runOption, set: func(options *Options, _ string) error { return setVerbosity(options, "verbose") }},
	{Names: []string{"--quiet", "-q"}, Help: "final answer only", misuse: runOption, set: func(options *Options, _ string) error { return setVerbosity(options, "quiet") }},
	{Names: []string{"--scope"}, Value: "SCOPE", Choices: []string{"user", "project"}, Help: "settings write scope", misuse: "--scope requires settings and user or project", set: func(options *Options, value string) error {
		if value != "user" && value != "project" {
			return errors.New("--scope requires settings and user or project")
		}
		options.SettingsScope = value
		return nil
	}},
	{Names: []string{"--all"}, Help: "settings: include provider and model records; diff: combine every completed run", misuse: "--all requires settings or diff", set: func(options *Options, _ string) error { options.All = true; return nil }},
	{Names: []string{"--active"}, Help: "list active runs instead of conversations", misuse: "--active requires list", set: func(options *Options, _ string) error { options.Active = true; return nil }},
	{Names: []string{"--requests"}, Help: "list model requests of this conversation", misuse: "--requests requires status", set: func(options *Options, _ string) error { options.Requests = true; return nil }},
	{Names: []string{"--events"}, Help: "show operational events instead of the transcript", misuse: "--events requires history", set: func(options *Options, _ string) error { return setHistoryView(options, "events") }},
	{Names: []string{"--runs"}, Help: "show one row per run, including check results", misuse: "--runs requires history", set: func(options *Options, _ string) error { return setHistoryView(options, "runs") }},
	{Names: []string{"--reasoning"}, Help: "show stored reasoning before each answer", misuse: "--reasoning requires history", set: func(options *Options, _ string) error { return setHistoryView(options, "reasoning") }},
	{Names: []string{"--settings"}, Help: "expand each message's stored settings snapshot in history --events", misuse: "--settings requires history --events", set: func(options *Options, _ string) error { options.Settings = true; return nil }},
	{Names: []string{"--at"}, Value: "EVENT_ID", Help: "event boundary", misuse: "--at requires fork", set: func(options *Options, value string) error {
		if value == "" {
			return errors.New("--at requires an event ID")
		}
		options.At = value
		return nil
	}},
	{Names: []string{"--here"}, Help: "pin the fork to the current folder and its project", misuse: "--here requires fork", set: func(options *Options, _ string) error { options.Here = true; return nil }},
	{Names: []string{"--dry-run"}, Help: "report without changing anything", misuse: "--dry-run requires prompt, cleanup, undo, redo, rewind or agent checks", set: func(options *Options, _ string) error { options.DryRun = true; return nil }},
	{Names: []string{"--port"}, Value: "N", Help: "fixed localhost callback port for login", misuse: "--port requires login", set: func(options *Options, value string) error {
		port, err := strconv.Atoi(value)
		if err != nil || port < 1 || port > 65535 {
			return errors.New("--port requires a TCP port between 1 and 65535")
		}
		options.Port = port
		return nil
	}},
	{Names: []string{"--no-browser"}, Help: "do not open a browser and accept a pasted callback URL", misuse: "--no-browser requires login", set: func(options *Options, _ string) error { options.NoBrowser = true; return nil }},
	{Names: []string{"--after"}, Value: "EVENT_ID", Help: "continue after a visible event", misuse: "--after requires history or search", set: func(options *Options, value string) error {
		if value == "" {
			return errors.New("--after requires an event ID")
		}
		options.After = value
		return nil
	}},
	{Names: []string{"--limit"}, Value: "N", Help: "maximum turns, events or matches", misuse: "--limit requires history or search", set: func(options *Options, value string) error {
		number, err := positive("--limit", value)
		options.Limit = int(number)
		return err
	}},
	{Names: []string{"--files"}, Help: "show retained attachment names and states", misuse: "--files requires status", set: func(options *Options, _ string) error { options.ContextFiles = true; return nil }},
	{Names: []string{"--instructions"}, Help: "show instruction sources and skill names", misuse: "--instructions requires status", set: func(options *Options, _ string) error { options.Instructions = true; return nil }},
	{Names: []string{"--refresh"}, Help: "append current AGENTS.md files for the next prompt without rewriting cached history", misuse: "--refresh requires status", set: func(options *Options, _ string) error { options.Refresh = true; return nil }},
	{Names: []string{"--run"}, Value: "RUN_ID", Help: "the run to show, undo, redo or rewind, by its ID from history --runs", misuse: "--run requires history --events, history --runs, last, diff, undo, redo or rewind", set: func(options *Options, value string) error {
		if value == "" {
			return errors.New("--run requires a nonempty run ID")
		}
		options.Run = value
		return nil
	}},
	{Names: []string{"--until"}, Value: "RUN_ID", Help: "combine up to and including this run", misuse: "--until requires diff --since", set: func(options *Options, value string) error {
		if value == "" {
			return errors.New("--until requires a nonempty run ID")
		}
		options.Until = value
		return nil
	}},
	{Names: []string{"--stat"}, Help: "show changed lines per file instead of the patch", misuse: "--stat requires diff", set: func(options *Options, _ string) error { options.Stat = true; return nil }},
	{Names: []string{"--name-only"}, Help: "show only the changed file names", misuse: "--name-only requires diff", set: func(options *Options, _ string) error { options.NameOnly = true; return nil }},
	{Names: []string{"-z"}, Help: "terminate file names with NUL bytes (with diff --name-only)", misuse: "-z requires diff --name-only", set: func(options *Options, _ string) error { options.NullTerminate = true; return nil }},
	{Names: []string{"--repeat"}, Help: "send the prompt again even if the earlier attempt may have had effects", misuse: "--repeat requires retry", set: func(options *Options, _ string) error { options.Repeat = true; return nil }},
	{Names: []string{"--expect"}, Value: "RUN_ID", Help: "retry only when the latest run matches RUN_ID", misuse: "--expect requires retry", set: func(options *Options, value string) error {
		if value == "" {
			return errors.New("--expect requires a nonempty run ID")
		}
		options.ExpectRun = value
		return nil
	}},
	{Names: []string{"--force"}, Help: "also change files that changed after the run", misuse: "--force requires undo, redo or rewind", set: func(options *Options, _ string) error { options.Force = true; return nil }},
	{Names: []string{"--older-than"}, Value: "AGE|DATE", Help: "remove conversations older than AGE, such as 12h, 7d or 2w, or than DATE", misuse: "--older-than requires cleanup", set: setOlderThan},
	{Names: []string{"--forget-folder"}, Value: "DIR", Path: "directory", Help: "follow links in DIR again, although commands could change it", misuse: "--forget-folder requires cleanup", set: func(options *Options, value string) error {
		if value == "" {
			return errors.New("--forget-folder requires a folder")
		}
		options.ForgetFolder = value
		return nil
	}},
	{Names: []string{"--by"}, Value: "GROUP", Choices: []string{"day", "week", "month", "model", "project"}, Help: "group usage by day, week, month, model or project", misuse: "--by requires usage", set: func(options *Options, value string) error {
		if !slices.Contains([]string{"day", "week", "month", "model", "project"}, value) {
			return errors.New("--by requires day, week, month, model or project")
		}
		options.UsageBy = value
		return nil
	}},
	{Names: []string{"--since"}, Value: "AGE|DATE|RUN_ID", Help: "usage: count from a date such as 2026-12-01 or an age such as 12h, 7d or 2w; diff: combine from this run", misuse: "--since requires usage or diff", set: func(options *Options, value string) error {
		// diff names a run here, not a moment.
		if options.Command == "diff" {
			if value == "" {
				return errors.New("--since requires a nonempty run ID")
			}
			options.SinceRun = value
			return nil
		}
		since, err := ParseMoment("--since", value, time.Now())
		options.UsageSince, options.Since = value, since
		return err
	}},
	{Names: []string{"--commands"}, Help: "search the Bash commands of runs instead", misuse: "--commands requires search", set: func(options *Options, _ string) error { options.Commands = true; return nil }},
	{Names: []string{"--project"}, Help: "only conversations of the current project", misuse: "--project requires list or search", set: func(options *Options, _ string) error { options.Project = true; return nil }},
	{Names: []string{"--last"}, Help: "attach the most recently active conversation of the current project", misuse: "--last requires continue", set: func(options *Options, _ string) error { options.Last = true; return nil }},
	{Names: []string{"--purge"}, Help: "remove from storage now, without undo", misuse: "--purge requires delete", set: func(options *Options, _ string) error { options.Purge = true; return nil }},
}

// setHistoryView records the chosen history view flag and refuses combining two different views (such as --events with --runs or --reasoning).
func setHistoryView(options *Options, view string) error {
	if options.HistoryView != "" && options.HistoryView != view {
		return fmt.Errorf("--%s cannot be combined with --%s", view, options.HistoryView)
	}
	options.HistoryView = view
	return nil
}

// flagNamed finds a flag by any of its names. A flag without a setter is only documented, such as --help, which selectCommand handles before parsing.
func flagNamed(name string) *Flag {
	for index := range Flags {
		if slices.Contains(Flags[index].Names, name) && Flags[index].set != nil {
			return &Flags[index]
		}
	}
	return nil
}

// setVerbosity records the chosen verbosity and refuses a second, different choice.
func setVerbosity(options *Options, level string) error {
	if options.Overrides.Verbosity != "" && options.Overrides.Verbosity != level {
		return errors.New("conflicting verbosity selections")
	}
	options.Overrides.Verbosity = level
	return nil
}

// setTools parses --tools (defaulting to on when bare, or on or off when given as --tools=MODE).
func setTools(options *Options, value string) error {
	if value != "" && value != "on" && value != "off" {
		return errors.New("--tools accepts on or off (default on)")
	}
	enabled := value != "off"
	options.Overrides.Tools = &enabled
	return nil
}

// positive parses a run bound, which settings validation limits to config.MaxLimit.
func positive(flag, value string) (int64, error) {
	number, err := strconv.ParseInt(value, 10, 64)
	if err != nil || number < 1 || number > config.MaxLimit {
		return 0, fmt.Errorf("%s must be positive and at most %d", flag, config.MaxLimit)
	}
	return number, nil
}

// limit parses the value of a flag that bounds a run. Zero means no limit, so a flag can also lift a limit of the settings.
func limit(flag, value string) (int64, error) {
	number, err := strconv.ParseInt(value, 10, 64)
	if err != nil || number < 0 || number > config.MaxLimit {
		return 0, fmt.Errorf("%s must be a whole number from 0 (no limit) to %d", flag, config.MaxLimit)
	}
	return number, nil
}

// setMaxSteps stores --max-steps as an override of the step limit.
func setMaxSteps(options *Options, value string) error {
	number, err := limit("--max-steps", value)
	steps := int(number)
	options.Overrides.MaxSteps = &steps
	return err
}

// setMaxTokens stores --max-tokens as an override of the token limit.
func setMaxTokens(options *Options, value string) error {
	number, err := limit("--max-tokens", value)
	options.Overrides.MaxTokens = &number
	return err
}

// setOlderThan stores --older-than as the whole hours between now and the moment it names, rounded up, so a date removes nothing that was active on that day.
func setOlderThan(options *Options, value string) error {
	now := time.Now()
	moment, err := ParseMoment("--older-than", value, now)
	if err != nil {
		return err
	}
	// Unix seconds, because the longest age is beyond the range of time.Duration that Sub returns.
	seconds := now.Unix() - moment.Unix()
	hours := int((seconds + 3599) / 3600)
	if hours < 0 {
		return errors.New("--older-than must name a moment in the past")
	}
	if hours > config.MaxRetentionHours {
		return fmt.Errorf("--older-than must be at most %d days", config.MaxRetentionHours/24)
	}
	options.OlderThanHours = &hours
	return nil
}

// setNetwork parses --network (defaulting to "proxy" when bare, or an explicit sandbox.network mode when given as --network=MODE).
func setNetwork(options *Options, value string) error {
	if value == "" {
		options.Overrides.Network = "proxy"
		return nil
	}
	if !slices.Contains(config.NetworkModes, value) {
		return errors.New("--network accepts off, proxy or on (default proxy)")
	}
	options.Overrides.Network = value
	return nil
}

// setTimeout parses --timeout, which is given in seconds.
func setTimeout(options *Options, value string) error {
	number, err := limit("--timeout", value)
	seconds := int(number)
	options.Overrides.Timeout = &seconds
	return err
}

// DefaultWaitSeconds is the default wait limit when --wait is passed without an explicit =SECONDS value.
const DefaultWaitSeconds = 60

// setWait parses --wait (defaulting to DefaultWaitSeconds when bare, or positive seconds when given as --wait=SECONDS).
func setWait(options *Options, value string) error {
	if value == "" {
		options.WaitSeconds = DefaultWaitSeconds
		return nil
	}
	number, err := positive("--wait", value)
	options.WaitSeconds = int(number)
	return err
}

// misused explains that command does not accept the flag.
func (flag *Flag) misused(command string) error {
	if strings.Contains(flag.misuse, "%s") {
		return fmt.Errorf(flag.misuse, command)
	}
	return errors.New(flag.misuse)
}
