// Package models holds everything uio knows about models: the records it ships with, the downloaded provider listings, how settings files refine both, the resolution of a model and effort choice into the limits and prices a run uses, and cost estimates. Settings come from the config package; this package reads them but never changes what a file says.
package models

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
)

// Catalog is the model data one invocation resolves against, together with the loaded settings that decide it: endpoints bind downloaded records, settings files assert record fields, and limits bound the output ceiling. It embeds the settings so that a command holds one value for both, and its Models field holds the resolved records.
type Catalog struct {
	config.Loaded
	// generation is the catalog the records came from: the embedded records and the downloaded listing of each provider.
	generation *baseCatalog
	evidence   map[string]Evidence
	// Warnings report downloaded catalogs that could not be used.
	Warnings []string
}

// Evidence says where a model record came from and how far it can be trusted, for "uio models" and "uio settings".
type Evidence struct {
	ObservedAt  *time.Time        `json:"observed_at,omitempty"`
	Fields      map[string]string `json:"field_sources,omitempty"`
	ProfileKind string            `json:"-"`
	URL         string            `json:"base_url,omitempty"`
	Protocol    string            `json:"protocol,omitempty"`
	Source      string            `json:"source"`
	Stale       bool              `json:"stale"`
	Digest      string            `json:"-"`
	Profile     string            `json:"profile,omitempty"`
	Overrides   []string          `json:"overridden_leaves,omitempty"`
}

// MarshalJSON writes every member of the evidence, with null for a value that is not known and empty collections instead of null, the rule every JSON result follows.
func (evidence Evidence) MarshalJSON() ([]byte, error) {
	text := func(value string) *string {
		if value == "" {
			return nil
		}
		return &value
	}
	fields, overrides := evidence.Fields, evidence.Overrides
	if fields == nil {
		fields = map[string]string{}
	}
	if overrides == nil {
		overrides = []string{}
	}
	// The profile kind and the record digest stay internal: they decide whether a record still matches its endpoint, which says nothing a reader can act on.
	return json.Marshal(struct {
		Source     string            `json:"source"`
		Stale      bool              `json:"stale"`
		ObservedAt *time.Time        `json:"observed_at"`
		Profile    *string           `json:"profile"`
		URL        *string           `json:"base_url"`
		Protocol   *string           `json:"protocol"`
		Fields     map[string]string `json:"field_sources"`
		Overrides  []string          `json:"overridden_leaves"`
	}{
		Source:     evidence.Source,
		Stale:      evidence.Stale,
		ObservedAt: evidence.ObservedAt,
		Profile:    text(evidence.Profile),
		URL:        text(evidence.URL),
		Protocol:   text(evidence.Protocol),
		Fields:     fields,
		Overrides:  overrides,
	})
}

// baseCatalog is the catalog a run resolves against before local settings: the embedded records, and per provider the downloaded listing it admitted. Downloaded records are overlaid when a model is first resolved, so an invocation overlays and validates only the records it uses.
type baseCatalog struct {
	Path      string
	Models    map[string]config.Capability
	Evidence  map[string]Evidence
	Providers map[string]*providerCatalog
}

// Load resolves the model catalog of loaded settings: the embedded records, the downloaded listing of each provider kept next to the user settings file, and the model tables the settings files assert. Settings without a user settings path, as tests build them, get the embedded records only.
func Load(loaded config.Loaded) (Catalog, error) {
	catalog := Catalog{Loaded: loaded}
	embedded := embeddedRecords()
	catalog.AddBuiltinModels(embedded)
	base := baseGeneration(embedded)
	if loaded.Path != "" {
		loadProviderData(&catalog, &base, filepath.Dir(loaded.Path))
	}
	if err := catalog.apply(base); err != nil {
		return catalog, fmt.Errorf("model data resolution: %w", err)
	}
	return catalog, nil
}

// CheckChoices checks what edited settings ask of the embedded catalog: that the records the files assert are valid and that the model and effort choices resolve. It lays the assertions over the embedded records without binding them to endpoints, so a file that redirects a provider can still be edited before its records are downloaded.
func CheckChoices(loaded config.Loaded) error {
	catalog := Catalog{Loaded: loaded, evidence: map[string]Evidence{}}
	records, err := catalog.assert(embeddedRecords())
	if err != nil {
		return err
	}
	catalog.Models = records
	return catalog.ValidateChoices()
}

// EvidenceFor says where the record of model came from. A model without a record gets the limits assumed for its service.
func (catalog Catalog) EvidenceFor(model string) Evidence {
	if evidence, ok := catalog.evidence[model]; ok {
		return evidence
	}
	if _, evidence, ok, err := catalog.downloaded(model); err == nil && ok {
		return evidence
	}
	if _, ok := catalog.Models[model]; ok {
		return Evidence{Source: "configured"}
	}
	return Evidence{Source: "fallback"}
}

// baseGeneration labels the embedded records with the endpoint they describe, so a record is only used with that endpoint.
func baseGeneration(embedded map[string]config.Capability) baseCatalog {
	endpoints := config.Defaults().Providers
	base := baseCatalog{Models: embedded, Evidence: map[string]Evidence{}}
	for model := range base.Models {
		provider, _, _ := strings.Cut(model, "/")
		endpoint := endpoints[provider]
		raw, _ := json.Marshal(base.Models[model])
		hash := sha256.Sum256(raw)
		base.Evidence[model] = Evidence{Source: "builtin", Digest: hex.EncodeToString(hash[:]), Profile: "builtin/" + provider, ProfileKind: config.ProfileKind(provider, endpoint), URL: endpoint.URL, Protocol: string(endpoint.Protocol)}
	}
	return base
}

// apply resolves base records while retaining local capability assertions above them. Downloaded records of embedded and locally asserted models are overlaid here, because local assertions merge into them; every other downloaded record waits for record.
func (catalog *Catalog) apply(base baseCatalog) error {
	profileKinds := make(map[string]string, len(catalog.Providers))
	for provider, endpoint := range catalog.Providers {
		profileKinds[provider] = config.ProfileKind(provider, endpoint)
	}
	models := maps.Clone(base.Models)
	evidence := maps.Clone(base.Evidence)
	if models == nil {
		models, evidence = map[string]config.Capability{}, map[string]Evidence{}
	}
	embedded := baseCatalog{Models: base.Models, Evidence: base.Evidence}
	needed := catalog.assertedNames()
	for name := range base.Models {
		needed[name] = true
	}
	base.Providers = maps.Clone(base.Providers)
	providers := make([]string, 0, len(base.Providers))
	for provider := range base.Providers {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	for _, provider := range providers {
		providerData := base.Providers[provider]
		if providerData == nil {
			return fmt.Errorf("downloaded model data of %s is missing", provider)
		}
		if providerData.models != nil {
			maps.Copy(models, providerData.models)
			maps.Copy(evidence, providerData.evidence)
			continue
		}
		records := map[string]config.Capability{}
		sources := map[string]Evidence{}
		var err error
		for name := range needed {
			prefix, id, _ := strings.Cut(name, "/")
			if prefix != provider || id == "" {
				continue
			}
			record, info, ok, lookupErr := providerData.lookup(embedded, name, id)
			if lookupErr != nil {
				err = lookupErr
				break
			}
			if ok {
				records[name], sources[name] = record, info
			}
		}
		if err != nil {
			// A record that fails while loading leaves the provider's whole listing out, so its models use embedded and configured records.
			catalog.Warnings = append(catalog.Warnings, incompatible(provider))
			delete(base.Providers, provider)
			continue
		}
		maps.Copy(models, records)
		maps.Copy(evidence, sources)
	}
	records := map[string]config.Capability{}
	catalog.evidence = map[string]Evidence{}
	for model, record := range models {
		record, info, ok := catalog.bind(model, record, evidence[model], embedded.Models, profileKinds)
		if !ok {
			continue
		}
		records[model] = record
		catalog.evidence[model] = info
	}
	records, err := catalog.assert(records)
	if err != nil {
		return err
	}
	catalog.Models = records
	catalog.generation = &base
	for model, info := range catalog.evidence {
		catalog.evidence[model] = catalog.localWire(model, info)
	}
	// Provider origins are derived on inspection; expanding every catalog field into long TOML keys needlessly multiplies startup memory.
	return nil
}

// assert lays the fields that settings files assert over records, resolves any extends inheritance chains (refusing cycles and unknown targets), records the files as the evidence of those fields, and validates the result. Only the asserted records are encoded and decoded again, because doing that for a whole downloaded catalog multiplies startup allocations.
func (catalog *Catalog) assert(records map[string]config.Capability) (map[string]config.Capability, error) {
	assertedFields := map[string]map[string]any{}
	assertedOrigins := map[string]map[string]string{}
	for _, kind := range []string{"user_config", "project_config"} {
		for name, assertion := range catalog.ModelAssertions(kind) {
			fields, _ := assertion.(map[string]any)
			if assertedFields[name] == nil {
				assertedFields[name] = map[string]any{}
				assertedOrigins[name] = map[string]string{}
			}
			for field, value := range fields {
				assertedFields[name][field] = value
				assertedOrigins[name][field] = kind
			}
		}
	}
	modelToMap := func(name string, record config.Capability) map[string]any {
		tree := config.Tree(config.Settings{Models: map[string]config.Capability{name: record}})["models"].(map[string]any)
		return maps.Clone(tree[name].(map[string]any))
	}
	overlaid := map[string]any{}
	resolvedMaps := map[string]map[string]any{}
	visiting := map[string]bool{}
	var resolveAsserted func(name string) (map[string]any, error)
	resolveAsserted = func(name string) (map[string]any, error) {
		if existing, done := resolvedMaps[name]; done {
			return existing, nil
		}
		if visiting[name] {
			return nil, fmt.Errorf("model %s: extends cycle", name)
		}
		visiting[name] = true
		defer delete(visiting, name)
		fields := assertedFields[name]
		origins := assertedOrigins[name]
		var baseMap map[string]any
		info := catalog.evidence[name]
		if info.Source == "" {
			info.Source = "configured"
		}
		fieldSources := map[string]string{}
		if info.Fields != nil {
			maps.Copy(fieldSources, info.Fields)
		}
		if baseName, ok := fields["extends"].(string); ok && baseName != "" {
			if baseName == name || visiting[baseName] {
				return nil, fmt.Errorf("model %s: extends cycle involving %q", name, baseName)
			}
			if _, assertedBase := assertedFields[baseName]; assertedBase {
				parentMap, err := resolveAsserted(baseName)
				if err != nil {
					return nil, err
				}
				baseMap = maps.Clone(parentMap)
			} else if baseRecord, exists := records[baseName]; exists {
				baseMap = modelToMap(baseName, baseRecord)
			} else if downloadedRecord, _, found, downloadErr := catalog.downloaded(baseName); downloadErr == nil && found {
				baseMap = modelToMap(baseName, downloadedRecord)
			} else {
				return nil, fmt.Errorf("model %s: extends unknown model %q", name, baseName)
			}
			delete(baseMap, "extends")
			for field := range baseMap {
				fieldSources[field] = "extends:" + baseName
			}
		} else if original, exists := records[name]; exists {
			baseMap = modelToMap(name, original)
		} else {
			baseMap = map[string]any{}
		}
		for field, value := range fields {
			baseMap[field] = value
			fieldSources[field] = origins[field]
			info.Overrides = append(info.Overrides, config.Key([]string{"models", name, field}))
		}
		if len(fieldSources) > 0 {
			info.Fields = fieldSources
		}
		catalog.evidence[name] = info
		resolvedMaps[name] = baseMap
		overlaid[name] = baseMap
		return baseMap, nil
	}
	names := make([]string, 0, len(assertedFields))
	for name := range assertedFields {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, err := resolveAsserted(name); err != nil {
			return nil, err
		}
	}
	resolved, err := config.DecodeModels(overlaid)
	if err != nil {
		return nil, err
	}
	for name, record := range resolved {
		// A configured model that sets context_window without max_output_tokens gets the conservative fallback output limit (capped to context_window), so setting context_window alone works as uio models suggests.
		if record.Context > 0 && record.Output == 0 && !catalog.assertsField(name, "max_output_tokens") {
			record.Output = min(4096, int(record.Context))
			resolved[name] = record
			info := catalog.evidence[name]
			if info.Fields == nil {
				info.Fields = map[string]string{}
			} else {
				info.Fields = maps.Clone(info.Fields)
			}
			info.Fields["max_output_tokens"] = "fallback"
			catalog.evidence[name] = info
		}
		// A configured window below an output limit that came from elsewhere, such as a listed window that the machine cannot serve, caps that output limit, so lowering the window alone is enough.
		if int64(record.Output) > record.Context && !catalog.assertsField(name, "max_output_tokens") {
			record.Output = int(record.Context)
			resolved[name] = record
			if info := catalog.evidence[name]; info.Fields != nil {
				info.Fields = maps.Clone(info.Fields)
				info.Fields["max_output_tokens"] = "fallback"
				catalog.evidence[name] = info
			}
		}
	}
	maps.Copy(records, resolved)
	if err := validateRecords(catalog.Settings, records); err != nil {
		return nil, err
	}
	return records, nil
}

// bind keeps a base record only with the endpoint it describes. A redirected service must not inherit hosted prices or adapter assertions; a shipped endpoint keeps its embedded record.
func (catalog *Catalog) bind(model string, record config.Capability, evidence Evidence, embedded map[string]config.Capability, profileKinds map[string]string) (config.Capability, Evidence, bool) {
	provider, _, _ := strings.Cut(model, "/")
	endpoint := catalog.Providers[provider]
	expected := config.Defaults().Providers[provider]
	expectedURL, expectedProtocol := expected.URL, string(expected.Protocol)
	if evidence.Source == "provider" {
		expectedURL, expectedProtocol = evidence.URL, evidence.Protocol
	}
	if strings.TrimRight(endpoint.URL, "/") != strings.TrimRight(expectedURL, "/") || string(endpoint.Protocol) != expectedProtocol || (evidence.Source == "provider") && evidence.ProfileKind != profileKinds[provider] {
		evidence = Evidence{Source: "endpoint_mismatch"}
		if expected.URL == "" || endpoint.Protocol != expected.Protocol || strings.TrimRight(endpoint.URL, "/") != strings.TrimRight(expected.URL, "/") {
			return config.Capability{}, Evidence{}, false
		}
		var ok bool
		record, ok = embedded[model]
		if !ok {
			return config.Capability{}, Evidence{}, false
		}
	}
	return record, evidence, true
}

// localWire marks evidence whose provider has local wire semantics, which are assertions beyond the provider metadata.
func (catalog *Catalog) localWire(model string, info Evidence) Evidence {
	provider, _, _ := strings.Cut(model, "/")
	for _, parts := range [][]string{{"providers", provider, "replay_fields"}, {"providers", provider, "chat", "output_token_field"}, {"providers", provider, "chat", "effort_parameter"}} {
		key := config.Key(parts)
		for _, layer := range []string{"user_config", "project_config"} {
			if _, present := catalog.Layers[layer][key]; present {
				info.Overrides = append(info.Overrides, key)
				break
			}
		}
	}
	sort.Strings(info.Overrides)
	return info
}

// assertedNames names the models a settings file gives a record table.
func (catalog *Catalog) assertedNames() map[string]bool {
	names := map[string]bool{}
	for _, kind := range []string{"user_config", "project_config"} {
		for name := range catalog.ModelAssertions(kind) {
			names[name] = true
		}
	}
	return names
}

// assertsField reports whether a settings file sets field in the record of model.
func (catalog *Catalog) assertsField(model, field string) bool {
	for _, kind := range []string{"user_config", "project_config"} {
		if fields, ok := catalog.ModelAssertions(kind)[model].(map[string]any); ok {
			if _, present := fields[field]; present {
				return true
			}
		}
	}
	return false
}

// record returns the capability record and evidence of one model, overlaying its downloaded record on first use. Loading already resolved every embedded and locally asserted model, so a record read here gets the same endpoint binding, validation and evidence that loading gives, without local fields. A downloaded record that fails its validation is an error rather than a silent fallback, because the run would otherwise proceed with conservative limits the user never chose.
func (catalog Catalog) record(model string) (config.Capability, Evidence, bool, error) {
	if record, ok := catalog.Models[model]; ok {
		return record, catalog.evidence[model], true, nil
	}
	return catalog.downloaded(model)
}

// downloaded resolves a model from the downloaded records that loading did not overlay.
func (catalog Catalog) downloaded(model string) (config.Capability, Evidence, bool, error) {
	generation := catalog.generation
	provider, id, _ := strings.Cut(model, "/")
	if generation == nil || id == "" {
		return config.Capability{}, Evidence{}, false, nil
	}
	providerData := generation.Providers[provider]
	if providerData == nil || providerData.models != nil {
		return config.Capability{}, Evidence{}, false, nil
	}
	record, evidence, ok, err := providerData.lookup(baseCatalog{Models: generation.Models, Evidence: generation.Evidence}, model, id)
	if err != nil {
		return config.Capability{}, Evidence{}, false, fmt.Errorf("model cache for %s: %w", provider, err)
	}
	if !ok {
		return config.Capability{}, Evidence{}, false, nil
	}
	kinds := map[string]string{provider: config.ProfileKind(provider, catalog.Providers[provider])}
	if record, evidence, ok = catalog.bind(model, record, evidence, generation.Models, kinds); !ok {
		return config.Capability{}, Evidence{}, false, nil
	}
	if err := validateRecords(catalog.Settings, map[string]config.Capability{model: record}); err != nil {
		return config.Capability{}, Evidence{}, false, fmt.Errorf("model data resolution: %w", err)
	}
	return record, catalog.localWire(model, evidence), true, nil
}
