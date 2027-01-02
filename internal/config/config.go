package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/baseurl"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/discovery"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
)

// Limits holds the numeric bounds of a run. Some are public settings, and some are fixed safety bounds that no file can change.
type Limits struct {
	// Safety bounds that protect memory and storage are fixed rather than public settings, because no workflow needs to tune them and a wrong value only causes confusing failures. See applyInternalLimits.
	InputBytes int   `toml:"-"`
	ToolStore  int   `toml:"-"`
	ToolTotal  int64 `toml:"-"`
	// OutputFiles bounds the whole outputs that one run keeps on disk for the model, all together.
	OutputFiles   int64 `toml:"-"`
	Instructions  int   `toml:"-"`
	ResponseBytes int64 `toml:"-"`
	Skills        int   `toml:"-"`

	// MaxSteps and RunTimeout bound one prompt; zero means no limit.
	MaxSteps   int `toml:"max_steps"`
	RunTimeout int `toml:"timeout_seconds"`
	// TokenBudget bounds the billed tokens of one primary run; zero means no limit.
	TokenBudget int64 `toml:"max_tokens"`
	MaxOutput   int   `toml:"max_output_tokens"`
	// MaxContext caps the context window a run uses below the model's own. Every request carries the whole history, so a smaller window makes compaction start sooner and keeps each request cheaper and the model's attention on less text.
	MaxContext int64 `toml:"max_context_tokens"`
}

// AuthChatGPT is the auth value of a provider that signs in with the ChatGPT sign-in of uio login chatgpt instead of an API key.
const AuthChatGPT = "chatgpt"

// ChatSettings holds the options that only the openai-chat protocol understands. Compatible servers differ in which request fields they accept, so each option can be changed per provider.
type ChatSettings struct {
	ParallelToolCalls *bool  `toml:"parallel_tool_calls"`
	IncludeUsage      *bool  `toml:"include_usage"`
	OutputTokenField  string `toml:"output_token_field"`
	EffortParameter   string `toml:"effort_parameter"`
	// CacheKey is "standard" to send the conversation's prompt_cache_key or "disabled" to omit it. Some compatible servers reject request fields they do not know, so a provider sends the key only when it is enabled.
	CacheKey string `toml:"cache_key"`
	// DocumentPart is the content part a PDF is sent as: "file" (the OpenAI shape) by default, or "image_url" with a data URL for servers such as Gemini that refuse file parts but read a PDF from an image_url.
	DocumentPart string `toml:"document_part"`
	// UnreportedCache is "zero" for a server that leaves out the cached token count when nothing was read from the cache, as Gemini does. Empty keeps an unreported count unknown, which is the safe reading for any other server.
	UnreportedCache string `toml:"unreported_cache"`
}

// OutputField is the request field that carries the output token limit. Most servers take max_tokens, so that is the default.
func (chat ChatSettings) OutputField() string {
	if chat.OutputTokenField == "" {
		return "max_tokens"
	}
	return chat.OutputTokenField
}

// EffortField is the request field that carries the reasoning effort, with reasoning_effort as the default.
func (chat ChatSettings) EffortField() string {
	if chat.EffortParameter == "" {
		return "reasoning_effort"
	}
	return chat.EffortParameter
}

// CacheKeyField reports whether requests carry prompt_cache_key; an omitted value keeps the key off, because an unknown field can fail every request on a strict server.
func (chat ChatSettings) CacheKeyField() string {
	if chat.CacheKey == "" {
		return "disabled"
	}
	return chat.CacheKey
}

// DocumentField is the content part a PDF is sent as, with file as the default because that is the shape OpenAI documents.
func (chat ChatSettings) DocumentField() string {
	if chat.DocumentPart == "" {
		return "file"
	}
	return chat.DocumentPart
}

// Endpoint is one provider's connection settings: where it listens, which protocol it speaks and how requests to it are shaped.
type Endpoint struct {
	Chat ChatSettings `toml:"chat"`
	// ModelListing is how uio models reads base_url/models: standard (the OpenAI shape), the layout of one service (anthropic, gemini or openrouter), whose listings carry more than the standard fields, or disabled.
	ModelListing string `toml:"model_listing"`
	// Auth is how requests sign in: empty for the key in api_key_env, or "chatgpt" for the ChatGPT sign-in that uio login chatgpt stores. A ChatGPT sign-in is billed by subscription, not per token.
	Auth string `toml:"auth"`
	// APIEquivalent names the provider that sells the same models per token. Reports price the requests of a subscription provider with that provider's records, as what they would cost through the API.
	APIEquivalent string `toml:"api_equivalent"`

	Protocol   core.Protocol `toml:"protocol"`
	URL        string        `toml:"base_url"`
	KeyEnv     string        `toml:"api_key_env"`
	KeyCommand string        `toml:"api_key_command"`
	// KeyFile is an internal path to a file containing an API key, populated only from oiu's endpoint.json discovery file for HTTP or HTTPS fallback. It is not a TOML setting.
	KeyFile      string   `toml:"-"`
	ReplayFields []string `toml:"replay_fields"`
}

// Capability is what a settings file can assert about one model in a [models."name"] table. The field layout belongs to the settings schema, because files are decoded into it and "uio settings" lists its leaves; what the fields mean for a run (embedded records, downloaded listings, resolution and prices) belongs to the models package.
type Capability struct {
	// Extends names another model record ("PROVIDER/MODEL") whose fields this record inherits before applying its own overrides.
	Extends     string `toml:"extends" json:"-"`
	ToolSupport string `toml:"tool_support" json:"tool_support"`
	// ImageInput is "supported" when the model reads images: files attached to a prompt and images a command prints. Anything else sends no image.
	ImageInput string `toml:"image_input" json:"image_input"`
	// PDFInput is "supported" when the model reads PDF documents: files attached to a prompt and PDFs a command prints. Anything else sends no document.
	PDFInput string `toml:"pdf_input" json:"pdf_input"`
	// ImageResize names the provider's rule for scaling an image before the model reads it, which sets the size uio shrinks images to and their token estimate. Empty means claude-high, the largest documented size, so an unknown model loses no detail it could read.
	ImageResize string `toml:"image_resize" json:"image_resize"`
	// StructuredOutput is "native" when the protocol and model accept a JSON Schema request field, and "prompt" or empty when --schema travels in the user message instead.
	StructuredOutput string `toml:"structured_output" json:"structured_output"`
	// EditFormat is the apply_patch input format that the guidance shows this model first: "apply_patch" or "search_replace". Empty means search_replace for a Claude model and apply_patch for any other.
	EditFormat string `toml:"edit_format" json:"edit_format"`
	// Compaction is "native" when the provider documents a compaction it returns for the client to replay, which a compacted history then starts with. Empty compacts with uio's text summary alone.
	Compaction string `toml:"compaction" json:"compaction"`
	// Tokenizer names the tokenizer family that limits stated in tokens, such as tools.output_tokens, are counted with. Empty means generic.
	Tokenizer            string            `toml:"tokenizer" json:"tokenizer"`
	Context              int64             `toml:"context_window" json:"context_window"`
	Output               int               `toml:"max_output_tokens" json:"max_output_tokens"`
	Efforts              []string          `toml:"efforts" json:"efforts"`
	EffortMap            map[string]string `toml:"effort_map" json:"effort_map"`
	InputPrice           *float64          `toml:"input_price" json:"input_price"`
	OutputPrice          *float64          `toml:"output_price" json:"output_price"`
	CachePrice           *float64          `toml:"cache_read_price" json:"cache_read_price"`
	Thinking             string            `toml:"thinking" json:"thinking"`
	ToolChoice           string            `toml:"tool_choice" json:"tool_choice"`
	CacheBreakpoints     bool              `toml:"cache_breakpoints" json:"cache_breakpoints"`
	CacheWritePrice      *float64          `toml:"cache_write_price" json:"cache_write_price"`
	CacheWrite1hPrice    *float64          `toml:"cache_write_1h_price" json:"cache_write_1h_price"`
	LongContextThreshold int64             `toml:"long_context_threshold" json:"long_context_threshold"`
	// LongContextCap keeps a run's window at LongContextThreshold, for a model whose higher tier costs so much more that no default should reach it.
	LongContextCap bool `toml:"long_context_cap" json:"long_context_cap"`
	// LongContextInputFactor and LongContextOutputFactor multiply the prices of a request whose input is above LongContextThreshold: the input factor every input price, cache reads and writes included, and the output factor the output price. A threshold without both factors leaves such a request unpriced, because a guessed tier could be far off.
	LongContextInputFactor  *float64 `toml:"long_context_input_factor" json:"long_context_input_factor"`
	LongContextOutputFactor *float64 `toml:"long_context_output_factor" json:"long_context_output_factor"`
	// CacheMinTokens and CacheLifetime describe the provider's prompt cache for this model: the shortest prefix it caches and how long an unused prefix stays cached. They only explain cache misses after the fact, so a missing value stays unknown and the miss is reported as unknown instead of being guessed.
	CacheMinTokens *int64 `toml:"cache_min_tokens" json:"cache_min_tokens"`
	CacheLifetime  *int64 `toml:"cache_lifetime_seconds" json:"cache_lifetime_seconds"`
}

// SandboxSettings are the sandbox.* settings; see the sandbox package.
type SandboxSettings struct {
	Enabled bool `toml:"enabled"`
	// Network is one of NetworkModes.
	Network string `toml:"network"`
	// AllowedDomains are the hosts commands reach in the "proxy" network mode, besides the built-in package registries.
	AllowedDomains []string `toml:"allowed_domains"`
	BuiltinDomains bool     `toml:"-"`
	// AllowLocalhostPorts are TCP ports on loopback (127.0.0.1 / ::1) that sandboxed commands may connect to even when network is off or proxy.
	AllowLocalhostPorts []int `toml:"allow_localhost_ports"`
	// HiddenFiles are patterns of secret files commands may not read or change, besides the built-in .env patterns.
	HiddenFiles        []string `toml:"hidden_files"`
	BuiltinHiddenFiles bool     `toml:"-"`
	// ProtectedPaths are patterns of files and folders commands may not change, besides the built-in ones. EditablePaths are patterns of built-in ones that commands may change after all; only the user's own settings file can set them.
	ProtectedPaths []string `toml:"protected_paths"`
	EditablePaths  []string `toml:"editable_paths"`
	// PassEnv lists environment variable names or glob patterns to forward into sandboxed commands besides the non-secret toolchain defaults.
	PassEnv []string `toml:"pass_env"`
	// ReadPaths and WritePaths add files or folders to what commands may read, or read and write: a toolchain outside the usual folders, or a sibling repository the project builds against. Each is absolute or starts with "~/".
	ReadPaths  []string `toml:"read_paths"`
	WritePaths []string `toml:"write_paths"`
}

// Hidden are the secret files sandboxed commands may not read or change: the built-in .env patterns unless BuiltinHiddenFiles is false, and HiddenFiles.
func (settings SandboxSettings) Hidden() sandbox.Hidden {
	return sandbox.Hidden{Builtin: settings.BuiltinHiddenFiles, Patterns: settings.HiddenFiles}
}

// Options are the sandbox options these settings give for a folder, without the facts that only a run knows, such as its ID and its proxy. The run, uio status and uio doctor all start from them, so they agree about what commands can reach.
func (settings SandboxSettings) Options(workDirectory, dataDirectory string) sandbox.Options {
	// The settings were validated when they were loaded, so an error here cannot happen, and off is the safe reading anyway.
	network, _ := sandbox.ParseNetwork(settings.Network)
	options := sandbox.Options{
		WorkingDirectory:    workDirectory,
		DataDirectory:       dataDirectory,
		Network:             network,
		AllowLocalhostPorts: settings.AllowLocalhostPorts,
		PassEnv:             settings.PassEnv,
		ReadPaths:           expandHomes(settings.ReadPaths),
		WritePaths:          expandHomes(settings.WritePaths),
		Hidden:              settings.Hidden(),
		ProtectedPatterns:   settings.ProtectedPaths,
		EditablePatterns:    settings.EditablePaths,
	}
	if folder, _, err := discovery.GlobalFolder(); err == nil {
		options.SettingsDirectory = folder
		// The skill catalog points the model at global skills by path, so commands must be able to read them, but not the settings beside them.
		options.ReadPaths = append(options.ReadPaths, filepath.Join(folder, "skills"))
	}
	return options
}

// expandHomes expands the leading "~/" of every path.
func expandHomes(paths []string) []string {
	expanded := make([]string, 0, len(paths))
	for _, path := range paths {
		expanded = append(expanded, ExpandHome(path))
	}
	return expanded
}

// Settings is the public TOML schema: exactly what a settings file can contain. What loading learns beyond the files, such as origins, lives in Loaded, and the model catalog lives in the models package, so decoding a file can never set either and editing a file can never write them.
type Settings struct {
	Model     string `toml:"model"`
	Effort    string `toml:"effort"`
	Subagents struct {
		Model  string `toml:"model"`
		Effort string `toml:"effort"`
		// MaxCount bounds the subagents of one run that may be unfinished at the same time.
		MaxCount int `toml:"max_count"`
		// MaxTokens is the billed-token budget all subagents of one run share.
		MaxTokens int64 `toml:"max_tokens"`
	} `toml:"subagents"`
	Tools struct {
		Enabled bool `toml:"enabled"`
		// ApplyPatch gives the model the apply_patch command, which is off by default: its guidance, its place in the command list and its links on PATH.
		ApplyPatch bool `toml:"apply_patch"`
		// BashSession gives the model the bash_session tool, whose scripts share their variables: its declaration and the link on PATH to the command that runs them.
		BashSession bool `toml:"bash_session"`
		// ExecutableHints adds commands to the built-in hint list.
		ExecutableHints []string `toml:"executable_hints"`
		BuiltinHints    bool     `toml:"-"`
		// ParallelResults is "early" or "all": whether a call's result waits for every command of its list or returns once the first one finished.
		ParallelResults string `toml:"-"`
		// MinifyOutput controls how Bash rewrites output the model will not edit, such as pretty-printed JSON, into fewer tokens: "auto", "lossless" or "off". Only the rewritten output is stored.
		MinifyOutput string `toml:"minify_output"`
		// CheckOrder is "parallel", "advice" or "wait": how uio deals with a command that stands after an edit in the same list. It is a trial, which ends when one of the three is chosen.
		CheckOrder string `toml:"check_order"`
		// TimeoutSeconds bounds a command when the model asks for no other timeout.
		TimeoutSeconds int `toml:"timeout_seconds"`
		// MaxParallel bounds the command list of one Bash call. Conversations freeze the value of their first message in the tool schema; a later run enforces its own value.
		MaxParallel int `toml:"max_parallel_commands"`
		// OutputTokens bounds how much of one command's output the model reads.
		OutputTokens int `toml:"output_tokens"`
		// ShrinkImages scales an image down to the size the model reads before it is stored and sent, because the provider would scale it down anyway and the extra pixels only cost upload time and storage.
		ShrinkImages bool `toml:"-"`
	} `toml:"tools"`
	// Sandbox limits what Bash commands can reach; see the sandbox package.
	Sandbox SandboxSettings `toml:"sandbox"`
	Input   struct {
		// References enables @path file reference expansion on every prompt without passing --references.
		References bool `toml:"references"`
	} `toml:"input"`
	Output struct {
		Verbosity string `toml:"verbosity"`
		Theme     string `toml:"theme"`
		// ReasoningSummary asks Responses models for a readable summary of their reasoning, which history --reasoning shows. It is off by default because the summary adds to every stored turn and to the replay that later requests send.
		ReasoningSummary bool `toml:"reasoning_summary"`
	} `toml:"output"`
	Limits    Limits              `toml:"limits"`
	Providers map[string]Endpoint `toml:"providers"`
	// Models holds only what the settings files assert about each model. models.Load replaces it with the full resolved records.
	Models map[string]Capability `toml:"models"`
	Cache  struct {
		TTL string `toml:"-"`
	} `toml:"-"`
	Retention Retention `toml:"retention"`
	// Checks names the project checks that run after a final answer; see Checks.
	Checks Checks `toml:"checks"`
	// Hooks names the commands that run after the model's edits and after each prompt; see Hooks.
	Hooks Hooks `toml:"hooks"`
}

// Checks are the commands uio runs itself after a final answer of a run that changed files. A failing check goes back to the model, at most Attempts times, so the tests cannot be forgotten the way a model can forget to run them.
type Checks struct {
	Commands []string `toml:"commands"`
	Attempts int      `toml:"attempts"`
	// TimeoutSeconds bounds each check on its own. Test suites often run longer than the commands a model runs, so it has its own setting instead of tools.timeout_seconds.
	TimeoutSeconds int `toml:"timeout_seconds"`
}

// Hooks are commands uio runs at two points of a primary run, for work that is not a pass-or-fail check. AfterEdit runs once per batch of file changes, before the checks, so a formatter's changes are checked and can be undone with the run. AfterRun runs once after the run has ended and may not change the project, so it can only observe the outcome.
type Hooks struct {
	AfterEdit []string `toml:"after_edit"`
	AfterRun  []string `toml:"after_run"`
	// TimeoutSeconds bounds each hook on its own; formatters and notifiers are quick, so the default is much shorter than the checks'.
	TimeoutSeconds int `toml:"timeout_seconds"`
}

// maxChecks bounds checks.commands. Each check runs after every final answer that changed files, so a list longer than this is more likely a mistake than a plan.
const maxChecks = 16

// Retention sets how long conversations are kept before cleanup removes them, and how often a prompt may trigger the automatic cleanup.
type Retention struct {
	// InactiveDays counts from a conversation's last turn, named or not, because only a new turn shows that the work is still in use.
	InactiveDays     int `toml:"inactive_days"`
	DeletedDays      int `toml:"deleted_days"`
	AutoCleanupHours int `toml:"-"`
}

// Path is the location of the user settings file inside the global uio folder.
func Path() (string, error) {
	folder, _, err := discovery.GlobalFolder()
	if err != nil {
		return "", err
	}
	return filepath.Join(folder, "config.toml"), nil
}

// Defaults are the built-in settings that every settings file is merged over.
func Defaults() Settings {
	settings := Settings{Model: "openai/gpt-6-sol", Limits: Limits{MaxOutput: 32768, MaxContext: 272000}}
	settings.Subagents.MaxTokens, settings.Subagents.MaxCount = 2000000, 4
	settings.Tools.OutputTokens, settings.Tools.TimeoutSeconds, settings.Tools.MaxParallel = 8192, 300, 8
	settings.Tools.Enabled = true
	settings.Sandbox.Enabled = true
	settings.Sandbox.Network = "off"
	settings.Tools.BashSession = true
	settings.Tools.MinifyOutput = "auto"
	settings.Tools.CheckOrder = "parallel"
	settings.Output.Verbosity = "tools"
	settings.Output.Theme = "terminal"
	settings.Retention = Retention{InactiveDays: 30, DeletedDays: 7}
	settings.Checks = Checks{Attempts: 2, TimeoutSeconds: 600}
	settings.Hooks = Hooks{TimeoutSeconds: 120}
	settings.applyInternalDefaults()
	settings.Providers = defaultProviders()
	// The models package adds the embedded model records, because they are model knowledge rather than settings.
	settings.Models = map[string]Capability{}
	return settings
}

// defaultProviders are the shipped endpoints. Endpoint identity checks call it directly rather than building every default setting.
//
// Gemini uses Google's native Gemini API under /v1beta, which carries thought signatures, thinkingConfig, inlineData media and structured outputs directly without compatibility workarounds.
//
// OpenRouter documents prompt_cache_key as its sticky routing key when a request names no session, which keeps a project's requests on the upstream that holds their cache, so the shipped OpenRouter provider sends it.
func defaultProviders() map[string]Endpoint {
	return map[string]Endpoint{
		"openai":     {Protocol: core.ProtocolResponses, URL: "https://api.openai.com/v1", KeyEnv: "OPENAI_API_KEY"},
		"chatgpt":    {Protocol: core.ProtocolResponses, URL: "https://api.openai.com/v1", ModelListing: "disabled", Auth: AuthChatGPT, APIEquivalent: "openai"},
		"openrouter": {Protocol: core.ProtocolChat, URL: "https://openrouter.ai/api/v1", KeyEnv: "OPENROUTER_API_KEY", ModelListing: "openrouter", Chat: ChatSettings{EffortParameter: "openrouter", CacheKey: "standard"}, ReplayFields: []string{"reasoning_details"}},
		"anthropic":  {Protocol: core.ProtocolAnthropic, URL: "https://api.anthropic.com/v1", KeyEnv: "ANTHROPIC_API_KEY", ModelListing: "anthropic"},
		"gemini":     {Protocol: core.ProtocolGemini, URL: "https://generativelanguage.googleapis.com/v1beta", KeyEnv: "GEMINI_API_KEY", ModelListing: "gemini"},
	}
}

// ProfileKind classifies an endpoint: "subscription" and "routed" for the shipped endpoints whose billing or routing differs from a plain API, "api" for the other shipped endpoints, and "custom" for any endpoint whose address or protocol was changed. Records, prices and downloaded listings only apply to the kind of endpoint they describe. The kind follows the endpoint's settings, so a provider that changes how it signs in or lists models changes kind with it.
func ProfileKind(provider string, endpoint Endpoint) string {
	original := defaultProviders()[provider]
	if original.URL == "" || original.Protocol != endpoint.Protocol || strings.TrimRight(original.URL, "/") != strings.TrimRight(endpoint.URL, "/") {
		return "custom"
	}
	switch {
	case endpoint.Auth == AuthChatGPT:
		return "subscription"
	case endpoint.ModelListing == "openrouter":
		return "routed"
	default:
		return "api"
	}
}

// Preview reports whether a provider is a built-in one in preview: Gemini and the ChatGPT subscription carry the most special cases, and both behaved unreliably in live checks, so their behavior is not part of the stability promise yet. A custom endpoint that reuses one of those names is the user's own, so it is not in preview.
func Preview(provider string, endpoint Endpoint) bool {
	return (provider == "gemini" || provider == "chatgpt") && ProfileKind(provider, endpoint) != "custom"
}

// Load reads the user settings file without a project file.
func Load() (Loaded, error) { return LoadProject("") }

// ValidateProviders catches mistakes in unused provider records before a later run relies on them. Model records are checked by the models package once the catalog is resolved.
func (settings Settings) ValidateProviders() error {
	for name, endpoint := range settings.Providers {
		if name == "" || strings.ContainsAny(name, "/ \t\r\n") {
			return fmt.Errorf("invalid provider name %q", name)
		}
		var missing []string
		if endpoint.Protocol == "" {
			missing = append(missing, "protocol")
		}
		if endpoint.URL == "" {
			missing = append(missing, "base_url")
		}
		if len(missing) > 0 {
			return missingProviderFields(name, missing)
		}
		if !slices.Contains(protocols, string(endpoint.Protocol)) {
			return fmt.Errorf("provider %s: unsupported protocol %q; use %s", name, endpoint.Protocol, choiceList(protocols))
		}
		if _, err := baseurl.Parse(endpoint.URL); err != nil {
			return fmt.Errorf("provider %s: %w", name, err)
		}
		for _, character := range endpoint.KeyEnv {
			if (character < 'A' || character > 'Z') && (character < 'a' || character > 'z') && (character < '0' || character > '9') && character != '_' {
				return fmt.Errorf("provider %s: invalid api_key_env name", name)
			}
		}
		if !slices.Contains(modelListings, endpoint.ModelListing) {
			return fmt.Errorf("provider %s: model_listing must be %s", name, choiceList(modelListings))
		}
		if !slices.Contains(auths, endpoint.Auth) {
			return fmt.Errorf("provider %s: auth must be %s", name, choiceList(auths))
		}
		// The ChatGPT sign-in is a token for OpenAI's own service, so it must never be sent to another address.
		if endpoint.Auth == AuthChatGPT && (endpoint.URL != "https://api.openai.com/v1" || endpoint.Protocol != core.ProtocolResponses) {
			return fmt.Errorf("provider %s: auth chatgpt requires the official public Responses endpoint", name)
		}
		if _, ok := settings.Providers[endpoint.APIEquivalent]; endpoint.APIEquivalent != "" && !ok {
			return fmt.Errorf("provider %s: api_equivalent names the unknown provider %q", name, endpoint.APIEquivalent)
		}
		if err := validateChat(name, endpoint); err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, field := range endpoint.ReplayFields {
			// Transport-owned fields cannot be replay extras, because that would change tool or message semantics.
			if field == "" || seen[field] || field == "role" || field == "content" || field == "tool_calls" || field == "tool_call_id" {
				return fmt.Errorf("provider %s: invalid or duplicate replay field %q", name, field)
			}
			seen[field] = true
		}
	}
	return nil
}

// validateChat checks the options of the Chat Completions protocol, which only a provider of that protocol may set.
func validateChat(name string, endpoint Endpoint) error {
	chat := endpoint.Chat
	if !slices.Contains(unreportedCaches, chat.UnreportedCache) {
		return fmt.Errorf("provider %s: chat unreported_cache must be %s", name, choiceList(unreportedCaches))
	}
	if endpoint.Protocol != core.ProtocolChat && (chat.OutputTokenField != "" || chat.EffortParameter != "" || chat.CacheKey != "" || chat.DocumentPart != "" || chat.UnreportedCache != "" || chat.IncludeUsage != nil || chat.ParallelToolCalls != nil) {
		return fmt.Errorf("provider %s: chat options require openai-chat", name)
	}
	if !slices.Contains(outputTokenFields, chat.OutputTokenField) {
		return fmt.Errorf("provider %s: chat output_token_field must be %s", name, choiceList(outputTokenFields))
	}
	if !slices.Contains(effortParameters, chat.EffortParameter) {
		return fmt.Errorf("provider %s: chat effort_parameter must be %s", name, choiceList(effortParameters))
	}
	if !slices.Contains(cacheKeys, chat.CacheKey) {
		return fmt.Errorf("provider %s: chat cache_key must be standard or disabled", name)
	}
	if !slices.Contains(documentParts, chat.DocumentPart) {
		return fmt.Errorf("provider %s: chat document_part must be %s", name, choiceList(documentParts))
	}
	return nil
}

// missingProviderFields names the fields a provider record still needs. Every write validates the whole file, so a record must be created with all of them in one "uio settings set", and the error shows how.
func missingProviderFields(name string, missing []string) error {
	example := "uio settings set"
	for _, field := range missing {
		value := "openai-chat"
		if field == "base_url" {
			value = "http://localhost:8000/v1"
		}
		example += fmt.Sprintf(" providers.%s.%s %s", name, field, value)
	}
	return fmt.Errorf("provider %s is missing %s; set them together, for example: %s", name, strings.Join(missing, " and "), example)
}

// ValidateLimits rejects settings that cannot bound a run safely: scalar settings outside the bounds and choices of the settings table, and fixed limits lowered to nothing.
func (settings Settings) ValidateLimits() error {
	if err := validateScalars(settings); err != nil {
		return err
	}
	if err := validateHints(settings.Tools.ExecutableHints); err != nil {
		return err
	}
	if err := validateSandboxPaths(settings.Sandbox.ReadPaths, settings.Sandbox.WritePaths); err != nil {
		return err
	}
	if err := validateDomains(settings.Sandbox.AllowedDomains); err != nil {
		return err
	}
	if err := validatePassEnv(settings.Sandbox.PassEnv); err != nil {
		return err
	}
	if err := validateLocalhostPorts(settings.Sandbox.AllowLocalhostPorts); err != nil {
		return err
	}
	for _, list := range []struct {
		key      string
		patterns []string
		check    func(string) error
	}{
		{"sandbox.hidden_files", settings.Sandbox.HiddenFiles, sandbox.CheckHiddenPattern},
		{"sandbox.protected_paths", settings.Sandbox.ProtectedPaths, sandbox.CheckProtectedPattern},
		{"sandbox.editable_paths", settings.Sandbox.EditablePaths, sandbox.CheckEditablePattern},
	} {
		// The user's list and a project's are combined before this check, so lists that are too long together are refused rather than cut.
		if len(list.patterns) > maxSandboxPaths {
			return fmt.Errorf("%s allows at most %d patterns", list.key, maxSandboxPaths)
		}
		for _, pattern := range list.patterns {
			if err := list.check(pattern); err != nil {
				return err
			}
		}
	}
	if len(settings.Checks.Commands) > maxChecks {
		return fmt.Errorf("checks.commands allows at most %d commands", maxChecks)
	}
	for _, list := range []struct {
		key      string
		commands []string
	}{{"hooks.after_edit", settings.Hooks.AfterEdit}, {"hooks.after_run", settings.Hooks.AfterRun}} {
		if len(list.commands) > maxChecks {
			return fmt.Errorf("%s allows at most %d commands", list.key, maxChecks)
		}
		for _, command := range list.commands {
			if strings.TrimSpace(command) == "" {
				return fmt.Errorf("%s may not hold an empty command", list.key)
			}
		}
	}
	for _, command := range settings.Checks.Commands {
		if strings.TrimSpace(command) == "" {
			return errors.New("checks.commands may not hold an empty command")
		}
	}
	limits := settings.Limits
	if limits.InputBytes <= 0 || limits.ToolStore <= 0 || limits.ToolTotal <= 0 || limits.ResponseBytes <= 0 || limits.Instructions <= 0 {
		return errors.New("fixed limits must be positive")
	}
	for _, limit := range []int{limits.InputBytes, limits.ToolStore, limits.Instructions} {
		if limit > MaxLimit {
			return fmt.Errorf("fixed limit exceeds %d", MaxLimit)
		}
	}
	return nil
}

// validateHints applies the executable hint constraints that Registry publishes, so a hint list is accepted exactly as documented.
func validateHints(hints []string) error {
	if len(hints) > maxHints {
		return fmt.Errorf("tools.executable_hints allows at most %d names", maxHints)
	}
	seen := map[string]bool{}
	for _, name := range hints {
		if len(name) < 1 || len(name) > maxHintBytes || name == "." || name == ".." || name[0] == '-' || seen[name] {
			return errors.New("invalid or duplicate executable hint")
		}
		for _, character := range name {
			if (character < 'a' || character > 'z') && (character < 'A' || character > 'Z') && (character < '0' || character > '9') && !strings.ContainsRune(hintPunctuation, character) {
				return errors.New("executable hints must be ASCII executable names")
			}
		}
		seen[name] = true
	}
	return nil
}

// maxSandboxPaths bounds each sandbox path list, because every path becomes a rule the kernel checks on each file access.
const maxSandboxPaths = 64

// validateDomains accepts host names and "*." followed by a domain with at least two labels, so a pattern such as "*" or "*.com" cannot open the whole network by accident.
func validateDomains(domains []string) error {
	if len(domains) > maxSandboxPaths {
		return fmt.Errorf("sandbox.allowed_domains allows at most %d hosts", maxSandboxPaths)
	}
	for _, domain := range domains {
		name, wildcard := strings.CutPrefix(domain, "*.")
		valid := name != "" && !strings.ContainsAny(name, "*/:@ ") && !strings.HasPrefix(name, ".") && !strings.HasSuffix(name, ".")
		if wildcard && !strings.Contains(name, ".") {
			valid = false
		}
		if !valid {
			return fmt.Errorf("sandbox.allowed_domains: %q is not a host name or *.domain", domain)
		}
	}
	return nil
}

// validatePassEnv accepts non-empty environment variable names or filepath.Match glob patterns without '=' or whitespace.
func validatePassEnv(patterns []string) error {
	if len(patterns) > maxSandboxPaths {
		return fmt.Errorf("sandbox.pass_env allows at most %d patterns", maxSandboxPaths)
	}
	for _, pattern := range patterns {
		if pattern == "" || strings.ContainsAny(pattern, "=\x00 \t\r\n") {
			return fmt.Errorf("sandbox.pass_env: %q is not a valid environment variable name or glob pattern", pattern)
		}
		if _, err := filepath.Match(pattern, "PROBE"); err != nil {
			return fmt.Errorf("sandbox.pass_env: %q has invalid glob syntax: %w", pattern, err)
		}
	}
	return nil
}

// validateLocalhostPorts accepts distinct TCP port numbers in 1..65535.
func validateLocalhostPorts(ports []int) error {
	if len(ports) > maxSandboxPaths {
		return fmt.Errorf("sandbox.allow_localhost_ports allows at most %d ports", maxSandboxPaths)
	}
	for _, port := range ports {
		if port < 1 || port > 65535 {
			return fmt.Errorf("sandbox.allow_localhost_ports: port %d must be between 1 and 65535", port)
		}
	}
	return nil
}

// validateSandboxPaths accepts absolute paths and paths below the home folder. A relative path would depend on the folder uio starts in, so the same setting could open different folders on different runs.
func validateSandboxPaths(lists ...[]string) error {
	for _, paths := range lists {
		if len(paths) > maxSandboxPaths {
			return fmt.Errorf("sandbox.read_paths and sandbox.write_paths allow at most %d paths each", maxSandboxPaths)
		}
		for _, path := range paths {
			if !filepath.IsAbs(path) && !strings.HasPrefix(path, "~/") {
				return fmt.Errorf("sandbox path %q must be absolute or start with ~/", path)
			}
		}
	}
	return nil
}

// LoosenedSandbox describes each sandbox setting that the project's settings file loosens, one phrase each. A cloned repository can ship that file, so the trust question shows these before the user lets commands run there.
func (loaded Loaded) LoosenedSandbox() []string {
	project := loaded.Layers["project_config"]
	var loosened []string
	if enabled, ok := project["sandbox.enabled"].(bool); ok && !enabled {
		loosened = append(loosened, "turns the shell sandbox off (sandbox.enabled = false)")
	}
	switch project["sandbox.network"] {
	case "on":
		loosened = append(loosened, "lets commands use the network (sandbox.network = \"on\")")
	case "proxy":
		loosened = append(loosened, "lets commands reach package registries through a proxy (sandbox.network = \"proxy\")")
	}
	if domains, ok := project["sandbox.allowed_domains"].([]any); ok && len(domains) > 0 {
		var names []string
		for _, domain := range domains {
			names = append(names, fmt.Sprint(domain))
		}
		loosened = append(loosened, "lets commands reach "+strings.Join(names, ", ")+" in proxy mode (sandbox.allowed_domains)")
	}
	if ports := projectIntList(project["sandbox.allow_localhost_ports"]); len(ports) > 0 {
		names := make([]string, len(ports))
		for index, port := range ports {
			names[index] = fmt.Sprint(port)
		}
		loosened = append(loosened, "lets commands reach localhost TCP ports "+strings.Join(names, ", ")+" (sandbox.allow_localhost_ports)")
	}
	if passEnv := projectList(project["sandbox.pass_env"]); len(passEnv) > 0 {
		loosened = append(loosened, "passes environment variables "+strings.Join(passEnv, ", ")+" (sandbox.pass_env)")
	}
	for _, setting := range []struct{ key, phrase string }{{"sandbox.read_paths", "lets commands read"}, {"sandbox.write_paths", "lets commands read and write"}} {
		var paths []string
		switch list := project[setting.key].(type) {
		case []any:
			for _, path := range list {
				paths = append(paths, fmt.Sprint(path))
			}
		case []string:
			paths = list
		}
		if len(paths) > 0 {
			loosened = append(loosened, setting.phrase+" "+strings.Join(paths, ", ")+" ("+setting.key+")")
		}
	}
	return loosened
}

// ProjectChecks describes the check commands the project's settings file adds, as one phrase, or returns nil when it adds none. uio runs them itself after the model's answers, so the trust question shows them next to the sandbox settings the file loosens.
func (loaded Loaded) ProjectChecks() []string {
	var phrases []string
	if commands := projectList(loaded.Layers["project_config"]["checks.commands"]); len(commands) > 0 {
		phrases = append(phrases, "runs these commands after each answer that changed files: "+strings.Join(commands, "; ")+" (checks.commands)")
	}
	// Hooks run commands too, so a project that adds them must be confirmed the same way.
	for _, hook := range []struct{ key, when string }{{"hooks.after_edit", "after the model's edits"}, {"hooks.after_run", "after each prompt"}} {
		if added := projectList(loaded.Layers["project_config"][hook.key]); len(added) > 0 {
			phrases = append(phrases, "runs these commands "+hook.when+": "+strings.Join(added, "; ")+" ("+hook.key+")")
		}
	}
	return phrases
}

// projectList reads a list of commands from a settings layer, which can hold it as decoded TOML or as a Go list.
func projectList(value any) []string {
	switch list := value.(type) {
	case []any:
		var commands []string
		for _, command := range list {
			commands = append(commands, fmt.Sprint(command))
		}
		return commands
	case []string:
		return list
	}
	return nil
}

// projectIntList reads a list of integers from a settings layer, which can hold decoded TOML ([]any of int64/int) or a Go []int.
func projectIntList(value any) []int {
	switch list := value.(type) {
	case []any:
		var numbers []int
		for _, item := range list {
			switch typed := item.(type) {
			case int64:
				numbers = append(numbers, int(typed))
			case int:
				numbers = append(numbers, typed)
			case float64:
				numbers = append(numbers, int(typed))
			}
		}
		return numbers
	case []int:
		return list
	}
	return nil
}

// ExpandHome replaces a leading "~/" with the user's home folder, as a shell would.
func ExpandHome(path string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	return path
}

// applyInternalDefaults sets the fixed safety bounds and non-public setting defaults after decoding a TOML tree, because fields marked toml:"-" decode as zero values.
func (settings *Settings) applyInternalDefaults() {
	settings.Limits.applyInternalLimits()
	settings.Sandbox.BuiltinDomains = true
	settings.Sandbox.BuiltinHiddenFiles = true
	settings.Tools.ParallelResults = "early"
	settings.Tools.ShrinkImages = true
	settings.Tools.BuiltinHints = true
	settings.Retention.AutoCleanupHours = 24
}

// applyInternalLimits sets the fixed safety bounds. A build with the uio_test tag lets the tests lower them; see lowerTestLimits.
func (limits *Limits) applyInternalLimits() {
	limits.InputBytes, limits.ToolStore, limits.ToolTotal, limits.OutputFiles, limits.Instructions, limits.ResponseBytes, limits.Skills = 1<<20, 256<<10, 16<<20, 256<<20, 64<<10, 8<<20, 100
	lowerTestLimits(limits)
}
