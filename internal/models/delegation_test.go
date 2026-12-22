package models

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
)

// TestDelegationPresenceLayersAndInspection protects the rule that an explicitly empty subagent effort in a higher settings layer overrides a lower layer, shows up in the settings listing with its source, and stops applying once the key is removed.
func TestDelegationPresenceLayersAndInspection(t *testing.T) {
	directory := t.TempDir()
	user, project := filepath.Join(directory, "user.toml"), filepath.Join(directory, "project.toml")
	if err := os.WriteFile(user, []byte("effort = \"high\"\n[subagents]\neffort = \"low\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(project, []byte("[subagents]\nmodel = \"openai/gpt-6.1-sol\"\neffort = \"\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	catalog, err := loadPaths(user, project)
	if err != nil {
		t.Fatal(err)
	}
	childModel, childEffort, err := catalog.SubagentChoice(catalog.Model, catalog.Effort)
	if err != nil || childEffort != "" || childModel != "openai/gpt-6.1-sol" {
		t.Fatalf("wrong choice: %s %q %v", childModel, childEffort, err)
	}
	for _, entry := range Registry(catalog) {
		if entry.Key == "subagents.effort" && (entry.Effective != "" || entry.Source.Kind != "project_config" || entry.Configured["user_config"] != "low") {
			t.Fatalf("empty effort lost: %+v", entry)
		}
	}
	if err := config.Edit(project, "subagents.effort", nil, func(content []byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
	catalog, err = loadPaths(user, project)
	if err != nil {
		t.Fatal(err)
	}
	_, childEffort, err = catalog.SubagentChoice(catalog.Model, catalog.Effort)
	if err != nil || childEffort != "low" {
		t.Fatal(childEffort, err)
	}
}

// TestDelegationStartingChoice protects how a subagent's starting model and effort derive from the primary choice and the optional [subagents] table, and that an inherited effort the subagent model cannot offer is refused.
func TestDelegationStartingChoice(t *testing.T) {
	for _, testCase := range []struct{ name, body, model, effort string }{
		{"unconfigured", "", "openai/gpt-6-sol", "high"},
		{"model", "[subagents]\nmodel = \"openai/gpt-6.1-sol\"", "openai/gpt-6.1-sol", "high"},
		{"provider default", "[subagents]\neffort = \"\"", "openai/gpt-6-sol", ""},
		{"both", "[subagents]\nmodel = \"openai/gpt-6.1-sol\"\neffort = \"low\"", "openai/gpt-6.1-sol", "low"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte("effort = \"high\"\n"+testCase.body), 0600); err != nil {
				t.Fatal(err)
			}
			catalog, err := loadPaths(path, "")
			if err != nil {
				t.Fatal(err)
			}
			model, effort, err := catalog.SubagentChoice(catalog.Model, catalog.Effort)
			if err != nil {
				t.Fatal(err)
			}
			if model != testCase.model || effort != testCase.effort {
				t.Fatal(model, effort)
			}
			if err = catalog.ValidateChoices(); err != nil {
				t.Fatal(err)
			}
		})
	}
	catalog := embeddedCatalog(t)
	catalog.Subagents.Model = "openai/gpt-6.1-sol"
	catalog.Effort = "none"
	if _, _, err := catalog.SubagentChoice(catalog.Model, catalog.Effort); err == nil {
		t.Fatal("unsupported inherited effort accepted")
	}
}

// TestLayeredRetainsExplicitEmptyPolicy protects the difference between an unset subagent effort (inherit the primary effort) and an explicitly empty one (use the provider default) after the primary effort is changed.
func TestLayeredRetainsExplicitEmptyPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "[subagents]\neffort = ''\n")
	catalog, err := loadPaths(path, "")
	if err != nil {
		t.Fatal(err)
	}
	catalog.Effort = "high"
	_, childEffort, err := catalog.SubagentChoice(catalog.Model, catalog.Effort)
	if err != nil || childEffort != "" {
		t.Fatal(childEffort, err)
	}
}

// TestDelegationJSONFixtures compares the JSON of the subagent model settings entry with the published fixtures, so the documented contract of "uio settings" stays accurate.
func TestDelegationJSONFixtures(t *testing.T) {
	fixtureBytes, err := os.ReadFile("../../testdata/settings/subagent-model.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures map[string]any
	if err = json.Unmarshal(fixtureBytes, &fixtures); err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct{ name, body string }{{"inherited", ""}, {"configured", "[subagents]\nmodel = 'openai/gpt-6.1-sol'\n"}} {
		t.Run(testCase.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "uio.toml")
			if err := os.WriteFile(path, []byte(testCase.body), 0600); err != nil {
				t.Fatal(err)
			}
			catalog, err := loadPaths(path, "")
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range Registry(catalog) {
				if entry.Key != "subagents.model" {
					continue
				}
				// The temporary directory differs per run, so the path is replaced by a stable placeholder.
				if entry.Source.Path != "" {
					entry.Source.Path = "USER/uio.toml"
				}
				encoded, err := json.Marshal(entry)
				if err != nil {
					t.Fatal(err)
				}
				var actual any
				if err = json.Unmarshal(encoded, &actual); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(fixtures[testCase.name], actual) {
					t.Fatalf("fixture mismatch: %s", encoded)
				}
			}
		})
	}
}
