package models

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/models/listing"
)

// longModel is the longest model identity a listing accepts, to prove that records at the size limit resolve like any other.
var longModel = "vendor/" + strings.Repeat("l", listing.MaxIDBytes-len("vendor/"))

// raw keeps the field tables below readable by turning JSON text into a raw field value.
func raw(text string) json.RawMessage { return json.RawMessage(text) }

// routedGeneration is an official OpenRouter listing covering every way a downloaded record combines with embedded and local records, padded so most records are never resolved.
func routedGeneration(observed time.Time) listing.Generation {
	generation := listing.Generation{Version: 1, Source: ProviderSource("openrouter", config.Defaults().Providers["openrouter"]), Observed: observed, Models: []listing.Model{
		{ID: "openai/gpt-6-sol", Fields: map[string]json.RawMessage{"input_price": raw(`3`), "tool_support": raw(`"supported"`)}},
		{ID: "vendor/new", Fields: map[string]json.RawMessage{"context_window": raw(`64000`), "max_output_tokens": raw(`8000`), "input_price": raw(`0.5000`), "output_price": raw(`1.25`)}},
		{ID: "vendor/partial", Fields: map[string]json.RawMessage{"context_window": raw(`16000`)}},
		{ID: "vendor/asserted", Fields: map[string]json.RawMessage{"context_window": raw(`50000`), "cache_read_price": raw(`0`)}},
		{ID: "vendor/list-only"},
		{ID: longModel, Fields: map[string]json.RawMessage{"context_window": raw(`20000`), "tool_support": raw(`"unsupported"`)}},
	}}
	for i := 0; i < 300; i++ {
		generation.Models = append(generation.Models, listing.Model{ID: fmt.Sprintf("filler/model-%03d", i), Fields: map[string]json.RawMessage{"context_window": raw(`32768`), "max_output_tokens": raw(`4096`)}})
	}
	return generation
}

const routedSettings = `[models."openrouter/vendor/asserted"]
max_output_tokens = 4000
input_price = 2
[models."openrouter/local-only"]
context_window = 1000
max_output_tokens = 100
[providers.openrouter]
replay_fields = ["reasoning_details"]
`

// writeRouted publishes generation as the OpenRouter cache under key and returns a settings file that selects it, so a test loads the catalog the way a prompt does.
func writeRouted(t *testing.T, generation listing.Generation, key string) string {
	t.Helper()
	folder := filepath.Join(t.TempDir(), "private")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, "config.toml")
	if err := os.WriteFile(path, []byte(routedSettings), 0600); err != nil {
		t.Fatal(err)
	}
	if err := listing.Write(context.Background(), folder, generation, key); err != nil {
		t.Fatal(err)
	}
	return path
}

// withoutAssertions keeps only the provider settings, for tests that refuse a whole cache: a local assertion of a partial record has no downloaded base left to complete it.
func withoutAssertions(t *testing.T, path string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte("[providers.openrouter]\nreplay_fields = [\"reasoning_details\"]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// load reads the catalog from the settings at path and fails the test on any error, since these tests compare catalogs, not load failures.
func load(t *testing.T, path string) Catalog {
	t.Helper()
	catalog, err := loadPaths(path, "")
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

// resolution is everything a run, inspection or a settings snapshot derives from one model name, rendered so two representations can be compared byte for byte.
func resolution(catalog Catalog, name string) string {
	var out []any
	canonical, record, err := catalog.Resolve(name, "")
	out = append(out, canonical, record, fmt.Sprint(err))
	for _, effort := range []string{"low", "max", "bogus"} {
		_, _, err := catalog.Resolve(name, effort)
		out = append(out, fmt.Sprint(err))
	}
	plan, err := catalog.Plan(name, "")
	out = append(out, plan, fmt.Sprint(err))
	if err == nil {
		out = append(out, catalog.Derived(plan), catalog.ReplayFingerprint(plan.Model, plan.Capability))
	}
	effective, origins := catalog.RuntimeSnapshot(canonical)
	out = append(out, catalog.EvidenceFor(canonical), effective, origins, catalog.EffectiveOrigin([]string{"models", canonical, "context_window"}), catalog.EffectiveOrigin([]string{"models", canonical, "input_price"}))
	childModel, childEffort, err := catalog.SubagentChoice(name, "")
	out = append(out, childModel, childEffort, fmt.Sprint(err))
	encoded, err := json.Marshal(out)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

// resolvedNames covers every kind of name a run can resolve: downloaded, embedded, locally asserted, list-only, missing, unprefixed, scripted and unknown models, so each lookup path is compared.
var resolvedNames = []string{"openrouter/openai/gpt-6-sol", "openrouter/openai/gpt-6.1-sol", "openrouter/vendor/new", "openrouter/vendor/partial", "openrouter/vendor/asserted", "openrouter/vendor/list-only", "openrouter/local-only", "openrouter/vendor/missing", "openrouter/" + longModel, "openrouter/filler/model-150", "openai/gpt-6-sol", "gpt-6.1-sol", "anthropic/claude-sonnet-5-5", "fake/echo", "unknown/model", "openrouter/"}

// TestLazyResolutionMatchesWholeCatalog protects the equivalence of overlaying records when they are first resolved with overlaying the whole listing, both through LoadAllModels and through overlaying the complete generation at once.
func TestLazyResolutionMatchesWholeCatalog(t *testing.T) {
	generation := routedGeneration(time.Now().UTC().Add(-2 * time.Hour))
	path := writeRouted(t, generation, CatalogValidation())
	lazy := load(t, path)
	if len(lazy.Warnings) != 0 {
		t.Fatal(lazy.Warnings)
	}
	if _, read := lazy.Models["openrouter/vendor/new"]; read {
		t.Fatal("loading overlaid a record that is neither embedded nor asserted")
	}
	whole := load(t, path)
	if err := whole.LoadAllModels(); err != nil {
		t.Fatal(err)
	}
	if _, read := whole.Models["openrouter/filler/model-000"]; !read || len(whole.Warnings) != 0 {
		t.Fatal("whole catalog was not read", whole.Warnings)
	}
	full := baseGeneration(embeddedRecords())
	if err := overlayProviderData(&full, generation); err != nil {
		t.Fatal(err)
	}
	full.Path = filepath.Dir(path)
	reference := load(t, path)
	if err := reference.apply(full); err != nil {
		t.Fatal(err)
	}
	shared := load(t, path)
	for _, name := range resolvedNames {
		fresh := resolution(load(t, path), name)
		for label, other := range map[string]string{"whole": resolution(whole, name), "reference": resolution(reference, name), "shared": resolution(shared, name)} {
			if fresh != other {
				t.Errorf("%s differs from %s:\n%s\n%s", name, label, fresh, other)
			}
		}
	}
	for _, catalog := range []Catalog{lazy, whole} {
		if ids := catalog.ListedModels("openrouter"); len(ids) != len(generation.Models) || ids[5] != longModel {
			t.Fatal(len(ids))
		}
		if observed, ok := catalog.ListingObservation("openrouter"); !ok || !observed.Observed.Equal(generation.Observed) || observed.Source != generation.Source {
			t.Fatal(observed)
		}
	}
	lazyProvider, wholeProvider := lazy.generation.Providers["openrouter"], whole.generation.Providers["openrouter"]
	if lazyProvider == nil || wholeProvider == nil || len(lazyProvider.listed.Models) != len(wholeProvider.listed.Models) || lazyProvider.models != nil || wholeProvider.models == nil || lazyProvider.Stale != wholeProvider.Stale || len(lazy.generation.Models) != len(whole.generation.Models) {
		t.Fatal("lazy and whole catalogs admitted different listings")
	}
	if _, read := lazy.generation.Models["openrouter/vendor/new"]; read {
		t.Fatal("the base catalog holds a downloaded record")
	}
	for name, record := range lazy.Models {
		if encoded, _ := json.Marshal(record); string(encoded) != func() string { encoded, _ := json.Marshal(whole.Models[name]); return string(encoded) }() {
			t.Fatal("loaded record differs", name)
		}
	}
	if stale := load(t, writeRouted(t, routedGeneration(time.Now().UTC().Add(-48*time.Hour)), CatalogValidation())); !stale.EvidenceFor("openrouter/vendor/new").Stale {
		t.Fatal("stale observation reported fresh")
	}
}

// damageCache cuts the stored listing of source short, as an interrupted copy or a disk fault could, so it is no longer valid JSON.
func damageCache(t *testing.T, folder string, source listing.Source) {
	t.Helper()
	path := listing.Path(folder, source)
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content[:len(content)/2], 0600); err != nil {
		t.Fatal(err)
	}
}

// TestLoadLeavesOutDamagedCache protects the fallback for an unreadable cache: a listing that cannot be read is left out as a whole with a warning, so every model of that provider falls back to embedded and conservative records instead of failing the run.
func TestLoadLeavesOutDamagedCache(t *testing.T) {
	generation := routedGeneration(time.Now().UTC())
	path := withoutAssertions(t, writeRouted(t, generation, CatalogValidation()))
	damageCache(t, filepath.Dir(path), generation.Source)
	catalog := load(t, path)
	if len(catalog.Warnings) != 1 || !strings.Contains(catalog.Warnings[0], "openrouter unavailable") || catalog.generation.Providers["openrouter"] != nil {
		t.Fatal(catalog.Warnings)
	}
	if _, record, err := catalog.Resolve("openrouter/vendor/new", ""); err != nil || record.Context != 32768 {
		t.Fatal(record, err)
	}
	if record := catalog.Models["openrouter/openai/gpt-6-sol"]; *record.InputPrice != 2 {
		t.Fatal("embedded record lost", record)
	}
	// Without its downloaded base the partial local assertion is invalid, exactly as when there is no cache at all.
	path = writeRouted(t, generation, CatalogValidation())
	damageCache(t, filepath.Dir(path), generation.Source)
	_, damaged := loadPaths(path, "")
	if err := os.Remove(listing.Path(filepath.Dir(path), generation.Source)); err != nil {
		t.Fatal(err)
	}
	_, missing := loadPaths(path, "")
	if damaged == nil || fmt.Sprint(damaged) != fmt.Sprint(missing) {
		t.Fatal(damaged, missing)
	}
}

// TestCatalogValidationKeySelectsWholeValidation protects the choice between validation in full and on demand: a cache validated under other rules or embedded records is validated in full while loading, so one invalid record refuses all of it; under this build's rules an invalid record that slipped past refresh is refused when it is used.
func TestCatalogValidationKeySelectsWholeValidation(t *testing.T) {
	generation := routedGeneration(time.Now().UTC())
	generation.Models = append(generation.Models, listing.Model{ID: "vendor/too-long", Fields: map[string]json.RawMessage{"max_output_tokens": raw(`50000`)}})
	if err := ValidateProviderData(generation); err == nil {
		t.Fatal("refresh would accept an output beyond the conservative context")
	}
	current := load(t, withoutAssertions(t, writeRouted(t, generation, CatalogValidation())))
	if len(current.Warnings) != 0 {
		t.Fatal(current.Warnings)
	}
	if _, _, err := current.Resolve("openrouter/vendor/too-long", ""); err == nil {
		t.Fatal("invalid record resolved")
	}
	other := load(t, withoutAssertions(t, writeRouted(t, generation, "0:other-build")))
	if len(other.Warnings) != 1 || !strings.Contains(other.Warnings[0], "openrouter incompatible") {
		t.Fatal(other.Warnings)
	}
	for _, name := range []string{"openrouter/vendor/too-long", "openrouter/vendor/new"} {
		if _, record, err := other.Resolve(name, ""); err != nil || record.Context != 32768 || record.Output != 4096 {
			t.Fatal(name, record, err)
		}
	}
	valid := routedGeneration(time.Now().UTC())
	path := writeRouted(t, valid, "0:other-build")
	whole := load(t, path)
	if whole.generation.Providers["openrouter"].models == nil {
		t.Fatal("a cache validated by another build was overlaid on demand")
	}
	if err := listing.Write(context.Background(), filepath.Dir(path), valid, CatalogValidation()); err != nil {
		t.Fatal(err)
	}
	lazy := load(t, path)
	for _, name := range resolvedNames {
		if len(whole.Warnings) != 0 || resolution(whole, name) != resolution(lazy, name) {
			t.Fatal("a cache validated in full resolves differently", name, whole.Warnings)
		}
	}
}

// TestSuppliedEffortsAreValidatedAgainstLocalSettings protects the check of downloaded effort lists against local settings: effort lists depend on the provider's local chat settings, which refresh cannot know, so a cache supplying them is validated in full against those settings while loading.
func TestSuppliedEffortsAreValidatedAgainstLocalSettings(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "private")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, "config.toml")
	for _, testCase := range []struct {
		parameter string
		fails     bool
	}{{"disabled", true}, {"reasoning_effort", false}} {
		settings := fmt.Sprintf("[providers.custom]\nprotocol = 'openai-chat'\nbase_url = 'https://custom.invalid/v1'\n[providers.custom.chat]\neffort_parameter = %q\n", testCase.parameter)
		if err := os.WriteFile(path, []byte(settings), 0600); err != nil {
			t.Fatal(err)
		}
		catalog := load(t, path)
		source := ProviderSource("custom", catalog.Providers["custom"])
		generation := listing.Generation{Version: 1, Source: source, Observed: time.Now().UTC(), Models: []listing.Model{{ID: "reasoner", Fields: map[string]json.RawMessage{"efforts": raw(`["low","high"]`)}}, {ID: "plain", Fields: map[string]json.RawMessage{"context_window": raw(`9000`)}}}}
		if err := ValidateProviderData(generation); err != nil {
			t.Fatal(err)
		}
		if err := listing.Write(context.Background(), folder, generation, CatalogValidation()); err != nil {
			t.Fatal(err)
		}
		_, err := loadPaths(path, "")
		if testCase.fails != (err != nil && strings.Contains(err.Error(), "explicit efforts require")) {
			t.Fatal(testCase.parameter, err)
		}
	}
}

// TestConfiguredFieldWinsOverListedWindow protects the order of a custom endpoint's limits: the window its listing states is used, and a configured window replaces the listed one and caps the listed output limit that would no longer fit.
func TestConfiguredFieldWinsOverListedWindow(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "private")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	endpoint := config.Endpoint{Protocol: "openai-chat", URL: "http://127.0.0.1:8000/v1"}
	generation := listing.Generation{Version: 1, Source: ProviderSource("local", endpoint), Observed: time.Now().UTC(), Models: []listing.Model{
		{ID: "listed", Fields: map[string]json.RawMessage{"context_window": raw(`262144`), "max_output_tokens": raw(`262144`)}},
		{ID: "lowered", Fields: map[string]json.RawMessage{"context_window": raw(`262144`), "max_output_tokens": raw(`262144`)}},
	}}
	if err := ValidateProviderData(generation); err != nil {
		t.Fatal(err)
	}
	if err := listing.Write(context.Background(), folder, generation, CatalogValidation()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, "config.toml")
	settings := "[providers.local]\nprotocol = 'openai-chat'\nbase_url = 'http://127.0.0.1:8000/v1'\n[models.\"local/lowered\"]\ncontext_window = 16384\n"
	if err := os.WriteFile(path, []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	catalog := load(t, path)
	_, listed, err := catalog.Resolve("local/listed", "")
	if err != nil || listed.Context != 262144 || listed.Output != 262144 || catalog.EvidenceFor("local/listed").Fields["context_window"] != "provider" {
		t.Fatal(listed, catalog.EvidenceFor("local/listed"), err)
	}
	// Lowering the window alone also caps the listed output limit, which would otherwise exceed the window.
	_, lowered, err := catalog.Resolve("local/lowered", "")
	evidence := catalog.EvidenceFor("local/lowered")
	if err != nil || lowered.Context != 16384 || lowered.Output != 16384 || evidence.Fields["context_window"] != "user_config" || evidence.Fields["max_output_tokens"] != "fallback" {
		t.Fatal(lowered, evidence, err)
	}
}
