// Package cli parses command lines against the command table that internal/app defines. The flag definitions live here because they write Options; the commands that accept them, their help and their handlers live in one table in internal/app.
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

// Options holds one parsed command line. Fields are named after what they select, and each command fills only the fields its grammar mentions.
type Options struct {
	Overrides config.Overrides
	Command   string
	Prompt    string
	// Conversation is a conversation reference: -c REF, or the REF or ID a command names.
	Conversation string
	// Name is the conversation that --name selects.
	Name string
	// NewName is the name that name, fork and restore give a conversation; NewNameSet tells "restore ID ''", which clears the name, from a restore that keeps it.
	NewName    string
	NewNameSet bool
	Provider   string
	Topic      string
	// TopicDetail narrows a help topic, such as the command of "uio help json COMMAND".
	TopicDetail       string
	SettingsOperation string
	// SettingsKey and SettingsValue are the first key and value a settings command names; SettingsPairs holds every pair of "settings set", the first included.
	SettingsKey   string
	SettingsValue string
	SettingsPairs [][2]string
	SettingsScope string
	// Describe lists the settings grouped by their first key part, each with what it does.
	Describe bool
	// TrustRemove is the directory that "trust remove" stops trusting.
	TrustRemove string
	Files       []string
	References  bool
	// NoStdin leaves standard input to the caller, such as a while read loop that feeds uio one line at a time.
	NoStdin bool
	// Edit opens the user's editor to write the prompt; EditFile opens it on that file instead of a new one.
	Edit     bool
	EditFile string
	// Schema is the value of --schema: a file path, or an inline schema when it starts with {.
	Schema string
	// Output writes the final answer atomically to a file on exit 0.
	Output string
	// WaitSeconds waits up to this many seconds for a busy conversation lease to become free.
	WaitSeconds int
	// ExpectRun checks that retry targets the expected latest run ID before starting.
	ExpectRun string
	// At is the event ID, or a prefix of it, that fork --at names. Here pins a fork to the invoking folder instead of its parent's.
	At    string
	Here  bool
	New   bool
	Trust bool
	// JSON asks for the machine-readable result instead of text. JSONStream asks for one JSON event per line while a prompt runs, ending with the same result.
	JSON       bool
	JSONStream bool
	// HistoryView is the history form other than the transcript: "events", "runs", or "reasoning" for the transcript with its reasoning. Settings expands the stored settings snapshot of each message in "history --events".
	After        string
	Limit        int
	Active       bool
	Requests     bool
	ContextFiles bool
	Instructions bool
	Settings     bool
	HistoryView  string
	// AgentCommand is the subcommand of the hidden "uio agent" group: "checks", "usage" or "diff".
	AgentCommand string
	// Conversations are the references of "history --runs", which compares several.
	Conversations []string
	All           bool
	DryRun        bool
	// Run selects a stored answer or file snapshot. Paths limits a restore or a diff to literal names after --. Force lets undo and redo discard later edits.
	Run   string
	Paths []string
	Force bool
	// SinceRun and Until are the inclusive range of runs that diff --since combines; Stat and NameOnly replace the patch with a summary or a name list.
	// Repeat lets retry send a prompt whose earlier attempt may have had effects.
	Repeat        bool
	SinceRun      string
	Until         string
	Stat          bool
	NameOnly      bool
	NullTerminate bool
	// OlderThanHours is the age that cleanup --older-than gives, or nil when cleanup uses the retention settings.
	OlderThanHours *int
	// ForgetFolder is the folder that cleanup --forget-folder removes from the list of folders that commands could change.
	ForgetFolder string
	Purge        bool
	Refresh      bool
	// UsageBy and UsageSince are --by and --since of usage, and Since the moment --since names; UsageCache selects the "usage cache" view.
	UsageBy    string
	UsageSince string
	Since      time.Time
	UsageCache bool
	// Query is the text "uio search" looks for, its words joined by spaces; Project keeps only conversations of the current project, and Commands searches the commands of runs instead of the messages.
	Query    string
	Project  bool
	Commands bool
	// Last selects the most recent conversation of the current project for "uio continue --last".
	Last bool
	// Shell is the target shell ("zsh", "bash" or "fish") for "uio init SHELL".
	Shell string
	// Port fixes the local OAuth callback port for "uio login --port N", and NoBrowser skips launching a desktop browser and accepts a pasted callback URL.
	Port      int
	NoBrowser bool
	// Focus is the optional note passed to "uio compact FOCUS" to guide what the summary keeps.
	Focus string
}

// Spec is the grammar and documentation of one command.
type Spec struct {
	Name    string
	Aliases []string
	// Implicit commands have no command word: a prompt is the default, and --version selects the version command.
	Implicit bool
	// Hidden commands are excluded from human help, shell completions and the generated command reference, such as the primary-agent inspection group.
	Hidden bool
	// Summary is the one-line description used in the reference docs and shell completions.
	Summary string
	// Help is the text of "uio help NAME". Its lines up to the first blank line are the command's forms.
	Help string
	// Flags lists the canonical names of the accepted flags.
	Flags []string
	// Words are fixed positional values offered by shell completion.
	Words []string
	// Unique refuses a value flag given twice instead of keeping the last value.
	Unique bool
	// Misuse replaces the flag's own error when this command does not accept it.
	Misuse func(flag string) error
	// Args assigns the positional arguments and checks rules that span several flags.
	Args func(options *Options, arguments []string) error
}

// Lookup finds the spec for a command word, or nil when the word is not a command.
type Lookup func(word string) *Spec

// Parse reads a command line. The first argument selects a command only when it is exactly a command word, so "uio clear the cache" is an error rather than a guess.
func Parse(arguments []string, lookup Lookup) (Options, error) {
	spec, arguments := selectCommand(arguments, lookup)
	options := Options{Command: spec.Name}
	var positional []string
	seen := map[string]bool{}
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		if argument == "--" {
			if spec.Name == "undo" || spec.Name == "redo" || spec.Name == "diff" || spec.Name == "agent" {
				options.Paths = arguments[index+1:]
				if len(options.Paths) == 0 {
					return options, errors.New("expected at least one project path after --")
				}
				break
			}
			if spec.Name != "prompt" || len(positional) > 0 {
				return options, errors.New("prompt must be one argument or everything after --")
			}
			options.Prompt = strings.Join(arguments[index+1:], " ")
			break
		}
		if !strings.HasPrefix(argument, "-") || argument == "-" {
			positional = append(positional, argument)
			continue
		}
		nextIndex, err := parseFlagToken(spec, &options, arguments, index, seen)
		if err != nil {
			return options, err
		}
		index = nextIndex
	}
	options.Overrides.PromoteChoices()
	if spec.Args == nil {
		return options, nil
	}
	// A command word after an option, as in uio -c X diff, is a mistyped command far more often than a prompt, and sending it would cost a provider request. A literal word still goes as a prompt after --, which is read above.
	if spec.Name == "prompt" && len(positional) == 1 {
		if command := lookup(positional[0]); command != nil && !command.Implicit && !command.Hidden {
			return options, fmt.Errorf("%s is a command, so it is not sent as a prompt; put it first (uio %s ...), or send the word as a prompt with uio -- %s", positional[0], positional[0], positional[0])
		}
	}
	return options, spec.Args(&options, positional)
}

// parseFlagToken parses one flag argument at arguments[index]: long flags (--name, --name=value), single short flags (-f, -fPATH), and grouped short flags (-qv, -qcREF). It returns the last consumed index in arguments.
func parseFlagToken(spec *Spec, options *Options, arguments []string, index int, seen map[string]bool) (int, error) {
	argument := arguments[index]
	applyFlag := func(flag *Flag, typedName string, hasInline bool, inlineValue string) error {
		if !slices.Contains(spec.Flags, flag.Names[0]) {
			if spec.Misuse != nil {
				return spec.Misuse(typedName)
			}
			return flag.misused(spec.Name)
		}
		if flag.Value == "" {
			if hasInline {
				return fmt.Errorf("%s takes no value", typedName)
			}
			return flag.set(options, "")
		}
		if flag.OptionalValue {
			if spec.Unique && seen[flag.Names[0]] {
				return fmt.Errorf("duplicate %s", typedName)
			}
			seen[flag.Names[0]] = true
			if hasInline {
				if inlineValue == "" {
					return fmt.Errorf("%s requires a nonempty value after =", typedName)
				}
				return flag.set(options, inlineValue)
			}
			return flag.set(options, "")
		}
		value := inlineValue
		if !hasInline {
			if index+1 == len(arguments) {
				return fmt.Errorf("%s requires a value", typedName)
			}
			index++
			value = arguments[index]
		}
		if spec.Unique && seen[flag.Names[0]] {
			return fmt.Errorf("duplicate %s", typedName)
		}
		seen[flag.Names[0]] = true
		return flag.set(options, value)
	}
	if strings.HasPrefix(argument, "--") {
		name, inlineValue, hasInline := strings.Cut(argument, "=")
		flag := flagNamed(name)
		if flag == nil {
			return index, fmt.Errorf("unknown option %s", name)
		}
		return index, applyFlag(flag, name, hasInline, inlineValue)
	}
	// Short flag(s): either a single short flag (-q, -c REF), an attached value (-cREF, -fPATH), or grouped short booleans (-qv, -eq, -qcREF).
	first := "-" + argument[1:2]
	if len(argument) == 2 {
		flag := flagNamed(argument)
		if flag == nil {
			return index, fmt.Errorf("unknown option %s", argument)
		}
		return index, applyFlag(flag, argument, false, "")
	}
	if firstFlag := flagNamed(first); firstFlag != nil && firstFlag.Value != "" {
		return index, applyFlag(firstFlag, first, true, argument[2:])
	}
	for position := 1; position < len(argument); position++ {
		short := "-" + argument[position:position+1]
		flag := flagNamed(short)
		if flag == nil {
			return index, fmt.Errorf("unknown option %s", argument)
		}
		if flag.Value != "" {
			if position+1 < len(argument) {
				return index, applyFlag(flag, short, true, argument[position+1:])
			}
			return index, applyFlag(flag, short, false, "")
		}
		if err := applyFlag(flag, short, false, ""); err != nil {
			return index, err
		}
	}
	return index, nil
}

// selectCommand picks the command and returns the arguments after its word. -h or --help anywhere before "--" asks for help about the command word, so help is answered before that command's own rules could reject the rest of the line.
func selectCommand(arguments []string, lookup Lookup) (*Spec, []string) {
	spec := lookup("prompt")
	rest := arguments
	if len(arguments) > 0 {
		if found := lookup(arguments[0]); found != nil && !found.Implicit {
			spec, rest = found, arguments[1:]
		}
	}
	for _, argument := range rest {
		if argument == "--" {
			break
		}
		if argument == "-h" || argument == "--help" || isShortHelpGroup(argument) {
			help := lookup("help")
			if spec.Name == "prompt" {
				return help, nil
			}
			return help, []string{spec.Name}
		}
		if argument == "--version" {
			spec = lookup("version")
		}
	}
	return spec, rest
}

// isShortHelpGroup reports whether argument is a grouped short boolean flag containing -h (such as -qh), without misreading an attached value like -c help or -fhelp.
func isShortHelpGroup(argument string) bool {
	if len(argument) < 3 || argument[0] != '-' || argument[1] == '-' {
		return false
	}
	for position := 1; position < len(argument); position++ {
		short := "-" + argument[position:position+1]
		if short == "-h" {
			return true
		}
		flag := flagNamed(short)
		if flag == nil || flag.Value != "" {
			return false
		}
	}
	return false
}

// The helpers below assign positional arguments for the common shapes; their errors name the command so a wrong count is easy to correct.

// NoArgs refuses positional arguments.
func NoArgs(options *Options, arguments []string) error {
	if len(arguments) > 0 {
		return fmt.Errorf("invalid arguments for %s", options.Command)
	}
	return nil
}

// CleanupArgs takes no positional arguments, and lets --forget-folder only forget the folder.
func CleanupArgs(options *Options, arguments []string) error {
	if options.ForgetFolder != "" && (options.DryRun || options.OlderThanHours != nil) {
		return errors.New("--forget-folder removes nothing else, so it takes no --dry-run or --older-than")
	}
	return NoArgs(options, arguments)
}

// DiffArgs takes no positional arguments and refuses selections of diff that contradict each other. One completed view picks either one run or a range.
func DiffArgs(options *Options, arguments []string) error {
	if err := NoArgs(options, arguments); err != nil {
		return err
	}
	ranged := options.All || options.SinceRun != ""
	switch {
	case options.Until != "" && options.SinceRun == "":
		return errors.New("--until requires --since")
	case options.All && options.SinceRun != "":
		return errors.New("--all and --since both select runs; use one")
	case options.Run != "" && ranged:
		return errors.New("--run shows one run; --all and --since combine several, so use one of them")
	case options.Stat && options.NameOnly:
		return errors.New("--stat and --name-only are different views; use one")
	case options.NullTerminate && !options.NameOnly:
		return errors.New("-z requires --name-only")
	case options.JSON && (options.Stat || options.NameOnly || options.NullTerminate):
		return errors.New("--json already lists the files and totals; leave out --stat, --name-only and -z")
	}
	return nil
}

// StatusArgs refuses combining --requests or --refresh with mutually exclusive status views.
func StatusArgs(options *Options, arguments []string) error {
	if err := NoArgs(options, arguments); err != nil {
		return err
	}
	if options.Refresh && (options.Requests || options.ContextFiles || options.Instructions) {
		return errors.New("status --refresh cannot be combined with --requests, --files or --instructions")
	}
	if options.Requests && (options.ContextFiles || options.Instructions) {
		return errors.New("status --requests lists model requests and cannot be combined with --files or --instructions")
	}
	return nil
}

// ListArgs takes no positional arguments and requires --active whenever --name filters active runs.
func ListArgs(options *Options, arguments []string) error {
	if err := NoArgs(options, arguments); err != nil {
		return err
	}
	if options.Name != "" && !options.Active {
		return errors.New("--name on list requires --active")
	}
	return nil
}

// ContinueArgs accepts either --last with no positional argument or one required conversation reference.
func ContinueArgs(options *Options, arguments []string) error {
	if options.Last {
		if len(arguments) > 0 {
			return errors.New("continue --last takes no conversation reference")
		}
		return nil
	}
	return Required(SetConversation)(options, arguments)
}

// InitArgs requires one supported shell name: zsh, bash or fish.
func InitArgs(options *Options, arguments []string) error {
	if len(arguments) != 1 || !slices.Contains([]string{"zsh", "bash", "fish"}, arguments[0]) {
		return errors.New("init expects zsh, bash or fish")
	}
	options.Shell = arguments[0]
	return nil
}

// AgentArgs validates the hidden "uio agent" primary-agent inspection subcommands: checks, usage, and diff.
func AgentArgs(options *Options, arguments []string) error {
	if len(arguments) != 1 || !slices.Contains([]string{"checks", "usage", "diff", "compact"}, arguments[0]) {
		return errors.New("agent expects checks, usage, diff or compact")
	}
	options.AgentCommand = arguments[0]
	switch options.AgentCommand {
	case "checks":
		if options.Stat || options.NameOnly || len(options.Paths) > 0 {
			return errors.New("agent checks accepts only --dry-run and --json")
		}
	case "usage", "compact":
		if options.DryRun || options.Stat || options.NameOnly || len(options.Paths) > 0 {
			return fmt.Errorf("agent %s accepts only --json", options.AgentCommand)
		}
	case "diff":
		if options.DryRun {
			return errors.New("agent diff does not accept --dry-run")
		}
		if options.Stat && options.NameOnly {
			return errors.New("--stat and --name-only are different views; use one")
		}
		if options.JSON && (options.Stat || options.NameOnly) {
			return errors.New("--json already lists the files and totals; leave out --stat and --name-only")
		}
	}
	return nil
}

// Optional assigns at most one positional argument.
func Optional(set func(*Options, string)) func(*Options, []string) error {
	return func(options *Options, arguments []string) error {
		if len(arguments) > 1 {
			return fmt.Errorf("invalid arguments for %s", options.Command)
		}
		if len(arguments) == 1 {
			set(options, arguments[0])
		}
		return nil
	}
}

// Required assigns exactly one nonempty positional argument.
func Required(set func(*Options, string)) func(*Options, []string) error {
	return func(options *Options, arguments []string) error {
		if len(arguments) != 1 {
			return fmt.Errorf("invalid arguments for %s", options.Command)
		}
		if arguments[0] == "" {
			return fmt.Errorf("%s requires a nonempty reference", options.Command)
		}
		set(options, arguments[0])
		return nil
	}
}

// SetConversation stores the conversation reference a command table entry passes to Optional or Required.
func SetConversation(options *Options, value string) { options.Conversation = value }

// SetNewName stores the name that name or fork gives a conversation.
func SetNewName(options *Options, value string) { options.NewName, options.NewNameSet = value, true }

// RestoreArgs takes the ID of a deleted conversation and, optionally, the name it gets back; an empty name clears it.
func RestoreArgs(options *Options, arguments []string) error {
	if len(arguments) < 1 || len(arguments) > 2 {
		return errors.New("restore expects ID [NAME]")
	}
	if arguments[0] == "" {
		return errors.New("restore requires a nonempty reference")
	}
	options.Conversation = arguments[0]
	if len(arguments) == 2 {
		SetNewName(options, arguments[1])
	}
	return nil
}

// UsageArgs takes the optional word "cache", which totals the requests by prompt cache miss reason instead of by period.
func UsageArgs(options *Options, arguments []string) error {
	cache := len(arguments) == 1 && arguments[0] == "cache"
	if len(arguments) > 0 && !cache {
		return errors.New("usage expects no argument or cache")
	}
	if cache && (options.UsageBy != "" || options.UsageSince != "") {
		return errors.New("usage cache cannot be combined with --by or --since")
	}
	options.UsageCache = cache
	return nil
}

// TrustArgs takes "list", the default, or "remove DIR".
func TrustArgs(options *Options, arguments []string) error {
	switch {
	case len(arguments) == 0, len(arguments) == 1 && arguments[0] == "list":
		return nil
	case len(arguments) == 2 && arguments[0] == "remove" && arguments[1] != "":
		options.TrustRemove = arguments[1]
		return nil
	}
	return errors.New("trust expects list or remove DIR")
}

// ParseMoment reads the value of --since or --older-than: a date such as 2026-12-01, which means local midnight of that day, or an age of whole hours, days or weeks before now, such as 12h, 7d or 2w. 0 alone means now, because zero is the same in every unit. Months are not a unit, because m reads as minutes.
func ParseMoment(flag, value string, now time.Time) (time.Time, error) {
	invalid := fmt.Errorf("%s requires a date such as 2026-12-01 or an age such as 12h, 7d or 2w", flag)
	if date, err := time.ParseInLocation(time.DateOnly, value, now.Location()); err == nil {
		return date, nil
	}
	if value == "0" {
		return now, nil
	}
	if len(value) < 2 {
		return time.Time{}, invalid
	}
	number, unit := value[:len(value)-1], value[len(value)-1]
	// ParseInt accepts a sign, which an age has no use for.
	if strings.TrimLeft(number, "0123456789") != "" {
		return time.Time{}, invalid
	}
	unitHours, ok := map[byte]int64{'h': 1, 'd': 24, 'w': 168}[unit]
	if !ok {
		return time.Time{}, invalid
	}
	count, err := strconv.ParseInt(number, 10, 64)
	// Checking the count first keeps the multiplication from overflowing.
	if err != nil || count > config.MaxRetentionHours || count*unitHours > config.MaxRetentionHours {
		return time.Time{}, fmt.Errorf("%s must be at most %d days", flag, config.MaxRetentionHours/24)
	}
	hours := count * unitHours
	// An age counts real hours, so it is taken in UTC, where no day is shorter by a clock change. The largest age is beyond the range of time.Duration, so whole days go through AddDate.
	moment := now.UTC().AddDate(0, 0, -int(hours/24)).Add(-time.Duration(hours%24) * time.Hour)
	return moment.In(now.Location()), nil
}

// SetProvider stores the provider name a command table entry passes to Optional or Required.
func SetProvider(options *Options, value string) { options.Provider = value }

// PromptArgs takes the prompt as one argument, so several unquoted words are an error rather than a guess about where the prompt starts.
func PromptArgs(options *Options, arguments []string) error {
	if len(arguments) > 1 {
		return errors.New("quote the prompt or put it after --: uio \"fix the tests\"   uio -- fix the tests")
	}
	if len(arguments) == 1 {
		options.Prompt = arguments[0]
	}
	selected := 0
	for _, chosen := range []bool{options.Conversation != "", options.Name != "", options.New} {
		if chosen {
			selected++
		}
	}
	if selected > 1 {
		return errors.New("-c, --new and --name are mutually exclusive")
	}
	return nil
}

// HelpArgs takes an optional command or topic to explain. The json topic also takes a command, whose JSON fields it then lists.
func HelpArgs(options *Options, arguments []string) error {
	if len(arguments) > 2 || len(arguments) == 2 && arguments[0] != "json" {
		return errors.New("help takes one command or topic, or json COMMAND")
	}
	if len(arguments) >= 1 {
		options.Topic = arguments[0]
	}
	if len(arguments) == 2 {
		options.TopicDetail = arguments[1]
	}
	return nil
}

// ModelsArgs takes a provider to list, or "refresh" with an optional provider to update model lists.
func ModelsArgs(options *Options, arguments []string) error {
	if len(arguments) == 0 || arguments[0] != "refresh" {
		return Optional(SetProvider)(options, arguments)
	}
	if len(arguments) > 2 {
		return errors.New("models refresh takes at most one provider")
	}
	options.Refresh = true
	if len(arguments) == 2 {
		options.Provider = arguments[1]
	}
	if options.Overrides.Verbosity != "" {
		return errors.New("models refresh accepts only --json")
	}
	return nil
}

// SettingsArgs reads "get KEY", "set KEY VALUE [KEY VALUE...]", "add KEY VALUE", "remove KEY VALUE" or "unset KEY". A write changes a file, so it cannot be combined with overrides that only describe the next run.
func SettingsArgs(options *Options, arguments []string) error {
	if len(arguments) > 0 {
		options.SettingsOperation = arguments[0]
		valid := false
		switch arguments[0] {
		case "describe":
			options.SettingsOperation, options.Describe = "", true
			if len(arguments) != 1 {
				return errors.New("settings describe takes no key; it lists every setting")
			}
			valid = true
		case "get", "unset":
			valid = len(arguments) == 2
		case "add", "remove":
			valid = len(arguments) == 3
		case "set":
			valid = len(arguments) >= 3 && len(arguments)%2 == 1
		}
		if !valid {
			return errors.New("settings expects describe, get KEY, set KEY VALUE [KEY VALUE...], add KEY VALUE, remove KEY VALUE or unset KEY")
		}
		if options.Describe {
			return nil
		}
		options.SettingsKey = arguments[1]
		switch arguments[0] {
		case "set":
			options.SettingsValue = arguments[2]
			for index := 1; index < len(arguments); index += 2 {
				options.SettingsPairs = append(options.SettingsPairs, [2]string{arguments[index], arguments[index+1]})
			}
		case "add", "remove":
			options.SettingsValue = arguments[2]
		}
	}

	write := options.SettingsOperation == "set" || options.SettingsOperation == "unset" || options.SettingsOperation == "add" || options.SettingsOperation == "remove"
	if options.SettingsScope != "" && !write {
		return errors.New("--scope requires set, add, remove or unset")
	}
	if write && !options.Overrides.Empty() {
		return errors.New("settings writes cannot mix prospective run overrides")
	}
	return nil
}

// CompactArgs accepts an optional focus note for "uio compact [FOCUS]".
func CompactArgs(options *Options, arguments []string) error {
	if len(arguments) > 1 {
		return errors.New("compact accepts at most one focus note: quote it as uio compact \"FOCUS\"")
	}
	if len(arguments) == 1 {
		options.Focus = arguments[0]
	}
	return nil
}

// SearchArgs takes the query of search. Several words may be given as separate arguments, so the user does not need to quote a plain query.
func SearchArgs(options *Options, arguments []string) error {
	options.Query = strings.Join(arguments, " ")
	if strings.TrimSpace(options.Query) == "" {
		return errors.New("search requires a query: uio search WORDS")
	}
	return nil
}

// HistoryArgs checks the history view flags: transcript by default, --events, --runs (with optional conversation references or --run RUN_ID), or --reasoning.
func HistoryArgs(options *Options, arguments []string) error {
	if options.Run != "" && options.HistoryView != "events" && options.HistoryView != "runs" {
		return errors.New("history --run requires --events or --runs")
	}
	if options.Settings && options.HistoryView != "events" {
		return errors.New("--settings requires history --events")
	}
	if options.Settings && (options.Run != "" || options.After != "" || options.Limit != 0) {
		return errors.New("--settings cannot be combined with --run, --after or --limit")
	}
	if (options.After != "" || options.Limit != 0) && (options.HistoryView == "reasoning" || options.HistoryView == "runs") {
		return errors.New("--after and --limit require the transcript or history --events")
	}
	if options.HistoryView == "runs" {
		if options.Conversation != "" {
			return errors.New("history --runs takes its conversations as arguments, not with -c")
		}
		if options.Run != "" && len(arguments) > 1 {
			return errors.New("history --runs --run takes at most one conversation reference")
		}
		for _, argument := range arguments {
			if argument == "" {
				return errors.New("history requires nonempty references")
			}
		}
		options.Conversations = arguments
		if len(options.Conversations) > 0 {
			options.Conversation = options.Conversations[0]
		}
		return nil
	}
	if len(arguments) > 0 {
		switch arguments[0] {
		case "events":
			return errors.New("use uio history --events instead of uio history events")
		case "runs":
			return errors.New("use uio history --runs instead of uio history runs")
		case "checks":
			return errors.New("check results are included in uio history --runs")
		case "usage":
			return errors.New("history has no usage view; list one conversation's requests with uio status --requests [-c REF]")
		}
		return errors.New("history takes no reference; select a conversation with -c REF, or compare runs with history --runs [REF...]")
	}
	return nil
}
