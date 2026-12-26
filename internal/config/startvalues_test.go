package config

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// stored returns the start values as a later prompt reads them, after they were stored as JSON.
func stored(t *testing.T, overrides Overrides) []core.StartValue {
	t.Helper()
	values, _, err := overrides.StartValues()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	var decoded []core.StartValue
	if err = json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

// TestStartValuesLayer protects the order of the sources: environment, start values and then flags. Every type of setting survives storage, and an entry of sandbox.pass_env that started the conversation counts as named by the user.
func TestStartValuesLayer(t *testing.T) {
	t.Setenv("UIO_TOOLS", "1")
	steps := 5
	tools := false
	start := stored(t, Overrides{Tools: &tools, MaxSteps: &steps, Set: []string{
		"sandbox.pass_env=START_TOKEN", "sandbox.allow_localhost_ports=5432,6379", "subagents.max_tokens=30000000", `models."local/a".effort_map=low=low`, "tools.apply_patch=true",
	}})
	loaded := Loaded{Settings: Defaults()}
	other := 7
	if err := loaded.ResolveSettings(start, Overrides{MaxSteps: &other}); err != nil {
		t.Fatal(err)
	}
	if loaded.Tools.Enabled || loaded.Origins["tools.enabled"] != (core.SettingOrigin{Kind: "conversation_start", Key: "tools.enabled", Detail: "--tools"}) {
		t.Fatal("the environment won over a start value:", loaded.Origins["tools.enabled"])
	}
	if loaded.Limits.MaxSteps != 7 || loaded.Origins["limits.max_steps"].Kind != "flag" {
		t.Fatal("a start value won over a flag:", loaded.Limits.MaxSteps)
	}
	if !slices.Equal(loaded.Sandbox.AllowLocalhostPorts, []int{5432, 6379}) || loaded.Subagents.MaxTokens != 30000000 || loaded.Models["local/a"].EffortMap["low"] != "low" || !loaded.Tools.ApplyPatch {
		t.Fatalf("%+v %+v %+v", loaded.Sandbox, loaded.Subagents, loaded.Models["local/a"])
	}
	if names := loaded.UserPassEnv(); !slices.Equal(names, []string{"START_TOKEN"}) {
		t.Fatal(names)
	}
	if len(loaded.Warnings) != 0 {
		t.Fatal(loaded.Warnings)
	}
}

// TestUnknownStartValueIsSkipped protects a conversation that another version of uio started: a setting this version does not know, or with a value of another type, is skipped with a warning that does not show the value.
func TestUnknownStartValueIsSkipped(t *testing.T) {
	loaded := Loaded{Settings: Defaults()}
	err := loaded.ResolveSettings([]core.StartValue{{Key: "future.setting", Value: "private", Flag: "--set"}, {Key: "limits.max_steps", Value: "private", Flag: "--set"}, {Key: "limits.timeout_seconds", Value: 60.0, Flag: "--timeout"}}, Overrides{})
	if err != nil || loaded.Limits.RunTimeout != 60 || len(loaded.Warnings) != 2 || strings.Contains(strings.Join(loaded.Warnings, " "), "private") {
		t.Fatal(err, loaded.Limits.RunTimeout, loaded.Warnings)
	}
}

// TestStartValuesLeaveOut protects what never becomes a start value: the choices the conversation keeps in another way, the retention settings and a key command. The last value for a key is the one that stays.
func TestStartValuesLeaveOut(t *testing.T) {
	steps := 5
	overrides := Overrides{MaxSteps: &steps, Set: []string{"model=fake/echo", "effort=low", "retention.inactive_days=1", "providers.openai.api_key_command=private", "limits.max_steps=9", "tools.output_tokens=4000", "tools.output_tokens=3000"}}
	values, secret, err := overrides.StartValues()
	if err != nil || len(values) != 2 || values[0].Value != int64(3000) || values[1] != (core.StartValue{Key: "limits.max_steps", Value: int64(5), Flag: "--max-steps"}) {
		t.Fatal(values, err)
	}
	if !slices.Equal(secret, []string{"providers.openai.api_key_command"}) {
		t.Fatal(secret)
	}
}

// TestPromoteChoices protects --set of a model or effort: it becomes the same choice as the flag, the last entry wins, the flag itself wins over both, and an entry that cannot be read stays to be reported.
func TestPromoteChoices(t *testing.T) {
	effort := "high"
	overrides := Overrides{Effort: &effort, Set: []string{"model=fake/one", "model=fake/two", "effort=low", "subagents.effort=", "limits.max_steps=3", "broken"}}
	overrides.PromoteChoices()
	if *overrides.Model != "fake/two" || *overrides.Effort != "high" || overrides.SubagentEffort == nil || *overrides.SubagentEffort != "" || overrides.SubagentModel != nil {
		t.Fatalf("%+v", overrides)
	}
	if !slices.Equal(overrides.Set, []string{"limits.max_steps=3", "broken"}) {
		t.Fatal(overrides.Set)
	}
}
