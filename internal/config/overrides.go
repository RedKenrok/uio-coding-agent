package config

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// Overrides are the choices made on the command line for one invocation. A nil field was not given, which differs from an explicit empty value: "--effort ”" selects the provider default instead of inheriting the configured effort.
type Overrides struct {
	Model          *string
	Effort         *string
	SubagentModel  *string
	SubagentEffort *string
	MaxSteps       *int
	Timeout        *int
	MaxTokens      *int64
	// Verbosity is empty when no verbosity flag was given.
	Verbosity string
	// Tools and NoTools are --tools and --no-tools. At most one is set.
	Tools   bool
	NoTools bool
	// Network overrides sandbox.network: "proxy" for bare --network, or an explicit mode such as "on" for --network=on.
	Network string
	// Set holds the KEY=VALUE overrides from --set flags.
	Set []string
}

// Empty reports whether no command-line overrides were supplied.
func (overrides Overrides) Empty() bool {
	return overrides.Model == nil && overrides.Effort == nil && overrides.SubagentModel == nil && overrides.SubagentEffort == nil &&
		overrides.MaxSteps == nil && overrides.Timeout == nil && overrides.MaxTokens == nil &&
		overrides.Verbosity == "" && !overrides.Tools && !overrides.NoTools && overrides.Network == "" && len(overrides.Set) == 0
}

// Override layers the environment and then command-line overrides over the loaded files, for a command that does not continue a conversation.
func (loaded *Loaded) Override(overrides Overrides) error {
	return loaded.ResolveSettings(nil, overrides)
}

// ResolveSettings is the one place that puts the sources of a setting in order. The built-in defaults and the settings files are already loaded. The environment, the start values of the conversation and the flags of this command follow, and each one wins over those before it. The limits of a root run come last. Every origin is recorded, so "uio settings" can explain where a value came from.
func (loaded *Loaded) ResolveSettings(start []core.StartValue, overrides Overrides) error {
	overrideTestModel(loaded)
	// A bare --model names a model of the configured provider, so the default provider is taken from the files and environment before the flag replaces the model.
	loaded.DefaultProvider, _, _ = strings.Cut(loaded.Model, "/")
	if loaded.Providers[loaded.DefaultProvider].Protocol == "" {
		loaded.DefaultProvider = "openai"
	}
	if err := loaded.overrideEnvironment(); err != nil {
		return err
	}
	for _, value := range start {
		// Another version of uio can have stored a setting that this one does not know. Refusing it would close the conversation for good, so it is skipped with a warning.
		if err := loaded.assign(value, "conversation_start"); err != nil {
			loaded.Warnings = append(loaded.Warnings, fmt.Sprintf("skipped the start value %s of this conversation: %v", value.Key, err))
		}
	}
	assignments, err := overrides.assignments()
	if err != nil {
		return err
	}
	for _, value := range assignments {
		if err := loaded.assign(value, "flag"); err != nil {
			return err
		}
	}
	for _, choice := range []struct {
		key, flag string
		target    *string
		value     *string
	}{
		{"model", "--model", &loaded.Model, overrides.Model},
		{"effort", "--effort", &loaded.Effort, overrides.Effort},
		{"subagents.model", "--subagent-model", &loaded.Subagents.Model, overrides.SubagentModel},
		{"subagents.effort", "--subagent-effort", &loaded.Subagents.Effort, overrides.SubagentEffort},
	} {
		if choice.value != nil {
			*choice.target = *choice.value
			loaded.Mark(choice.key, "flag", choice.flag)
		}
	}
	loaded.limitToRootSandbox()
	if err := loaded.ValidateProviders(); err != nil {
		return err
	}
	return loaded.ValidateLimits()
}

// limitToRootSandbox undoes what the start values and flags of a subagent widened in the sandbox of its root run. Only a stricter network than the root's stays.
func (loaded *Loaded) limitToRootSandbox() {
	if enabled, known := loaded.rootSandbox["sandbox.enabled"].(bool); !known || !enabled {
		return
	}
	network, origin := loaded.Sandbox.Network, loaded.Origins["sandbox.network"]
	loaded.applyRootSandbox()
	if chosen := slices.Index(NetworkModes, network); chosen >= 0 && chosen < slices.Index(NetworkModes, loaded.Sandbox.Network) {
		loaded.Sandbox.Network = network
		loaded.Origins["sandbox.network"] = origin
	}
}

// assignments lists the settings that --set and the flags with a setting of their own choose, in the order that decides which one wins: a later value replaces an earlier one with the same key. The model and effort flags are not part of it, because an empty value of those has a meaning of its own. Unknown keys and invalid values are refused.
func (overrides Overrides) assignments() ([]core.StartValue, error) {
	var values []core.StartValue
	for _, entry := range overrides.Set {
		value, err := parseSet(entry)
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	add := func(key string, value any, flag string) {
		values = append(values, core.StartValue{Key: key, Value: value, Flag: flag})
	}
	if overrides.MaxSteps != nil {
		add("limits.max_steps", int64(*overrides.MaxSteps), "--max-steps")
	}
	if overrides.Timeout != nil {
		add("limits.timeout_seconds", int64(*overrides.Timeout), "--timeout")
	}
	if overrides.MaxTokens != nil {
		add("limits.max_tokens", *overrides.MaxTokens, "--max-tokens")
	}
	if overrides.Tools {
		add("tools.enabled", true, "--tools")
	}
	if overrides.NoTools {
		add("tools.enabled", false, "--no-tools")
	}
	if overrides.Network != "" {
		add("sandbox.network", overrides.Network, "--network")
	}
	if overrides.Verbosity != "" {
		add("output.verbosity", overrides.Verbosity, "--"+overrides.Verbosity)
	}
	return values, nil
}

// parseSet reads one KEY=VALUE entry of --set.
func parseSet(entry string) (core.StartValue, error) {
	rawKey, rawValue, ok := strings.Cut(entry, "=")
	if !ok || strings.TrimSpace(rawKey) == "" {
		return core.StartValue{}, fmt.Errorf("invalid --set %q; expected KEY=VALUE", entry)
	}
	parts, err := ParseKey(strings.TrimSpace(rawKey))
	if err != nil {
		return core.StartValue{}, err
	}
	canonical := Key(parts)
	literal, err := Encode(canonical, rawValue)
	if err != nil {
		return core.StartValue{}, err
	}
	value, err := Literal(canonical, literal)
	return core.StartValue{Key: canonical, Value: value, Flag: "--set"}, err
}

// StartValues returns the settings that these flags give a conversation when they start it, one value per key. secret names the keys whose value is not kept, because it can hold a secret: an api_key_command. The four model and effort settings are left out, because the conversation keeps those choices until another prompt changes them. So are the retention settings: cleanup removes other conversations, so one conversation must not decide about it again and again.
func (overrides Overrides) StartValues() (values []core.StartValue, secret []string, err error) {
	assignments, err := overrides.assignments()
	if err != nil {
		return nil, nil, err
	}
	for _, value := range assignments {
		parts, err := ParseKey(value.Key)
		if err != nil {
			return nil, nil, err
		}
		if parts[0] == "retention" || choiceKeys[value.Key] {
			continue
		}
		if parts[0] == "providers" && parts[len(parts)-1] == "api_key_command" {
			if !slices.Contains(secret, value.Key) {
				secret = append(secret, value.Key)
			}
			continue
		}
		values = slices.DeleteFunc(values, func(earlier core.StartValue) bool { return earlier.Key == value.Key })
		values = append(values, value)
	}
	return values, secret, nil
}

// choiceKeys are the settings that a conversation keeps until another prompt changes them. Each has a flag of its own.
var choiceKeys = map[string]bool{"model": true, "effort": true, "subagents.model": true, "subagents.effort": true}

// PromoteChoices makes --set of a model or effort setting the same as its flag, so both change what the conversation keeps. The flag itself wins, as it does for every other setting. An entry that cannot be read stays in Set, where applying it reports the error.
func (overrides *Overrides) PromoteChoices() {
	chosen := map[string]*string{}
	overrides.Set = slices.DeleteFunc(slices.Clone(overrides.Set), func(entry string) bool {
		value, err := parseSet(entry)
		if err != nil || !choiceKeys[value.Key] {
			return false
		}
		text, ok := value.Value.(string)
		if ok {
			chosen[value.Key] = &text
		}
		return ok
	})
	for key, target := range map[string]**string{"model": &overrides.Model, "effort": &overrides.Effort, "subagents.model": &overrides.SubagentModel, "subagents.effort": &overrides.SubagentEffort} {
		if *target == nil {
			*target = chosen[key]
		}
	}
}

// assign sets one value of a flag or of the start of the conversation, and records kind as its origin.
func (loaded *Loaded) assign(value core.StartValue, kind string) error {
	parts, err := ParseKey(value.Key)
	if err != nil {
		return err
	}
	canonical := Key(parts)
	literal := literalOf(value.Value)
	decoded, err := Literal(canonical, literal)
	if err != nil {
		return err
	}
	if err := toml.Unmarshal([]byte(canonical+" = "+literal+"\n"), &loaded.Settings); err != nil {
		return fmt.Errorf("--set %s: %w", canonical, err)
	}
	loaded.Mark(canonical, kind, value.Flag)
	if _, isScalar := scalar(canonical); !isScalar {
		loaded.Layers[kind][canonical] = decoded
	}
	return nil
}

// literalOf writes a decoded setting value as a TOML literal. The value can also come from stored JSON, where every number is a floating-point number, so a whole number is written as an integer.
func literalOf(value any) string {
	switch typed := value.(type) {
	case string:
		return quoteText(typed)
	case []any:
		items := make([]string, 0, len(typed))
		for _, item := range typed {
			items = append(items, literalOf(item))
		}
		return "[" + strings.Join(items, ", ") + "]"
	case map[string]any:
		entries := make([]string, 0, len(typed))
		for _, name := range slices.Sorted(maps.Keys(typed)) {
			entries = append(entries, quoteText(name)+" = "+literalOf(typed[name]))
		}
		return "{" + strings.Join(entries, ", ") + "}"
	}
	return core.StartValueText(value)
}

// overrideEnvironment applies UIO_TOOLS, the only variable that changes a setting. Bash sets it for a uio that a run's command starts. It is checked here because it bypasses the settings file validation.
func (loaded *Loaded) overrideEnvironment() error {
	text, ok := os.LookupEnv("UIO_TOOLS")
	if !ok {
		return nil
	}
	if text != "0" && text != "1" && text != "true" && text != "false" {
		return errors.New("invalid UIO_TOOLS")
	}
	loaded.Tools.Enabled = text == "1" || text == "true"
	loaded.Mark("tools.enabled", "environment", "UIO_TOOLS")
	return nil
}

// Quiet reports whether progress output is limited to the final answer.
func (settings Settings) Quiet() bool {
	return settings.Output.Verbosity == "quiet"
}

// Verbose reports whether timings, traces and full commands are shown.
func (settings Settings) Verbose() bool { return settings.Output.Verbosity == "verbose" }
