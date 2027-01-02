package usecase

import (
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// TestRestrictRetryKeepsStricterLimits protects the rule that a retry never runs with more freedom than the attempt it repeats, unless the user asks for the network again, and refuses a run whose settings are not stored.
func TestRestrictRetryKeepsStricterLimits(t *testing.T) {
	source := func(effective map[string]any) store.RetrySource {
		return store.RetrySource{RunID: "earlier", MaxSteps: 5, Message: store.Message{LocalSettings: &store.LocalSettings{Effective: effective}}}
	}
	current := func() models.Catalog {
		var catalog models.Catalog
		catalog.Tools.Enabled = true
		catalog.Limits.MaxSteps, catalog.Limits.TokenBudget, catalog.Limits.RunTimeout = 50, 0, 600
		catalog.Sandbox.Network = "on"
		return catalog
	}
	catalog := current()
	if err := restrictRetry(&catalog, source(map[string]any{"limits.max_tokens": float64(1000), "limits.timeout_seconds": float64(60), "sandbox.network": "off"}), config.Overrides{}); err != nil {
		t.Fatal(err)
	}
	if catalog.Tools.Enabled || catalog.Limits.MaxSteps != 5 || catalog.Limits.TokenBudget != 1000 || catalog.Limits.RunTimeout != 60 || catalog.Sandbox.Network != "off" {
		t.Fatalf("%+v %+v %v %v", catalog.Limits, catalog.Tools, catalog.Sandbox.Network, catalog.Tools.Enabled)
	}
	if catalog.Origins["limits.max_steps"].Kind != "retry" || catalog.Origins["limits.max_steps"].Detail != "earlier" {
		t.Fatal(catalog.Origins["limits.max_steps"])
	}
	// A limit of the earlier attempt also applies when the current settings have none.
	catalog = current()
	catalog.Limits.MaxSteps, catalog.Limits.RunTimeout = 0, 0
	if err := restrictRetry(&catalog, source(map[string]any{"limits.max_tokens": float64(0), "limits.timeout_seconds": float64(60), "sandbox.network": "on"}), config.Overrides{}); err != nil {
		t.Fatal(err)
	}
	if catalog.Limits.MaxSteps != 5 || catalog.Limits.RunTimeout != 60 {
		t.Fatalf("%+v", catalog.Limits)
	}
	// A built-in default of the earlier attempt does not come back, and a flag of the retry lifts a limit that the user chose.
	for _, kind := range []string{"builtin", "flag"} {
		catalog = current()
		catalog.Limits.MaxSteps, catalog.Limits.RunTimeout = 0, 0
		earlier := source(map[string]any{"limits.max_tokens": float64(0), "limits.timeout_seconds": float64(1800), "sandbox.network": "on"})
		earlier.Message.LocalSettings.Origins = map[string]core.SettingOrigin{"limits.max_steps": {Kind: kind}, "limits.timeout_seconds": {Kind: kind}}
		catalog.Mark("limits.max_steps", kind, "")
		catalog.Mark("limits.timeout_seconds", kind, "")
		if err := restrictRetry(&catalog, earlier, config.Overrides{}); err != nil || catalog.Limits.MaxSteps != 0 || catalog.Limits.RunTimeout != 0 {
			t.Fatalf("%s: %+v %v", kind, catalog.Limits, err)
		}
	}
	// Looser earlier limits do not loosen the current ones, and --network grants the network again.
	catalog = current()
	catalog.Limits.TokenBudget = 500
	loose := source(map[string]any{"limits.max_tokens": float64(0), "limits.timeout_seconds": float64(6000), "sandbox.network": "proxy"})
	loose.Tools, loose.MaxSteps = true, 500
	if err := restrictRetry(&catalog, loose, config.Overrides{Network: "on"}); err != nil {
		t.Fatal(err)
	}
	if !catalog.Tools.Enabled || catalog.Limits.MaxSteps != 50 || catalog.Limits.TokenBudget != 500 || catalog.Limits.RunTimeout != 600 || catalog.Sandbox.Network != "on" {
		t.Fatalf("%+v %v", catalog.Limits, catalog.Sandbox.Network)
	}
	for _, missing := range []store.RetrySource{{RunID: "old"}, source(map[string]any{"limits.max_tokens": float64(0)})} {
		catalog = current()
		if err := restrictRetry(&catalog, missing, config.Overrides{}); err == nil || !strings.Contains(err.Error(), "not stored") {
			t.Fatal("a run without stored restrictions must be refused:", err)
		}
	}
}

// TestRetryRisks protects which earlier attempts need --repeat: only a run that ended early without commands, subagents, checks or recovery may be sent again plainly.
func TestRetryRisks(t *testing.T) {
	if risks := retryRisks(store.RetrySource{Status: "failed"}); len(risks) != 0 {
		t.Fatal(risks)
	}
	for _, risky := range []store.RetrySource{{Status: "completed"}, {Status: "failed", Commands: true}, {Status: "stopped", Subagents: true}, {Status: "stopped", Checks: true}, {Status: "failed", Recovered: true}} {
		if len(retryRisks(risky)) == 0 {
			t.Errorf("%+v must need --repeat", risky)
		}
	}
}
