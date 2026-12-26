package config

import (
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/discovery"
)

// Loaded is the settings one invocation runs with: the decoded files merged over the built-in defaults, plus what loading learned on the way. Settings holds only the TOML schema, so code that needs where a value came from takes Loaded. The model catalog that these settings select is resolved by the models package on top of Loaded.
type Loaded struct {
	Settings
	// Path is the user settings file and ProjectPath the selected project file, empty when no project file is selected. Either file may not exist yet.
	Path        string
	ProjectPath string
	// ProjectHash is the SHA-256 of the project file's bytes as loaded, in hex, or empty without a project file. Trust in a project file is recorded with this hash, so a changed file asks again.
	ProjectHash string
	// CommandsPath and CommandsHash name a project file whose checks and hooks a conversation that pinned no project file adopted (see AdoptCommands), empty otherwise.
	CommandsPath string
	CommandsHash string
	// Layers holds each source's values by flattened key: "builtin", the two files, and the environment, flags, conversation and root run that Mark records. A key is set when any layer other than "builtin" holds it, even with an empty value.
	Layers map[string]map[string]any
	// Origins names the source of each key's effective value, for "uio settings".
	Origins   map[string]core.SettingOrigin
	Discovery *discovery.Paths
	// DefaultProvider resolves a model given without a provider. Override takes it from the files and environment before a --model flag can replace the configured model.
	DefaultProvider string
	// Warnings name the keys of the settings files that this version renamed or does not know, which loading changed instead of refusing the file.
	Warnings []string
	// files keeps each settings file as decoded, so the model assertions it makes can be read by name instead of parsing every flattened key again.
	files map[string]map[string]any
	// sandboxBeforeFlags holds the sandbox.* values that Override found, when a flag may have changed them (see SandboxBeforeFlags).
	sandboxBeforeFlags map[string]any
	// rootSandbox and rootRun are the sandbox.* values and the ID of the root run that limits a subagent (see HoldToRootSandbox).
	rootSandbox map[string]any
	rootRun     string
}

// AdoptCommands takes the checks and hooks of current, the project file that the conversation's folder holds now, into settings whose conversation pinned no project file. Only these keys are taken: they are not part of the request bytes, while every other setting of a later file waits for a new conversation. CommandsPath and CommandsHash name the file, so its trust is asked like a pinned file's.
func (loaded *Loaded) AdoptCommands(current Loaded) {
	loaded.Checks, loaded.Hooks = current.Checks, current.Hooks
	loaded.CommandsPath, loaded.CommandsHash = current.ProjectPath, current.ProjectHash
	if loaded.Layers == nil {
		loaded.Layers = map[string]map[string]any{}
	}
	if loaded.Layers["project_config"] == nil {
		loaded.Layers["project_config"] = map[string]any{}
	}
	if loaded.Origins == nil {
		loaded.Origins = map[string]core.SettingOrigin{}
	}
	for key, value := range current.Layers["project_config"] {
		if strings.HasPrefix(key, "checks.") || strings.HasPrefix(key, "hooks.") {
			loaded.Layers["project_config"][key] = value
			loaded.Origins[key] = current.Origins[key]
		}
	}
}

// fileLayers are the layers "uio settings" reports as configured values. Overrides from the environment and flags are reported through the effective value and its origin.
var fileLayers = []string{"builtin", "user_config", "project_config"}

// Present reports whether a source other than the built-in defaults set key. Presence carries meaning even for an empty value: an empty subagents.effort selects the provider default, while an unset one inherits the primary effort.
func (loaded Loaded) Present(key string) bool {
	for kind, values := range loaded.Layers {
		if _, ok := values[key]; ok && kind != "builtin" {
			return true
		}
	}
	return false
}

// Mark records that a source outside the settings files set a scalar key to its current value, so the key is present and "uio settings" can name where the value came from.
func (loaded *Loaded) Mark(key, kind, detail string) {
	if loaded.Origins == nil {
		loaded.Origins = map[string]core.SettingOrigin{}
	}
	if loaded.Layers == nil {
		loaded.Layers = map[string]map[string]any{}
	}
	if loaded.Layers[kind] == nil {
		loaded.Layers[kind] = map[string]any{}
	}
	var value any
	if entry, ok := scalar(key); ok {
		value = entry.value(&loaded.Settings)
	}
	loaded.Layers[kind][key] = value
	loaded.Origins[key] = core.SettingOrigin{Kind: kind, Key: key, Detail: detail}
}

// ModelAssertions returns the [models] tables of one settings file, "user_config" or "project_config", as decoded. The models package lays exactly these fields over the catalog records, so a file that asserts one field does not repeat the whole record.
func (loaded Loaded) ModelAssertions(kind string) map[string]any {
	models, _ := loaded.files[kind]["models"].(map[string]any)
	return models
}

// AddBuiltinModels records the model records that ship with uio as values of the built-in layer, so "uio settings" reports them like every other default. A key that a settings file set keeps the file as its origin.
func (loaded *Loaded) AddBuiltinModels(records map[string]Capability) {
	if loaded.Layers == nil {
		loaded.Layers = map[string]map[string]any{}
	}
	if loaded.Layers["builtin"] == nil {
		loaded.Layers["builtin"] = map[string]any{}
	}
	if loaded.Origins == nil {
		loaded.Origins = map[string]core.SettingOrigin{}
	}
	models, ok := Tree(Settings{Models: records})["models"].(map[string]any)
	if !ok {
		return
	}
	walk(map[string]any{"models": models}, nil, func(parts []string, value any) {
		key := Key(parts)
		loaded.Layers["builtin"][key] = value
		if _, set := loaded.Origins[key]; !set {
			loaded.Origins[key] = core.SettingOrigin{Kind: "builtin", Key: key}
		}
	})
}

// EffectiveOrigin names the source of the effective value of the key parts. A value that a file, the environment, a flag or a run set keeps that source; any other value is a built-in default. The models package refines the origin of model record fields, which can also come from a downloaded listing, so a caller holding a models.Catalog must call Catalog.EffectiveOrigin instead.
func (loaded Loaded) EffectiveOrigin(parts []string) core.SettingOrigin {
	key := Key(parts)
	if origin, exists := loaded.Origins[key]; exists {
		return origin
	}
	return core.SettingOrigin{Kind: "builtin", Key: key}
}

// Effective flattens the effective settings into keys with the source of each value, the form in which a message stores the settings its run used. origin names the sources, as in Registry.
func (loaded Loaded) Effective(origin func([]string) core.SettingOrigin) (map[string]any, map[string]core.SettingOrigin) {
	effective := map[string]any{}
	origins := map[string]core.SettingOrigin{}
	walk(loaded.tree(), nil, func(parts []string, value any) {
		key := Key(parts)
		effective[key] = value
		origins[key] = origin(parts)
	})
	return effective, origins
}

// ApplyPinnedSandbox restores the sandbox.* values recorded in a conversation's first message snapshot onto loaded, because the sandbox summary in the first request bytes describes those values. It returns the sorted names of any sandbox.* keys whose pinned values differ from the current settings files.
func (loaded *Loaded) ApplyPinnedSandbox(effective map[string]any) []string {
	if len(effective) == 0 {
		return nil
	}
	if loaded.Origins == nil {
		loaded.Origins = map[string]core.SettingOrigin{}
	}
	var differing []string
	mark := func(key string) {
		differing = append(differing, key)
		loaded.Origins[key] = core.SettingOrigin{Kind: "pinned", Key: key}
	}
	if value, ok := effective["sandbox.enabled"].(bool); ok && value != loaded.Sandbox.Enabled {
		loaded.Sandbox.Enabled = value
		mark("sandbox.enabled")
	}
	if value, ok := effective["sandbox.network"].(string); ok && value != loaded.Sandbox.Network {
		loaded.Sandbox.Network = value
		mark("sandbox.network")
	}
	if list, ok := pinnedStringList(effective["sandbox.allowed_domains"]); ok && !slices.Equal(list, loaded.Sandbox.AllowedDomains) {
		loaded.Sandbox.AllowedDomains = list
		mark("sandbox.allowed_domains")
	}
	if list, ok := pinnedIntList(effective["sandbox.allow_localhost_ports"]); ok && !slices.Equal(list, loaded.Sandbox.AllowLocalhostPorts) {
		loaded.Sandbox.AllowLocalhostPorts = list
		mark("sandbox.allow_localhost_ports")
	}
	if list, ok := pinnedStringList(effective["sandbox.hidden_files"]); ok && !slices.Equal(list, loaded.Sandbox.HiddenFiles) {
		loaded.Sandbox.HiddenFiles = list
		mark("sandbox.hidden_files")
	}
	if list, ok := pinnedStringList(effective["sandbox.protected_paths"]); ok && !slices.Equal(list, loaded.Sandbox.ProtectedPaths) {
		loaded.Sandbox.ProtectedPaths = list
		mark("sandbox.protected_paths")
	}
	if list, ok := pinnedStringList(effective["sandbox.editable_paths"]); ok && !slices.Equal(list, loaded.Sandbox.EditablePaths) {
		loaded.Sandbox.EditablePaths = list
		mark("sandbox.editable_paths")
	}
	if list, ok := pinnedStringList(effective["sandbox.pass_env"]); ok && !slices.Equal(list, loaded.Sandbox.PassEnv) {
		loaded.Sandbox.PassEnv = list
		mark("sandbox.pass_env")
	}
	if list, ok := pinnedStringList(effective["sandbox.read_paths"]); ok && !slices.Equal(list, loaded.Sandbox.ReadPaths) {
		loaded.Sandbox.ReadPaths = list
		mark("sandbox.read_paths")
	}
	if list, ok := pinnedStringList(effective["sandbox.write_paths"]); ok && !slices.Equal(list, loaded.Sandbox.WritePaths) {
		loaded.Sandbox.WritePaths = list
		mark("sandbox.write_paths")
	}
	slices.Sort(differing)
	return differing
}

// SandboxValues returns the sandbox.* values as a settings snapshot stores them.
func (loaded Loaded) SandboxValues() map[string]any {
	effective, _ := loaded.Effective(loaded.EffectiveOrigin)
	values := map[string]any{}
	for key, value := range effective {
		if strings.HasPrefix(key, "sandbox.") {
			values[key] = value
		}
	}
	return values
}

// HoldToRootSandbox gives a subagent the sandbox.* values its root run has, taken from the settings snapshot of that run. Override applies them again after the flags, so a subagent can only choose less network. A root run without the sandbox sets no limit, because its commands already have the user's permissions.
func (loaded *Loaded) HoldToRootSandbox(effective map[string]any, run string) {
	loaded.rootSandbox, loaded.rootRun = effective, run
	loaded.applyRootSandbox()
}

// applyRootSandbox restores the root run's sandbox.* values that HoldToRootSandbox recorded.
func (loaded *Loaded) applyRootSandbox() {
	for _, key := range loaded.ApplyPinnedSandbox(loaded.rootSandbox) {
		loaded.Mark(key, "root_run", loaded.rootRun)
	}
}

// UserPassEnv returns the entries of the effective sandbox.pass_env that the user's own settings file or a flag names. Only these may forward a variable that looks like a credential. The layers are read themselves, because the effective list can come from a project file or a pinned conversation that repeats the user's entry.
func (loaded Loaded) UserPassEnv() []string {
	var names []string
	for _, kind := range []string{"user_config", "flag"} {
		if list, ok := pinnedStringList(loaded.Layers[kind]["sandbox.pass_env"]); ok {
			names = append(names, list...)
		}
	}
	return slices.DeleteFunc(slices.Clone(loaded.Sandbox.PassEnv), func(name string) bool { return !slices.Contains(names, name) })
}

// pinnedStringList decodes a string list from a hydrated JSON settings snapshot (either []string or []any of strings).
func pinnedStringList(raw any) ([]string, bool) {
	if raw == nil {
		return nil, false
	}
	switch typed := raw.(type) {
	case []string:
		return slices.Clone(typed), true
	case []any:
		result := make([]string, 0, len(typed))
		for _, item := range typed {
			text, ok := item.(string)
			if !ok {
				return nil, false
			}
			result = append(result, text)
		}
		return result, true
	}
	return nil, false
}

// pinnedIntList decodes an integer list from a hydrated JSON settings snapshot (either []int or []any of float64/int64/int).
func pinnedIntList(raw any) ([]int, bool) {
	if raw == nil {
		return nil, false
	}
	switch typed := raw.(type) {
	case []int:
		return slices.Clone(typed), true
	case []any:
		result := make([]int, 0, len(typed))
		for _, item := range typed {
			switch number := item.(type) {
			case float64:
				result = append(result, int(number))
			case int64:
				result = append(result, int(number))
			case int:
				result = append(result, number)
			default:
				return nil, false
			}
		}
		return result, true
	}
	return nil, false
}

// tree is the effective settings as a TOML tree. Unlike Tree it keeps subagent choices that a source set to the empty string, because that differs from leaving them unset.
func (loaded Loaded) tree() map[string]any {
	tree := Tree(loaded.Settings)
	subagents := tree["subagents"].(map[string]any)
	if loaded.Present("subagents.model") {
		subagents["model"] = loaded.Subagents.Model
	}
	if loaded.Present("subagents.effort") {
		subagents["effort"] = loaded.Subagents.Effort
	}
	return tree
}
