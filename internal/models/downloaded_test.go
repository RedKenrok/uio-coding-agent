package models

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/models/listing"
)

// TestProviderFieldOverlayAndEndpointBinding protects how a downloaded listing overlays embedded records field by field, that local settings win over it, that an ID-only entry never becomes a capability record, and that a listing is never applied to a redirected endpoint.
func TestProviderFieldOverlayAndEndpointBinding(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "private")
	path := filepath.Join(folder, "config.toml")
	source := ProviderSource("anthropic", config.Defaults().Providers["anthropic"])
	generation := listing.Generation{Version: 1, Source: source, Observed: time.Now().Add(-48 * time.Hour), Models: []listing.Model{
		{ID: "claude-sonnet-5-5", Fields: map[string]json.RawMessage{"context_window": json.RawMessage(`16000`), "max_output_tokens": json.RawMessage(`2048`), "efforts": json.RawMessage(`[]`), "effort_map": json.RawMessage(`{}`)}},
		{ID: "new", Fields: map[string]json.RawMessage{"context_window": json.RawMessage(`8000`)}},
		{ID: "list-only"},
	}}
	if err := listing.Write(context.Background(), folder, generation, CatalogValidation()); err != nil {
		t.Fatal(err)
	}
	catalog, err := loadPaths(path, "")
	if err != nil {
		t.Fatal(err)
	}
	model := "anthropic/claude-sonnet-5-5"
	record := catalog.Models[model]
	if record.Context != 16000 || record.Output != 2048 || len(record.Efforts) != 0 || record.InputPrice == nil {
		t.Fatal(record)
	}
	evidence := catalog.EvidenceFor(model)
	if !evidence.Stale || evidence.Fields["context_window"] != "provider" || evidence.Fields["input_price"] != "builtin" {
		t.Fatal(evidence)
	}
	if len(catalog.ListedModels("anthropic")) != 3 {
		t.Fatal(catalog.ListedModels("anthropic"))
	}
	if _, exists := catalog.Models["anthropic/list-only"]; exists {
		t.Fatal("listing became a capability contract")
	}
	if err := os.WriteFile(path, []byte("[models.\"anthropic/claude-sonnet-5-5\"]\ncontext_window=12000\ninput_price=0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	catalog, err = loadPaths(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if catalog.Models[model].Context != 12000 || *catalog.Models[model].InputPrice != 0 || catalog.EvidenceFor(model).Fields["input_price"] != "user_config" {
		t.Fatal(catalog.Models[model], catalog.EvidenceFor(model))
	}
	if err := os.WriteFile(path, []byte("[providers.anthropic]\nbase_url='https://other.invalid/v1'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	catalog, err = loadPaths(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := catalog.Models[model]; exists || len(catalog.ListedModels("anthropic")) != 0 {
		t.Fatal("hosted data crossed custom endpoint")
	}
}
