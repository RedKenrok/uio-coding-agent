package models

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/models/listing"
)

// TestModelRecordExtendsAndOrigin verifies Plan 1 Item 6: a record with extends inherits every field of the base record, applies its overrides, reports each field's origin, and refuses cycles and unknown base names.
func TestModelRecordExtendsAndOrigin(t *testing.T) {
	user := filepath.Join(t.TempDir(), "config.toml")
	content := `
[providers.local]
protocol = "openai-responses"
base_url = "http://localhost:8000/v1"
api_key_env = ""

[models."local/custom"]
extends = "openai/gpt-6-sol"
context_window = 65536
`
	if err := os.WriteFile(user, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.LoadPaths(user, "")
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := Load(loaded)
	if err != nil {
		t.Fatal(err)
	}
	record := catalog.Models["local/custom"]
	if record.Context != 65536 {
		t.Fatalf("expected overridden context_window 65536, got %d", record.Context)
	}
	if record.ImageInput != "supported" || record.Tokenizer != "o200k" {
		t.Fatalf("expected inherited fields from openai/gpt-6-sol, got %+v", record)
	}
	if origin := catalog.EffectiveOrigin([]string{"models", "local/custom", "image_input"}); origin.Kind != "extends" || origin.Detail != "openai/gpt-6-sol" {
		t.Fatalf("expected extends origin for inherited field, got %+v", origin)
	}
	if origin := catalog.EffectiveOrigin([]string{"models", "local/custom", "context_window"}); origin.Kind != "user_config" {
		t.Fatalf("expected user_config origin for overridden field, got %+v", origin)
	}

	// Unknown base model is refused.
	unknownUser := filepath.Join(t.TempDir(), "unknown.toml")
	if err := os.WriteFile(unknownUser, []byte(`
[providers.local]
protocol = "openai-chat"
base_url = "http://localhost:8000/v1"
api_key_env = ""
[models."local/bad"]
extends = "openai/does-not-exist"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	loadedUnknown, err := config.LoadPaths(unknownUser, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Load(loadedUnknown); err == nil || !strings.Contains(err.Error(), "extends unknown model") {
		t.Fatalf("expected unknown extends error, got %v", err)
	}

	// Cycle is refused.
	cycleUser := filepath.Join(t.TempDir(), "cycle.toml")
	if err := os.WriteFile(cycleUser, []byte(`
[providers.local]
protocol = "openai-chat"
base_url = "http://localhost:8000/v1"
api_key_env = ""
[models."local/a"]
extends = "local/b"
[models."local/b"]
extends = "local/a"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	loadedCycle, err := config.LoadPaths(cycleUser, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Load(loadedCycle); err == nil || !strings.Contains(err.Error(), "extends cycle") {
		t.Fatalf("expected extends cycle error, got %v", err)
	}
}

// TestListingCapabilitiesAndUserOverride verifies Plan 1 Item 8: /v1/models capabilities.vision/tools/reasoning map onto record fields with provider origin, while user settings override them.
func TestListingCapabilitiesAndUserOverride(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	rawListing := `{"data":[{"id":"vl-model","max_model_len":65536,"capabilities":{"vision":true,"tools":true,"reasoning":true}},{"id":"plain-model","max_model_len":16384}]}`
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(rawListing))
	}))
	defer server.Close()
	user := filepath.Join(dir, "config.toml")
	baseConfig := fmt.Sprintf("[providers.local]\nprotocol = \"openai-chat\"\nbase_url = %q\napi_key_env = \"\"\n", server.URL+"/v1")
	if err := os.WriteFile(user, []byte(baseConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.LoadPaths(user, "")
	if err != nil {
		t.Fatal(err)
	}
	source := ProviderSource("local", loaded.Providers["local"])
	parsed, err := listing.Fetch(t.Context(), source, "", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if err := listing.Write(t.Context(), dir, parsed, CatalogValidation()); err != nil {
		t.Fatal(err)
	}

	catalog, err := Load(loaded)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := catalog.Plan("local/vl-model", "")
	if err != nil {
		t.Fatal(err)
	}
	if plan.Capability.ImageInput != "supported" || plan.Capability.ToolSupport != "supported" || plan.Capability.Thinking != "adaptive" {
		t.Fatalf("expected listing capabilities mapped, got %+v", plan.Capability)
	}
	if origin := catalog.EffectiveOrigin([]string{"models", "local/vl-model", "image_input"}); origin.Kind != "provider" {
		t.Fatalf("expected provider origin for image_input, got %+v", origin)
	}
	plainPlan, err := catalog.Plan("local/plain-model", "")
	if err != nil {
		t.Fatal(err)
	}
	if plainPlan.Capability.ImageInput != "" || plainPlan.Capability.ToolSupport != "" {
		t.Fatalf("listing without capabilities should leave fields empty, got %+v", plainPlan.Capability)
	}

	// User setting overrides listing capability.
	if err := os.WriteFile(user, []byte(baseConfig+"[models.\"local/vl-model\"]\nimage_input = \"unsupported\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loadedOverride, err := config.LoadPaths(user, "")
	if err != nil {
		t.Fatal(err)
	}
	catalogOverride, err := Load(loadedOverride)
	if err != nil {
		t.Fatal(err)
	}
	overridePlan, err := catalogOverride.Plan("local/vl-model", "")
	if err != nil {
		t.Fatal(err)
	}
	if overridePlan.Capability.ImageInput != "unsupported" {
		t.Fatalf("user setting must win over listing, got %q", overridePlan.Capability.ImageInput)
	}
	if origin := catalogOverride.EffectiveOrigin([]string{"models", "local/vl-model", "image_input"}); origin.Kind != "user_config" {
		t.Fatalf("expected user_config origin for overridden image_input, got %+v", origin)
	}
}
