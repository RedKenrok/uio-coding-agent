package config

import (
	"encoding/json"
	"slices"
	"testing"
)

// storedSandbox returns sandbox.* values as a settings snapshot gives them back, after a round trip through JSON.
func storedSandbox(t *testing.T, loaded Loaded) map[string]any {
	t.Helper()
	encoded, err := json.Marshal(loaded.SandboxValues())
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err = json.Unmarshal(encoded, &values); err != nil {
		t.Fatal(err)
	}
	return values
}

// TestFlagsCannotWidenTheRootSandbox protects the limits of a subagent on their own, without the check of its arguments: whatever its flags say, its sandbox stays that of the root run, apart from a stricter network.
func TestFlagsCannotWidenTheRootSandbox(t *testing.T) {
	root := Loaded{Settings: Defaults()}
	root.Sandbox.Enabled, root.Sandbox.Network = true, "proxy"
	stored := storedSandbox(t, root)
	for _, entry := range []string{"sandbox.enabled=false", "sandbox.network=on", "sandbox.allowed_domains=example.com", "sandbox.allow_localhost_ports=5432", "sandbox.hidden_files=!.env", "sandbox.editable_paths=.git/hooks", "sandbox.pass_env=CI_*", "sandbox.read_paths=/srv", "sandbox.write_paths=/srv"} {
		child := Loaded{Settings: Defaults()}
		child.HoldToRootSandbox(stored, "root")
		if err := child.Override(Overrides{Set: []string{entry}}); err != nil {
			t.Fatal(entry, err)
		}
		if got := storedSandbox(t, child); !equalJSON(t, got, stored) {
			t.Errorf("%s changed the sandbox of a subagent: %v, want %v", entry, got, stored)
		}
	}
	child := Loaded{Settings: Defaults()}
	child.HoldToRootSandbox(stored, "root")
	if err := child.Override(Overrides{Network: "off"}); err != nil || child.Sandbox.Network != "off" {
		t.Fatal("a subagent could not choose less network", err, child.Sandbox.Network)
	}
}

// equalJSON compares two values by their JSON form, so number and list types do not matter.
func equalJSON(t *testing.T, left, right any) bool {
	t.Helper()
	first, firstErr := json.Marshal(left)
	second, secondErr := json.Marshal(right)
	if firstErr != nil || secondErr != nil {
		t.Fatal(firstErr, secondErr)
	}
	return slices.Equal(first, second)
}
