package config

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// Entry describes one setting leaf. The settings table below fills the fixed fields; Registry adds the configured, effective and source values of one loaded configuration.
type Entry struct {
	Constraints map[string]any     `json:"constraints"`
	Key         string             `json:"key"`
	Type        string             `json:"type"`
	Unit        string             `json:"unit"`
	Scope       string             `json:"applies_to"`
	Configured  map[string]any     `json:"configured"`
	Effective   any                `json:"effective_value"`
	Source      core.SettingOrigin `json:"source"`
	Allowed     []string           `json:"allowed_values"`
	Minimum     *int64             `json:"minimum"`
	Maximum     *int64             `json:"maximum"`
	Writable    bool               `json:"writable"`
	Summary     string             `json:"summary"`
	Details     string             `json:"details"`
	// RecordMissing marks a provider or model field described for a record that does not exist yet.
	RecordMissing bool `json:"record_missing"`
	// Environment is the variable that sets this setting for one invocation, or "" when none does.
	Environment string `json:"-"`
	// value reads the leaf from decoded settings; only scalar entries have one.
	value func(*Settings) any
}

// EnvironmentVariables lists every variable that sets a setting, such as UIO_TOOLS. A uio started from the shell sandbox gets these from its caller and no others, so a new variable is forwarded as soon as its setting names it here.
func EnvironmentVariables() []string {
	var names []string
	for _, entry := range scalars {
		if entry.Environment != "" {
			names = append(names, entry.Environment)
		}
	}
	return names
}

// MaxLimit is the largest value most integer settings accept, so a limit always fits the 32-bit integers that SQLite columns, provider requests and timers expect.
const MaxLimit = math.MaxInt32

const (
	// Retention ages are bounded at roughly a thousand years, far beyond any useful age, so the cutoff time computed from them cannot overflow.
	maxRetentionDays = 365000
	// MaxRetentionHours is the same bound in hours. It also bounds the age that uio cleanup --older-than accepts, so a one-off age cannot overflow where a setting could not.
	MaxRetentionHours = 8760000
)

// maxParallelCommands keeps a command list to a number of concurrent processes that a workstation runs comfortably; larger fan-out belongs in a script or in subagents.
const maxParallelCommands = 64

// Executable hint names are short, unique, plain executable names that are never run.
const (
	maxHints        = 64
	maxHintBytes    = 64
	hintPunctuation = "._+-"
)

// EffortLevels is the normalized effort vocabulary; capability records list the subset a model supports.
var EffortLevels = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// NetworkModes are the values of sandbox.network: no network, only the allowed hosts through the proxy, or the whole network.
var NetworkModes = []string{"off", "proxy", "on"}

// MinifyModes are the values of tools.minify_output: auto (lossless plus lossy fit transforms when over limit), lossless (only lossless transforms) or off.
var MinifyModes = []string{"auto", "lossless", "off"}

// CheckOrders are the values of tools.check_order: start every command of a list at once, also advise the model to join an edit and its check, or let the commands after an edit wait for it.
var CheckOrders = []string{"parallel", "advice", "wait"}

// VerbosityLevels orders output.verbosity from least to most progress output.
var VerbosityLevels = []string{"quiet", "tools", "verbose"}

// The choices below are the only copies of each list: validation, Registry and the generated reference all read them.
var (
	themes            = []string{"terminal", "dark", "light", "plain"}
	protocols         = []string{string(core.ProtocolResponses), string(core.ProtocolChat), string(core.ProtocolAnthropic), string(core.ProtocolGemini)}
	modelListings     = []string{"", "standard", "anthropic", "gemini", "openrouter", "disabled"}
	auths             = []string{"", "chatgpt"}
	unreportedCaches  = []string{"", "zero"}
	outputTokenFields = []string{"", "max_tokens", "max_completion_tokens"}
	effortParameters  = []string{"", "reasoning_effort", "openrouter", "disabled"}
	cacheKeys         = []string{"", "standard", "disabled"}
	documentParts     = []string{"", "file", "image_url"}
)

// CacheTTLs, ToolSupports, ImageInputs, PDFInputs, ImageResizes, ThinkingModes, ToolChoices, Tokenizers, StructuredOutputs, EditFormats and Compactions are choices that the models package checks too, when it plans a run and validates model records.
var (
	CacheTTLs    = []string{"", "5m", "1h"}
	ToolSupports = []string{"", "unknown", "supported", "unsupported"}
	ImageInputs  = []string{"", "unknown", "supported", "unsupported"}
	PDFInputs    = []string{"", "unknown", "supported", "unsupported"}
	// ImageResizes are the providers' documented image resize rules; the imagefile package holds what each one does.
	ImageResizes  = []string{"", "claude-high", "claude-standard", "openai-high", "openai-patches"}
	ThinkingModes = []string{"", "adaptive", "disabled"}
	ToolChoices   = []string{"", "auto"}
	Tokenizers    = []string{"", "o200k", "claude", "generic"}
	// StructuredOutputs are the ways a run's --schema reaches the model.
	StructuredOutputs = []string{"", "native", "prompt"}
	// EditFormats are the apply_patch input formats the guidance can show a model first.
	EditFormats = []string{"", "apply_patch", "search_replace"}
	// Compactions are the ways a compacted history can start: empty with uio's text summary alone, native with the provider's own compaction as well.
	Compactions = []string{"", "native"}
)

// bound makes an optional minimum or maximum for a settings table row.
func bound(limit int64) *int64 { return &limit }

// retentionDetails is the explanation shared by the three retention settings.
const retentionDetails = "Zero removes the age or interval delay; active and referenced work remains protected."

// scalars is every setting outside the provider and model maps. A new field in Settings needs a row here, with a one-line Summary that "uio settings get" prints; TestSettingsTableMatchesSchema fails until it has both.
var scalars = []Entry{
	{
		Key:     "checks.attempts",
		Summary: "How often a failing check sends the run back to the model.",
		Type:    "integer",
		Scope:   "run",
		Minimum: bound(0),
		Maximum: bound(20),
		Details: "After the last attempt the run ends with exit 7. Zero reports a failing check without asking the model to fix it.",
		value:   func(settings *Settings) any { return settings.Checks.Attempts },
	},
	{
		Key:         "checks.commands",
		Summary:     "Commands that must pass after the model's final answer when the run changed files.",
		Type:        "array",
		Scope:       "run",
		Details:     "They run in order from the project root, in the shell sandbox, and the first one that fails stops the rest. A failure sends its output back to the model, which continues the run to fix it. --set checks.commands= skips them.",
		Constraints: map[string]any{"max_items": maxChecks},
		value:       func(settings *Settings) any { return settings.Checks.Commands },
	},
	{
		Key:     "checks.timeout_seconds",
		Summary: "Time one check command may run.",
		Type:    "integer",
		Unit:    "seconds",
		Scope:   "run",
		Minimum: bound(1),
		Maximum: bound(MaxLimit),
		Details: "A check that runs longer is stopped and counts as failed.",
		value:   func(settings *Settings) any { return settings.Checks.TimeoutSeconds },
	},
	{
		Key:         "hooks.after_edit",
		Summary:     "Commands that run once after the final answer when the run changed files, before the checks, such as a formatter.",
		Type:        "array",
		Scope:       "run",
		Details:     "They run once after the final answer (not after each individual edit), in order from the project root, with a JSON description of the batch on standard input. Hooks from user settings run with your normal permissions; hooks from .agents/uio.toml stay inside the shell sandbox. Their changes are part of the run, so the checks see them and uio undo reverts them. A failure goes back to the model like a failed check. --set hooks.after_edit= skips them.",
		Constraints: map[string]any{"max_items": maxChecks},
		value:       func(settings *Settings) any { return settings.Hooks.AfterEdit },
	},
	{
		Key:         "hooks.after_run",
		Summary:     "Commands that run once after each prompt has ended, such as a notifier.",
		Type:        "array",
		Scope:       "run",
		Details:     "Hooks from user settings run with your normal permissions (including outside the sandbox when sandbox.enabled = false) so notifiers and log writers work; hooks from .agents/uio.toml stay inside a read-only shell sandbox. A failure is a warning and never changes the run's result. They do not run for canceled runs, subagents or runs without tools. --set hooks.after_run= skips them.",
		Constraints: map[string]any{"max_items": maxChecks},
		value:       func(settings *Settings) any { return settings.Hooks.AfterRun },
	},
	{
		Key:     "hooks.timeout_seconds",
		Summary: "Time one hook command may run.",
		Type:    "integer",
		Unit:    "seconds",
		Scope:   "run",
		Minimum: bound(1),
		Maximum: bound(MaxLimit),
		Details: "A hook that runs longer is stopped and counts as failed.",
		value:   func(settings *Settings) any { return settings.Hooks.TimeoutSeconds },
	},
	{Key: "effort", Summary: "Reasoning effort for new conversations; empty uses the provider default.", Type: "string", Scope: "conversation", value: func(settings *Settings) any { return settings.Effort }},
	{
		Key:     "input.references",
		Summary: "Attach @path file references in prompts without passing --references.",
		Type:    "boolean",
		Scope:   "run",
		Details: "Off by default so a literal @ in a prompt stays plain text unless you opt in. --references enables it for one prompt, and --set input.references=false turns it off, for the whole conversation when it starts one.",
		value:   func(settings *Settings) any { return settings.Input.References },
	},
	{
		Key:     "limits.max_context_tokens",
		Summary: "Largest context window a run uses, capped by the model's own; compaction starts at 85% of it.",
		Type:    "integer",
		Unit:    "tokens",
		Scope:   "run",
		Minimum: bound(65536),
		Maximum: bound(MaxLimit),
		value:   func(settings *Settings) any { return settings.Limits.MaxContext },
	},
	{Key: "limits.max_output_tokens", Summary: "Most tokens the model may write in one response, capped by the model's own limit.", Type: "integer", Unit: "tokens", Scope: "run", Minimum: bound(1), Maximum: bound(MaxLimit), value: func(settings *Settings) any { return settings.Limits.MaxOutput }},
	{Key: "limits.max_steps", Summary: "Most provider requests one prompt may make.", Type: "integer", Scope: "run", Minimum: bound(1), Maximum: bound(MaxLimit), value: func(settings *Settings) any { return settings.Limits.MaxSteps }},
	// Token budgets count billed tokens across a whole run, which can exceed 32 bits.
	{Key: "limits.max_tokens", Summary: "Billed tokens one primary run may use before it stops.", Type: "integer", Unit: "tokens", Scope: "run", Minimum: bound(0), Details: "Zero means no configured billed-token cap.", value: func(settings *Settings) any { return settings.Limits.TokenBudget }},
	{Key: "limits.timeout_seconds", Summary: "Longest one prompt may run, including every request and command.", Type: "integer", Unit: "seconds", Scope: "run", Minimum: bound(1), Maximum: bound(MaxLimit), value: func(settings *Settings) any { return settings.Limits.RunTimeout }},
	{Key: "model", Summary: "Model for new conversations, written as provider/model.", Type: "string", Scope: "conversation", value: func(settings *Settings) any { return settings.Model }},
	{
		Key:     "output.reasoning_summary",
		Summary: "Requests a readable summary of the model's reasoning.",
		Type:    "boolean",
		Scope:   "run",
		Details: "Asks openai and chatgpt models for a readable reasoning summary, shown by uio history --reasoning. Other protocols ignore it.",
		value:   func(settings *Settings) any { return settings.Output.ReasoningSummary },
	},
	{
		Key:     "output.theme",
		Summary: "Colors of terminal output.",
		Type:    "string",
		Scope:   "invocation",
		Allowed: themes,
		Details: "Terminal preference; redirected, JSON, nested and unsupported destinations remain plain. Nonempty NO_COLOR disables styling; empty NO_COLOR is unset.",
		value:   func(settings *Settings) any { return settings.Output.Theme },
	},
	{Key: "output.verbosity", Summary: "How much progress uio prints while a prompt runs.", Type: "string", Scope: "invocation", Allowed: VerbosityLevels, value: func(settings *Settings) any { return settings.Output.Verbosity }},
	{
		Key:     "retention.deleted_days",
		Summary: "Days a deleted conversation can be restored before cleanup purges it.",
		Type:    "integer",
		Unit:    "days",
		Scope:   "maintenance",
		Minimum: bound(0),
		Maximum: bound(maxRetentionDays),
		Details: retentionDetails,
		value:   func(settings *Settings) any { return settings.Retention.DeletedDays },
	},
	{
		Key:     "retention.inactive_days",
		Summary: "Days without a new turn after which cleanup purges a conversation, named or not.",
		Type:    "integer",
		Unit:    "days",
		Scope:   "maintenance",
		Minimum: bound(0),
		Maximum: bound(maxRetentionDays),
		Details: retentionDetails,
		value:   func(settings *Settings) any { return settings.Retention.InactiveDays },
	},
	{
		Key:         "sandbox.allow_localhost_ports",
		Summary:     "Loopback TCP ports sandboxed commands may connect to.",
		Type:        "array",
		Scope:       "run",
		Details:     "TCP port numbers (1 to 65535) reachable on 127.0.0.1 and ::1 even when sandbox.network is off or proxy, for local databases or test servers.",
		Constraints: map[string]any{"max_items": maxSandboxPaths},
		value:       func(settings *Settings) any { return settings.Sandbox.AllowLocalhostPorts },
	},
	{
		Key:         "sandbox.allowed_domains",
		Summary:     "Hosts sandboxed commands reach in proxy mode.",
		Type:        "array",
		Scope:       "run",
		Details:     "Host names, or *.example.com for every name below example.com. Added to the built-in package registries.",
		Constraints: map[string]any{"max_items": maxSandboxPaths},
		value:       func(settings *Settings) any { return settings.Sandbox.AllowedDomains },
	},
	{
		Key:         "sandbox.editable_paths",
		Summary:     "Files uio protects by default that sandboxed commands may change.",
		Type:        "array",
		Scope:       "run",
		Details:     "For files of editors, coding agents and hook managers that start programs, such as .vscode or .husky. A pattern without / matches anywhere in the project; one with / matches a path from the project root. Git's own hooks and configuration, uio's settings and shell startup files stay protected. Only the user's own settings file can set it.",
		Constraints: map[string]any{"max_items": maxSandboxPaths},
		value:       func(settings *Settings) any { return settings.Sandbox.EditablePaths },
	},
	{
		Key:     "sandbox.enabled",
		Summary: "Runs Bash commands in the shell sandbox.",
		Type:    "boolean",
		Scope:   "run",
		Details: "Commands reach the project, system files and toolchain folders, but not the rest of the home folder, and cannot write files that run code later. Where the sandbox cannot run, tool calls are refused instead of running without it.",
		value:   func(settings *Settings) any { return settings.Sandbox.Enabled },
	},
	{
		Key:         "sandbox.hidden_files",
		Summary:     "Secret files sandboxed commands may not read or change.",
		Type:        "array",
		Scope:       "run",
		Details:     "A pattern without / matches a file or folder name anywhere in the project, such as secrets.json; one with / matches a path from the project root, such as config/*.key. * and ? are wildcards, and case does not matter. Added to the built-in .env patterns, and a project's list is added to the user's.",
		Constraints: map[string]any{"max_items": maxSandboxPaths},
		value:       func(settings *Settings) any { return settings.Sandbox.HiddenFiles },
	},
	{
		Key:     "sandbox.network",
		Summary: "Whether sandboxed commands use the network: off, proxy or on.",
		Type:    "string",
		Scope:   "run",
		Allowed: NetworkModes,
		Details: "proxy lets commands reach only the allowed hosts (sandbox.allowed_domains and the built-in package registries) through a proxy outside the sandbox. Only applies with sandbox.enabled; without the sandbox, commands always have the network.",
		value:   func(settings *Settings) any { return settings.Sandbox.Network },
	},
	{
		Key:         "sandbox.pass_env",
		Summary:     "Environment variable names or glob patterns forwarded into sandboxed commands.",
		Type:        "array",
		Scope:       "run",
		Details:     "Added to the default non-secret toolchain variables. Provider api_key_env variables and credential-like names are never forwarded by glob patterns or project files.",
		Constraints: map[string]any{"max_items": maxSandboxPaths},
		value:       func(settings *Settings) any { return settings.Sandbox.PassEnv },
	},
	{
		Key:         "sandbox.protected_paths",
		Summary:     "Files or folders in the project sandboxed commands may not change.",
		Type:        "array",
		Scope:       "run",
		Details:     "A pattern without / matches a file or folder name anywhere in the project, such as Makefile; one with / matches a path from the project root, such as deploy/*.sh. A folder covers everything below it. * and ? are wildcards, and case does not matter. A project's list is added to the user's.",
		Constraints: map[string]any{"max_items": maxSandboxPaths},
		value:       func(settings *Settings) any { return settings.Sandbox.ProtectedPaths },
	},
	{
		Key:         "sandbox.read_paths",
		Summary:     "Files or folders sandboxed commands may also read.",
		Type:        "array",
		Scope:       "run",
		Details:     "Each path is absolute or starts with ~/; a path that does not exist is skipped. For a toolchain outside the usual folders, for example.",
		Constraints: map[string]any{"max_items": maxSandboxPaths},
		value:       func(settings *Settings) any { return settings.Sandbox.ReadPaths },
	},
	{
		Key:         "sandbox.write_paths",
		Summary:     "Files or folders sandboxed commands may also read and write.",
		Type:        "array",
		Scope:       "run",
		Details:     "Each path is absolute or starts with ~/; a path that does not exist is skipped. For a sibling repository the project builds against, for example.",
		Constraints: map[string]any{"max_items": maxSandboxPaths},
		value:       func(settings *Settings) any { return settings.Sandbox.WritePaths },
	},
	{
		Key:     "subagents.effort",
		Summary: "Reasoning effort subagents start with.",
		Type:    "string",
		Scope:   "run",
		Details: "Starting effort for new subagents; the agent may choose another per child. Unset inherits the primary effort; empty selects the provider default.",
		value:   func(settings *Settings) any { return settings.Subagents.Effort },
	},
	{Key: "subagents.max_count", Summary: "Most subagents of one run that may be unfinished at the same time.", Type: "integer", Scope: "run", Minimum: bound(1), Maximum: bound(MaxLimit), value: func(settings *Settings) any { return settings.Subagents.MaxCount }},
	{Key: "subagents.max_tokens", Summary: "Billed tokens all subagents of one run may use together; each child gets a fixed share when it starts.", Type: "integer", Unit: "tokens", Scope: "run", Minimum: bound(1), value: func(settings *Settings) any { return settings.Subagents.MaxTokens }},
	{Key: "subagents.model", Summary: "Model subagents start with.", Type: "string", Scope: "run", Details: "Starting model for new subagents; the agent may choose another per child. Unset inherits the primary model.", value: func(settings *Settings) any { return settings.Subagents.Model }},
	{
		Key:     "tools.apply_patch",
		Summary: "Gives the model the apply_patch command to edit files; false leaves editing to git apply, sed and other commands.",
		Type:    "boolean",
		Scope:   "run",
		Details: "When false, the prompt explains git apply and sed instead, commands do not find apply_patch on PATH, and a call to a tool with that name is refused. uio apply_patch still works.",
		value:   func(settings *Settings) any { return settings.Tools.ApplyPatch },
	},
	{
		Key:     "tools.bash_session",
		Summary: "Gives the model the bash_session tool, whose scripts keep their variables, functions and directory until the run ends.",
		Type:    "boolean",
		Scope:   "run",
		Details: "When false, a new conversation does not declare the tool. In an older one, a call to it runs nothing and says why.",
		value:   func(settings *Settings) any { return settings.Tools.BashSession },
	},
	{
		Key:     "tools.check_order",
		Summary: "Trial: what happens to a command that stands after an edit in the same list.",
		Type:    "string",
		Scope:   "run",
		Allowed: CheckOrders,
		Details: "parallel starts all commands of a list at once; advice also tells the model, in a new conversation, to join an edit and its check with &&; wait starts the commands after an edit when the edit has ended, or after 5 seconds. This setting is a trial and will be removed once one behavior is chosen.",
		value:   func(settings *Settings) any { return settings.Tools.CheckOrder },
	},
	{Key: "tools.enabled", Environment: "UIO_TOOLS", Summary: "Gives the model the Bash tool; false is the same as --tools=off.", Type: "boolean", Scope: "run", value: func(settings *Settings) any { return settings.Tools.Enabled }},
	{
		Key:         "tools.executable_hints",
		Summary:     "Commands added to the built-in ones that the system prompt names when they are on PATH.",
		Type:        "array",
		Scope:       "context",
		Details:     "Added to the built-in commands without duplicates, in alphabetical order; uio doctor warns when one is missing. Captured once without executing candidates.",
		Constraints: map[string]any{"max_items": maxHints, "unique_items": true, "min_name_bytes": 1, "max_name_bytes": maxHintBytes, "pattern": "[A-Za-z0-9" + hintPunctuation + "]+", "forbidden_names": []string{".", ".."}, "forbidden_prefix": "-"},
		value:       func(settings *Settings) any { return settings.Tools.ExecutableHints },
	},
	{
		Key:     "tools.max_parallel_commands",
		Summary: "Most commands one Bash call may run at the same time.",
		Type:    "integer",
		Scope:   "run",
		Minimum: bound(1),
		Maximum: bound(maxParallelCommands),
		Details: "A conversation's tool schema keeps the value of its first message; each run enforces its own.",
		value:   func(settings *Settings) any { return settings.Tools.MaxParallel },
	},
	{
		Key:     "tools.minify_output",
		Summary: "Controls how command output the model only reads is shortened to save tokens.",
		Type:    "string",
		Scope:   "run",
		Allowed: MinifyModes,
		Details: "auto applies lossless transforms and lossy shortening when output exceeds tools.output_tokens; lossless applies only transforms that keep every byte of information; off leaves output unchanged apart from the token cut. uio stores the output in the form that the model read.",
		value:   func(settings *Settings) any { return settings.Tools.MinifyOutput },
	},
	{
		Key:     "tools.output_tokens",
		Summary: "Most tokens of one command's output the model sees; longer output keeps its start and end.",
		Type:    "integer",
		Unit:    "tokens",
		Scope:   "run",
		Minimum: bound(64),
		Maximum: bound(MaxLimit),
		Details: "Counted with the tokenizer of the model record: exact for o200k, an estimate within about a fifth for claude and generic.",
		value:   func(settings *Settings) any { return settings.Tools.OutputTokens },
	},
	{Key: "tools.timeout_seconds", Summary: "Time one command may run when the model asks for no other timeout.", Type: "integer", Unit: "seconds", Scope: "run", Minimum: bound(1), Maximum: bound(MaxLimit), value: func(settings *Settings) any { return settings.Tools.TimeoutSeconds }},
}

// scalar finds a key's row in the settings table.
func scalar(key string) (Entry, bool) {
	for _, entry := range scalars {
		if entry.Key == key {
			return entry, true
		}
	}
	return Entry{}, false
}

// recordLeaves describe the fields of provider and model records by their path inside the record. Reflection lists the configured records and reads their values; the type comes from the field and everything else from here. A new record field needs a row with a Summary, which TestRecordLeavesMatchSchema requires, because "uio settings get" is the only place a user learns the field from.
var recordLeaves = map[string]map[string]Entry{
	"providers": {
		"protocol": {Summary: "API the endpoint speaks; a server that offers two APIs is added once per API, under two names.", Allowed: protocols},
		"base_url": {
			Summary: "Root URL of the API; uio appends /chat/completions, /responses, /messages, /models/{model}:streamGenerateContent and /models, so it usually ends in /v1 or /v1beta.",
			Details: "OpenAI-compatible and Anthropic-compatible servers both take the /v1 root, for example http://localhost:8000/v1, even when the server's own instructions give the root without /v1; native Gemini endpoints take the /v1beta root. " +
				"HTTP and HTTPS take no credentials, query or fragment. " +
				"A server on a Unix socket is unix:///PATH/model.sock, or unix://~/PATH/model.sock below the home folder, with the API root /v1 unless ?path=/ROOT names another; only user settings can name a socket.",
		},
		"api_key_env":     {Summary: "Environment variable that holds the API key; empty sends no key.", Details: "uio reads the variable from the shell that runs it and never stores the key."},
		"api_key_command": {Summary: "Command run once per invocation outside the sandbox whose stdout is the API key.", Details: "Only user settings may set it. uio trims whitespace, never stores the key, and never includes command output in errors."},
		"model_listing": {
			Summary: "How uio models reads the model list from base_url/models; empty means standard, disabled fetches none.",
			Allowed: modelListings,
			Details: "anthropic, gemini and openrouter read the layout of that service, which also gives limits, prices or PDF support; standard reads the OpenAI shape that most servers offer.",
		},
		"auth":                     {Summary: "How requests sign in; empty uses the key in api_key_env.", Allowed: auths, Details: "chatgpt uses the ChatGPT sign-in that uio login chatgpt stores, billed by subscription; it requires the official OpenAI Responses endpoint."},
		"api_equivalent":           {Summary: "Provider that sells the same models per token; reports price a subscription's requests with its records.", Details: "Only for a provider billed by subscription, such as chatgpt with openai."},
		"replay_fields":            {Summary: "Extra assistant message fields sent back to the server in later requests.", Details: "Only for openai-chat servers that return reasoning in such a field, such as reasoning_details, or extra_content for the thought signatures of Gemini."},
		"chat.output_token_field":  {Summary: "Request field that carries the output token limit; empty means max_tokens.", Allowed: outputTokenFields},
		"chat.effort_parameter":    {Summary: "How the reasoning effort is sent; empty means reasoning_effort, disabled sends none.", Allowed: effortParameters},
		"chat.cache_key":           {Summary: "Whether requests carry a prompt_cache_key; empty means disabled.", Allowed: cacheKeys, Details: "standard sends the conversation's project-scoped prompt_cache_key; empty or disabled sends none."},
		"chat.document_part":       {Summary: "Content part a PDF is sent as; empty means file.", Allowed: documentParts, Details: "file sends the OpenAI file part; image_url sends the PDF as a data URL in an image part, which Gemini reads and file parts it refuses."},
		"chat.parallel_tool_calls": {Summary: "Value of parallel_tool_calls sent with tools; unset keeps the server default.", Details: "Omitted preserves the server default; explicit true or false is sent with tools."},
		"chat.include_usage":       {Summary: "Asks the server to report token usage while streaming; unset means true.", Details: "false allows an unbudgeted primary run with unknown totals and refuses budgeted runs and subagents."},
		"chat.unreported_cache": {
			Summary: "What a missing cached token count means; empty means unknown, zero means nothing was read from the cache.",
			Allowed: unreportedCaches,
			Details: "zero suits Gemini, which leaves the count out when it is zero; it also counts the part of total_tokens that prompt and completion do not explain as thinking, which Gemini bills as output.",
		},
	},
	"models": {
		"extends":      {Summary: "Base model record (PROVIDER/MODEL) whose fields this record inherits before applying its own overrides.", Details: "Must name an existing embedded, downloaded or configured model record without forming a cycle."},
		"tool_support": {Summary: "Whether the model accepts tool calls; unsupported needs --tools=off.", Allowed: ToolSupports},
		"image_input": {
			Summary: "Whether the model reads images; only supported lets --file, piped input and commands send them.",
			Allowed: ImageInputs,
			Details: "Set supported only for a model and endpoint that accept image content: OpenAI input_image or image_url parts, or Anthropic image blocks.",
		},
		"pdf_input": {
			Summary: "Whether the model reads PDF documents; only supported lets --file, piped input and commands send them.",
			Allowed: PDFInputs,
			Details: "Set supported only for a model and endpoint that accept documents: OpenAI input_file or file parts, or Anthropic document blocks. On OpenRouter the model must read files itself, because uio asks for the native PDF engine.",
		},
		"image_resize": {
			Summary: "The provider's rule for scaling images, which sets the size uio shrinks them to and their token estimate; empty means claude-high.",
			Allowed: ImageResizes,
			Details: "claude-high: Claude 4.7 and later, at most 2,576 pixels per side and 4,784 tokens. " +
				"claude-standard: older Claude models, 1,568 pixels and 1,568 tokens. " +
				"openai-high: GPT-5.4 to GPT-5.6 with detail high, 2,048 pixels and 2,500 patches of 32 pixels. " +
				"openai-patches: GPT-6 models, 2,500 patches with no other side limit.",
		},
		"edit_format": {
			Summary: "Edit format that the system prompt shows this model and apply_patch --help explains first; empty means search_replace for Claude models and apply_patch for others.",
			Allowed: EditFormats,
			Details: "apply_patch is the Codex envelope that OpenAI models are trained on; search_replace is a path line followed by SEARCH and REPLACE parts, the written form of the exact replacement Claude is trained on. The apply_patch command accepts every format whatever this says.",
		},
		"compaction": {
			Summary: "How a compacted history starts: native asks the provider for its own compaction and replays it, empty uses uio's text summary alone.",
			Allowed: Compactions,
			Details: "Set native only for the OpenAI Responses API with an API key and for Anthropic models that document compaction on demand. A failed or refused compaction request falls back to the text summary for the rest of the run.",
		},
		"structured_output": {
			Summary: "How --schema reaches the model: native sends the protocol's JSON Schema request field, prompt or empty adds the schema to the message.",
			Allowed: StructuredOutputs,
			Details: "Set native only for a model and endpoint that accept the field: Responses text.format, Chat Completions response_format or Anthropic output_config.format. " +
				"uio validates the final answer either way. " +
				"A native run still sends the schema in the message when the field would make the provider read a long cached history again at full price.",
		},
		"tokenizer": {
			Summary: "Tokenizer family that limits in tokens are counted with; empty means generic.",
			Allowed: Tokenizers,
			Details: "o200k counts exactly with OpenAI's o200k_base encoding. claude and generic estimate from character classes; generic uses the Claude weights because they give the highest estimate, so an unknown model rarely sees more than a limit allows.",
		},
		"context_window":    {Summary: "Tokens of input and output one request may hold; a run compacts its history before reaching it.", Unit: "tokens", Minimum: bound(1), Details: "Set what the server can serve, which can be lower than what the model was trained for or what the server lists."},
		"max_output_tokens": {Summary: "Most tokens the model may write in one response.", Unit: "tokens", Minimum: bound(1), Maximum: bound(MaxLimit)},
		"efforts":           {Summary: "Reasoning effort levels the model accepts; empty means it takes no effort setting.", Details: "Levels come from none, minimal, low, medium, high, xhigh and max."},
		"effort_map":        {Summary: "Value sent to the provider for each effort level, as level=value pairs.", Details: "Only needed when the provider names its levels differently."},
		"thinking":          {Summary: "Thinking mode of an Anthropic model.", Allowed: ThinkingModes},
		"tool_choice":       {Summary: "tool_choice value an Anthropic request sends with tools.", Allowed: ToolChoices},
		"cache_breakpoints": {Summary: "Whether requests mark prompt cache breakpoints."},
		"long_context_threshold": {
			Summary: "Input tokens above which the long-context price tier applies; zero means no tier.",
			Unit:    "tokens",
			Minimum: bound(0),
			Maximum: bound(MaxLimit),
			Details: "A request above the threshold is priced only when long_context_input_factor and long_context_output_factor are set.",
		},
		"long_context_cap": {
			Summary: "Whether a run's window stops at long_context_threshold, so no request reaches the higher price tier.",
			Details: "The run compacts before the threshold, as it does before limits.max_context_tokens. Set it to false to use the larger window at the higher price.",
		},
		"long_context_input_factor":  {Summary: "Factor on every input price, cache reads and writes included, of a request above long_context_threshold.", Minimum: bound(1)},
		"long_context_output_factor": {Summary: "Factor on the output price of a request above long_context_threshold.", Minimum: bound(1)},
		"input_price":                {Summary: "Price of uncached input tokens.", Unit: priceUnit, Minimum: bound(0)},
		"output_price":               {Summary: "Price of output tokens, reasoning included.", Unit: priceUnit, Minimum: bound(0)},
		"cache_read_price":           {Summary: "Price of input tokens read from the prompt cache.", Unit: priceUnit, Minimum: bound(0)},
		"cache_write_price":          {Summary: "Price of input tokens written to the prompt cache.", Unit: priceUnit, Minimum: bound(0)},
		"cache_write_1h_price":       {Summary: "Price of input tokens written to the one-hour prompt cache.", Unit: priceUnit, Minimum: bound(0)},
		"cache_min_tokens":           {Summary: "Shortest prompt prefix the provider caches.", Unit: "tokens", Minimum: bound(1), Details: "Unset reports cache misses as unknown."},
		"cache_lifetime_seconds":     {Summary: "How long an unused prefix stays cached by default.", Unit: "seconds", Minimum: bound(1), Details: "Unset reports cache misses as unknown."},
	},
}

// RecordField describes a provider or model field for any record name, including a record that does not exist yet, so a user can learn a field before creating the record with it. It reports false for a key that is not a record field.
func RecordField(parts []string) (Entry, bool) {
	if len(parts) < 3 || parts[0] != "providers" && parts[0] != "models" {
		return Entry{}, false
	}
	entry, ok := recordLeaves[parts[0]][strings.Join(parts[2:], ".")]
	if !ok {
		return Entry{}, false
	}
	kind, err := leafType(parts)
	if err != nil {
		return Entry{}, false
	}
	entry.Key, entry.Type, entry.Scope, entry.Writable = Key(parts), kind, "transport", true
	entry.Configured = map[string]any{}
	return entry, true
}

// RecordFields lists every provider and model field in key order, written with NAME in place of the record name, for the described settings list.
func RecordFields() []Entry {
	var entries []Entry
	for _, kind := range []string{"providers", "models"} {
		for path := range recordLeaves[kind] {
			parts := append([]string{kind, "NAME"}, strings.Split(path, ".")...)
			if entry, ok := RecordField(parts); ok {
				entries = append(entries, entry)
			}
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Key < entries[j].Key })
	return entries
}

// priceUnit is the unit every price field of a model record is stated in.
const priceUnit = "USD per million tokens"

// validateScalars checks every scalar setting against the bounds and choices of its row.
func validateScalars(settings Settings) error {
	for _, entry := range scalars {
		switch value := entry.value(&settings).(type) {
		case string:
			if entry.Allowed != nil && !slices.Contains(entry.Allowed, value) {
				return fmt.Errorf("%s must be %s", entry.Key, choiceList(entry.Allowed))
			}
		case int:
			if err := checkBounds(entry, int64(value)); err != nil {
				return err
			}
		case int64:
			if err := checkBounds(entry, value); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkBounds reports an error when value lies outside the minimum and maximum of the entry, naming the bounds the setting accepts.
func checkBounds(entry Entry, value int64) error {
	if entry.Minimum != nil && value < *entry.Minimum || entry.Maximum != nil && value > *entry.Maximum {
		if entry.Maximum == nil {
			return fmt.Errorf("%s must be at least %d", entry.Key, *entry.Minimum)
		}
		return fmt.Errorf("%s must be between %d and %d", entry.Key, *entry.Minimum, *entry.Maximum)
	}
	return nil
}

// choiceList reads "a, b or c", naming the empty choice so it is not lost in the text.
func choiceList(choices []string) string {
	names := make([]string, len(choices))
	for index, choice := range choices {
		names[index] = choice
		if choice == "" {
			names[index] = "empty"
		}
	}
	if len(names) == 1 {
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
}

// Registry lists every setting leaf of the loaded configuration with its configured and effective values. origin names the source of each effective value: settings know the sources of their own layers, and the models package passes one that also knows where catalog records came from.
func Registry(loaded Loaded, origin func(parts []string) core.SettingOrigin) []Entry {
	entries := make([]Entry, 0, len(scalars))
	for _, entry := range scalars {
		entry = loaded.fill(entry, strings.Split(entry.Key, "."), entry.value(&loaded.Settings), origin)
		entries = append(entries, loaded.refine(entry))
	}
	for name, records := range map[string]reflect.Value{"providers": reflect.ValueOf(loaded.Providers), "models": reflect.ValueOf(loaded.Models)} {
		for _, record := range records.MapKeys() {
			leaves(records.MapIndex(record), []string{name, record.String()}, func(parts []string, leaf reflect.Value) {
				entry := recordLeaves[name][strings.Join(parts[2:], ".")]
				entry.Scope = "transport"
				entry.Type, entry.value = leafKind(leaf.Type()), nil
				var effective any
				if leaf.Kind() != reflect.Pointer {
					effective = leaf.Interface()
				} else if !leaf.IsNil() {
					effective = leaf.Elem().Interface()
				}
				entry = loaded.fill(entry, parts, effective, origin)
				entries = append(entries, loaded.recordDefaults(entry, parts))
			})
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Key < entries[j].Key })
	return entries
}

// leaves calls visit for each field of a provider or model record, walking into nested tables such as the chat options.
func leaves(value reflect.Value, parts []string, visit func([]string, reflect.Value)) {
	if value.Kind() != reflect.Struct {
		visit(parts, value)
		return
	}
	for i := 0; i < value.NumField(); i++ {
		if name := value.Type().Field(i).Tag.Get("toml"); name != "-" {
			leaves(value.Field(i), append(slices.Clone(parts), name), visit)
		}
	}
}

// leafKind names a record field's type the way the settings JSON reports it. Optional fields are pointers; a missing price stays unknown rather than zero.
func leafKind(fieldType reflect.Type) string {
	if fieldType.Kind() == reflect.Pointer {
		fieldType = fieldType.Elem()
	}
	switch fieldType.Kind() {
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "boolean"
	case reflect.Int, reflect.Int64:
		return "integer"
	case reflect.Float64:
		return "number"
	case reflect.Slice:
		return "array"
	case reflect.Map:
		return "map"
	}
	return ""
}

// fill adds the values that depend on the loaded configuration.
func (loaded Loaded) fill(entry Entry, parts []string, effective any, origin func([]string) core.SettingOrigin) Entry {
	key := Key(parts)
	entry.Key, entry.Writable, entry.Effective = key, true, effective
	entry.Source = origin(parts)
	entry.Configured = map[string]any{}
	for _, layer := range fileLayers {
		entry.Configured[layer] = loaded.Layers[layer][key]
	}
	return entry
}

// refine applies what a scalar row cannot state on its own: an omitted executable hint list. Entries that depend on the model catalog are refined by the models package.
func (loaded Loaded) refine(entry Entry) Entry {
	// Omitted and empty add nothing, so both read as an empty list.
	if entry.Key == "tools.executable_hints" && loaded.Tools.ExecutableHints == nil {
		entry.Effective = []string{}
	}
	if entry.Key == "checks.commands" && loaded.Checks.Commands == nil ||
		entry.Key == "hooks.after_edit" && loaded.Hooks.AfterEdit == nil ||
		entry.Key == "hooks.after_run" && loaded.Hooks.AfterRun == nil {
		entry.Effective = []string{}
	}
	if entry.Key == "sandbox.read_paths" && loaded.Sandbox.ReadPaths == nil ||
		entry.Key == "sandbox.write_paths" && loaded.Sandbox.WritePaths == nil ||
		entry.Key == "sandbox.allowed_domains" && loaded.Sandbox.AllowedDomains == nil ||
		entry.Key == "sandbox.hidden_files" && loaded.Sandbox.HiddenFiles == nil ||
		entry.Key == "sandbox.protected_paths" && loaded.Sandbox.ProtectedPaths == nil ||
		entry.Key == "sandbox.editable_paths" && loaded.Sandbox.EditablePaths == nil ||
		entry.Key == "sandbox.pass_env" && loaded.Sandbox.PassEnv == nil {
		entry.Effective = []string{}
	}
	if entry.Key == "sandbox.allow_localhost_ports" && loaded.Sandbox.AllowLocalhostPorts == nil {
		entry.Effective = []int{}
	}
	return entry
}

// recordDefaults shows the value an adapter uses when a record leaves a field empty.
func (loaded Loaded) recordDefaults(entry Entry, parts []string) Entry {
	name := parts[1]
	switch strings.Join(append([]string{parts[0]}, parts[2:]...), ".") {
	case "providers.chat.include_usage":
		entry.Effective = loaded.Providers[name].Chat.IncludeUsage == nil || *loaded.Providers[name].Chat.IncludeUsage
	case "providers.chat.output_token_field":
		entry.Effective = loaded.Providers[name].Chat.OutputField()
	case "providers.chat.effort_parameter":
		entry.Effective = loaded.Providers[name].Chat.EffortField()
	case "providers.chat.cache_key":
		entry.Effective = loaded.Providers[name].Chat.CacheKeyField()
	case "providers.chat.document_part":
		entry.Effective = loaded.Providers[name].Chat.DocumentField()
	case "providers.model_listing":
		if entry.Effective == "" {
			entry.Effective = "standard"
		}
	case "models.tool_support", "models.image_input", "models.pdf_input":
		if entry.Effective == "" {
			entry.Effective = "unknown"
		}
	case "models.image_resize":
		if entry.Effective == "" {
			entry.Effective = "claude-high"
		}
	case "models.edit_format":
		if entry.Effective == "" {
			entry.Effective = "search_replace"
		}
	case "models.structured_output":
		if entry.Effective == "" {
			entry.Effective = "prompt"
		}
	case "models.tokenizer":
		if entry.Effective == "" {
			entry.Effective = "generic"
		}
	}
	return entry
}
