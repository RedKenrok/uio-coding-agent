package models

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
)

// A run's settings snapshot keeps the scalar settings and the records of the model it selected and its provider, but not the records of other models and providers, whether built in, downloaded or configured. Every message stores one, so other records would only repeat the catalog in each of them. Building the snapshot must leave the catalog and its per-field provenance untouched.
func TestRuntimeSnapshotKeepsOnlyWhatTheRunUsed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeConfig(t, path, "[models.\"openrouter/configured\"]\ncontext_window = 32768\nmax_output_tokens = 4096\n")
	catalog, err := loadPaths(path, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"openrouter/selected", "openrouter/unused"} {
		catalog.Models[name] = config.Capability{Context: 32768, Output: 4096}
		catalog.evidence[name] = Evidence{Source: "provider", Fields: map[string]string{"context_window": "provider", "max_output_tokens": "fallback"}}
	}
	configured := config.Key([]string{"models", "openrouter/configured", "context_window"})
	effective, origins := catalog.RuntimeSnapshot("openrouter/selected")
	selected := config.Key([]string{"models", "openrouter/selected", "context_window"})
	absent := config.Key([]string{"models", "openrouter/unused", "context_window"})
	if effective[selected] == nil || effective[configured] != nil || effective[absent] != nil || origins[selected].Kind != "provider" || effective["providers.openrouter.protocol"] == nil || effective["providers.anthropic.protocol"] != nil || effective["tools.timeout_seconds"] == nil {
		t.Fatal(effective, origins)
	}
	encoded, err := json.Marshal(map[string]any{"effective": effective, "origins": origins})
	if err != nil || len(encoded) > 11<<10 {
		t.Fatalf("a snapshot of %d bytes: %v", len(encoded), err)
	}
	if _, ok := catalog.Models["openrouter/unused"]; !ok {
		t.Fatal("snapshot mutated catalog")
	}
	for _, entry := range Registry(catalog) {
		if entry.Key == absent && entry.Source.Kind != "provider" {
			t.Fatal("lazy provenance lost", entry)
		}
	}
}
