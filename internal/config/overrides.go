package config

import (
	"errors"
	"fmt"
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
	NoTools   bool
	// Network overrides sandbox.network for one prompt: "proxy" for bare --network, or an explicit mode such as "on" for --network=on.
	Network string
	// Set holds KEY=VALUE overrides from --set flags, applied for this run only.
	Set []string
}

// Empty reports whether no command-line overrides were supplied.
func (overrides Overrides) Empty() bool {
	return overrides.Model == nil && overrides.Effort == nil && overrides.SubagentModel == nil && overrides.SubagentEffort == nil &&
		overrides.MaxSteps == nil && overrides.Timeout == nil && overrides.MaxTokens == nil &&
		overrides.Verbosity == "" && !overrides.NoTools && overrides.Network == "" && len(overrides.Set) == 0
}

// Override layers the environment and then command-line overrides over the loaded files, recording each origin so "uio settings" can explain where a value came from.
func (loaded *Loaded) Override(overrides Overrides) error {
	choices := []struct {
		key, flag string
		target    *string
		value     *string
	}{
		{"model", "--model", &loaded.Model, overrides.Model},
		{"effort", "--effort", &loaded.Effort, overrides.Effort},
		{"subagents.model", "--subagent-model", &loaded.Subagents.Model, overrides.SubagentModel},
		{"subagents.effort", "--subagent-effort", &loaded.Subagents.Effort, overrides.SubagentEffort},
	}
	overrideTestModel(loaded)
	// A bare --model names a model of the configured provider, so the default provider is taken from the files and environment before the flag replaces the model.
	loaded.DefaultProvider, _, _ = strings.Cut(loaded.Model, "/")
	if loaded.Providers[loaded.DefaultProvider].Protocol == "" {
		loaded.DefaultProvider = "openai"
	}
	loaded.sandboxBeforeFlags = nil
	if overrides.Network != "" || len(overrides.Set) > 0 {
		loaded.sandboxBeforeFlags = loaded.SandboxValues()
	}
	if err := loaded.applySetOverrides(overrides.Set); err != nil {
		return err
	}
	for _, choice := range choices {
		if choice.value != nil {
			*choice.target = *choice.value
			loaded.Mark(choice.key, "flag", choice.flag)
		}
	}
	if err := loaded.overrideLimits(overrides); err != nil {
		return err
	}
	loaded.limitToRootSandbox()
	if overrides.Verbosity != "" {
		loaded.Output.Verbosity = overrides.Verbosity
		loaded.Mark("output.verbosity", "flag", "--"+overrides.Verbosity)
	}
	if err := loaded.ValidateProviders(); err != nil {
		return err
	}
	return loaded.ValidateLimits()
}

// limitToRootSandbox undoes what the flags of a subagent widened in the sandbox of its root run. Only a stricter network than the root's stays.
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

// SandboxBeforeFlags returns the sandbox.* values from before the command-line flags when a flag may have changed them, and nil otherwise. A conversation pins these, because a flag counts for one run only.
func (loaded Loaded) SandboxBeforeFlags() map[string]any { return loaded.sandboxBeforeFlags }

// applySetOverrides parses and applies --set KEY=VALUE overrides for this invocation only. Unknown keys and invalid literals are refused.
func (loaded *Loaded) applySetOverrides(entries []string) error {
	if len(entries) == 0 {
		return nil
	}
	if loaded.Origins == nil {
		loaded.Origins = map[string]core.SettingOrigin{}
	}
	if loaded.Layers == nil {
		loaded.Layers = map[string]map[string]any{}
	}
	if loaded.Layers["flag"] == nil {
		loaded.Layers["flag"] = map[string]any{}
	}
	for _, entry := range entries {
		rawKey, rawValue, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(rawKey) == "" {
			return fmt.Errorf("invalid --set %q; expected KEY=VALUE", entry)
		}
		parts, err := ParseKey(strings.TrimSpace(rawKey))
		if err != nil {
			return err
		}
		canonical := Key(parts)
		literal, err := Encode(canonical, rawValue)
		if err != nil {
			return err
		}
		snippet := canonical + " = " + literal + "\n"
		if err := toml.Unmarshal([]byte(snippet), &loaded.Settings); err != nil {
			return fmt.Errorf("--set %s: %w", canonical, err)
		}
		if _, isScalar := scalar(canonical); isScalar {
			loaded.Mark(canonical, "flag", "--set")
		} else {
			decoded, _ := Literal(canonical, literal)
			loaded.Layers["flag"][canonical] = decoded
			loaded.Origins[canonical] = core.SettingOrigin{Kind: "flag", Key: canonical, Detail: "--set"}
		}
	}
	return nil
}

// overrideLimits applies the numeric and tool overrides, first from the environment and then from flags, so a flag always wins. UIO_TOOLS is the only variable: Bash sets it for a uio that a run's command starts, and it is range checked here because it bypasses the settings file validation.
func (loaded *Loaded) overrideLimits(overrides Overrides) error {
	if text, ok := os.LookupEnv("UIO_TOOLS"); ok {
		if text != "0" && text != "1" && text != "true" && text != "false" {
			return errors.New("invalid UIO_TOOLS")
		}
		loaded.Tools.Enabled = text == "1" || text == "true"
		loaded.Mark("tools.enabled", "environment", "UIO_TOOLS")
	}
	if overrides.MaxSteps != nil {
		loaded.Limits.MaxSteps = *overrides.MaxSteps
		loaded.Mark("limits.max_steps", "flag", "command line")
	}
	if overrides.Timeout != nil {
		loaded.Limits.RunTimeout = *overrides.Timeout
		loaded.Mark("limits.timeout_seconds", "flag", "command line")
	}
	if overrides.MaxTokens != nil {
		loaded.Limits.TokenBudget = *overrides.MaxTokens
		loaded.Mark("limits.max_tokens", "flag", "command line")
	}
	if overrides.NoTools {
		loaded.Tools.Enabled = false
		loaded.Mark("tools.enabled", "flag", "command line")
	}
	if overrides.Network != "" {
		loaded.Sandbox.Network = overrides.Network
		loaded.Mark("sandbox.network", "flag", "--network")
	}
	return nil
}

// Quiet reports whether progress output is limited to the final answer.
func (settings Settings) Quiet() bool {
	return settings.Output.Verbosity == "quiet"
}

// Verbose reports whether timings, traces and full commands are shown.
func (settings Settings) Verbose() bool { return settings.Output.Verbosity == "verbose" }
