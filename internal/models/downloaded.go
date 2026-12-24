package models

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/baseurl"
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/models/listing"
)

// ProviderSource names the endpoint a provider's downloaded listing belongs to, so a listing is never applied to a different service.
func ProviderSource(provider string, endpoint config.Endpoint) listing.Source {
	address := strings.TrimRight(endpoint.URL, "/")
	// The end of a socket URL is its query, where a slash is the API root and not a separator to drop.
	if baseurl.IsSocket(endpoint.URL) {
		address = endpoint.URL
	}
	return listing.Source{Provider: provider, URL: address, Protocol: string(endpoint.Protocol), Profile: config.ProfileKind(provider, endpoint), Listing: endpoint.ModelListing}
}

// ValidateProviderData checks a downloaded listing as a whole against the embedded records before it is stored, so a listing that conflicts with the capability limits is refused at refresh rather than at the next run.
func ValidateProviderData(generation listing.Generation) error {
	if err := generation.Validate(); err != nil {
		return err
	}
	base := baseGeneration(embeddedRecords())
	return overlayProviderData(&base, generation)
}

// catalogRules counts changes to what ValidateProviderData accepts. Raise it whenever a change to the overlay or to record validation accepts or refuses records differently, so caches validated under different rules are checked in full again.
const catalogRules = 1

// CatalogValidation names the validation ValidateProviderData applies: the rules and the embedded records that downloaded fields are overlaid on. A cache written under the same name was validated record by record exactly as this build would, so an invocation overlays only the records it uses. Any other cache is validated in full on every load until the next refresh.
var CatalogValidation = sync.OnceValue(func() string {
	base := baseGeneration(embeddedRecords())
	raw, err := json.Marshal(struct {
		Models   map[string]config.Capability
		Evidence map[string]Evidence
	}{base.Models, base.Evidence})
	if err != nil {
		panic(err)
	}
	digest := sha256.Sum256(raw)
	return fmt.Sprintf("%d:%s", catalogRules, hex.EncodeToString(digest[:]))
})

// providerCatalog is the downloaded model data of one provider that the catalog admits.
type providerCatalog struct {
	// Stale reports a listing older than its freshness period, which evidence shows.
	Stale  bool
	listed *listing.Catalog
	// models and evidence hold every overlaid record of a listing validated in full. They are nil for a listing whose records are overlaid when a command first resolves them.
	models   map[string]config.Capability
	evidence map[string]Evidence
	mutex    sync.Mutex
	overlay  *overlayer
	resolved map[string]resolvedRecord
}

// resolvedRecord remembers the outcome of overlaying one record of a listing, so a model resolved twice is overlaid and validated once.
type resolvedRecord struct {
	record   config.Capability
	evidence Evidence
	ok       bool
	err      error
}

// unavailable is the warning for a provider whose listing cannot be read at all.
func unavailable(provider string) string {
	return fmt.Sprintf("model cache for %s unavailable; using embedded/configured data", provider)
}

// incompatible is the warning for a provider whose listing conflicts with the capability limits.
func incompatible(provider string) string {
	return fmt.Sprintf("model cache for %s incompatible; using embedded/configured data", provider)
}

// loadProviderData opens the stored listing of every provider whose model listing is on and adds it to base. A listing that cannot be used is left out with a warning, so the run falls back to embedded and configured records instead of failing.
func loadProviderData(catalog *Catalog, base *baseCatalog, folder string) {
	base.Providers = map[string]*providerCatalog{}
	base.Path = folder
	providers := make([]string, 0, len(catalog.Providers))
	for provider := range catalog.Providers {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	embedded := baseCatalog{Models: base.Models, Evidence: base.Evidence}
	for _, provider := range providers {
		endpoint := catalog.Providers[provider]
		if endpoint.ModelListing == "disabled" {
			continue
		}
		listed, err := listing.Read(folder, ProviderSource(provider, endpoint))
		if err != nil {
			catalog.Warnings = append(catalog.Warnings, unavailable(provider))
			continue
		}
		if listed == nil {
			continue
		}
		providerData := &providerCatalog{Stale: listed.Stale(time.Now()), listed: listed}
		// Records this build has not validated, and effort lists that this provider's settings forbid, are only found by overlaying every record, so such a listing is validated in full.
		if listed.Key != CatalogValidation() || endpoint.Protocol == core.ProtocolChat && endpoint.Chat.EffortField() == "disabled" && listed.SuppliesEfforts() {
			decoded, err := decodeGeneration(providerData, embedded)
			if err != nil {
				catalog.Warnings = append(catalog.Warnings, incompatible(provider))
				continue
			}
			providerData = decoded
		}
		base.Providers[provider] = providerData
	}
}

// decodeGeneration overlays every record of a listing on the embedded records and validates them together, so one invalid record refuses the whole listing.
func decodeGeneration(providerData *providerCatalog, embedded baseCatalog) (*providerCatalog, error) {
	candidate := baseCatalog{Models: maps.Clone(embedded.Models), Evidence: maps.Clone(embedded.Evidence)}
	if candidate.Models == nil {
		candidate.Models, candidate.Evidence = map[string]config.Capability{}, map[string]Evidence{}
	}
	if err := overlayGeneration(&candidate, providerData.listed.Generation, providerData.Stale); err != nil {
		return nil, err
	}
	decoded := &providerCatalog{Stale: providerData.Stale, listed: providerData.listed, models: map[string]config.Capability{}, evidence: map[string]Evidence{}}
	for _, model := range providerData.listed.Models {
		if len(model.Fields) > 0 {
			name := providerData.listed.Source.Provider + "/" + model.ID
			decoded.models[name], decoded.evidence[name] = candidate.Models[name], candidate.Evidence[name]
		}
	}
	return decoded, nil
}

// lookup returns the overlaid record of one model of this provider, overlaying and validating it on first use. An ID-only listing entry is not a capability record.
func (providerData *providerCatalog) lookup(embedded baseCatalog, name, id string) (config.Capability, Evidence, bool, error) {
	if providerData.models != nil {
		record, ok := providerData.models[name]
		return record, providerData.evidence[name], ok, nil
	}
	providerData.mutex.Lock()
	defer providerData.mutex.Unlock()
	if cached, ok := providerData.resolved[name]; ok {
		return cached.record, cached.evidence, cached.ok, cached.err
	}
	if providerData.resolved == nil {
		providerData.resolved = map[string]resolvedRecord{}
		providerData.overlay = newOverlayer(providerData.listed.Source, providerData.listed.Observed, providerData.Stale)
	}
	var outcome resolvedRecord
	if model, found := providerData.listed.Lookup(id); found && len(model.Fields) > 0 {
		_, outcome.record, outcome.evidence, outcome.err = providerData.overlay.record(embedded, model)
		if outcome.err == nil {
			outcome.err = providerData.overlay.validate(name, outcome.record)
		}
		if outcome.err != nil {
			outcome.err = fmt.Errorf("incompatible model data: %w", outcome.err)
		}
		outcome.ok = outcome.err == nil
	}
	providerData.resolved[name] = outcome
	return outcome.record, outcome.evidence, outcome.ok, outcome.err
}

// overlayProviderData overlays a freshly downloaded listing, whose freshness follows from when it was observed.
func overlayProviderData(base *baseCatalog, generation listing.Generation) error {
	return overlayGeneration(base, generation, generation.Stale(time.Now()))
}

// overlayGeneration overlays every record of a listing on base and validates them together, so one invalid record refuses the whole listing.
func overlayGeneration(base *baseCatalog, generation listing.Generation, stale bool) error {
	overlay := newOverlayer(generation.Source, generation.Observed, stale)
	overlay.settings.Models = make(map[string]config.Capability, len(generation.Models))
	for _, model := range generation.Models {
		if len(model.Fields) == 0 {
			continue
		}
		name, record, evidence, err := overlay.record(*base, model)
		if err != nil {
			return err
		}
		overlay.settings.Models[name] = record
		base.Models[name], base.Evidence[name] = record, evidence
	}
	return validateRecords(overlay.settings, overlay.settings.Models)
}

// overlayer applies downloaded fields of one generation to embedded or assumed records. It caches the canonical field envelope of each seed, because a large catalog would otherwise encode the same seed record once per model.
type overlayer struct {
	settings  config.Settings
	templates map[string]map[string]json.RawMessage
	source    listing.Source
	observed  time.Time
	stale     bool
}

// newOverlayer validates records against the default settings with the listing's own endpoint, so a record is judged by the service it came from.
func newOverlayer(source listing.Source, observed time.Time, stale bool) *overlayer {
	settings := config.Defaults()
	settings.Providers[source.Provider] = config.Endpoint{URL: source.URL, Protocol: core.Protocol(source.Protocol)}
	if source.Listing == "openrouter" {
		endpoint := settings.Providers[source.Provider]
		endpoint.Chat.EffortParameter = "openrouter"
		settings.Providers[source.Provider] = endpoint
	}
	return &overlayer{settings: settings, templates: map[string]map[string]json.RawMessage{}, source: source, observed: observed, stale: stale}
}

// validate checks one overlaid record in the settings context the whole generation is validated in.
func (overlay *overlayer) validate(name string, record config.Capability) error {
	return validateRecords(overlay.settings, map[string]config.Capability{name: record})
}

// record lays the downloaded fields of one model over its embedded record, or over the limits assumed for its service when no embedded record describes the same endpoint, and returns the record with evidence naming the source of every field.
func (overlay *overlayer) record(base baseCatalog, model listing.Model) (string, config.Capability, Evidence, error) {
	name := overlay.source.Provider + "/" + model.ID
	record, embedded := base.Models[name]
	// Hosted seed assertions must never accompany metadata from a different service.
	if embedded {
		evidence := base.Evidence[name]
		if evidence.URL != overlay.source.URL || evidence.Protocol != overlay.source.Protocol || evidence.ProfileKind != overlay.source.Profile {
			embedded = false
		}
	}
	if !embedded {
		record = assumedLimits(config.Endpoint{URL: overlay.source.URL})
	}
	seed := ""
	if embedded {
		seed = name
	}
	fields, ok := overlay.templates[seed]
	if !ok {
		raw, err := json.Marshal(record)
		if err != nil {
			return "", config.Capability{}, Evidence{}, err
		}
		if err := json.Unmarshal(raw, &fields); err != nil {
			return "", config.Capability{}, Evidence{}, err
		}
		overlay.templates[seed] = fields
	}
	// Keep the canonical digest envelope, but decode only supplied fields into the typed record.
	fields = maps.Clone(fields)
	observed := overlay.observed
	evidence := Evidence{Source: "provider", URL: overlay.source.URL, Protocol: overlay.source.Protocol, ProfileKind: overlay.source.Profile, Stale: overlay.stale, ObservedAt: &observed, Fields: map[string]string{}}
	for _, field := range capabilityFieldNames {
		if embedded {
			evidence.Fields[field] = "builtin"
		} else {
			evidence.Fields[field] = "fallback"
		}
	}
	for field, value := range model.Fields {
		fields[field] = value
		evidence.Fields[field] = "provider"
		if err := overlayCapabilityField(&record, field, value); err != nil {
			return "", config.Capability{}, Evidence{}, err
		}
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return "", config.Capability{}, Evidence{}, err
	}
	if record.Output > int(record.Context) && model.Fields["max_output_tokens"] == nil {
		record.Output = int(record.Context)
		evidence.Fields["max_output_tokens"] = "fallback"
	}
	digest := sha256.Sum256(raw)
	evidence.Digest = hex.EncodeToString(digest[:])
	return name, record, evidence, nil
}

// capabilityFieldNames lists the JSON names of every record field, so evidence can name a source for each.
var capabilityFieldNames = func() []string {
	recordType := reflect.TypeFor[config.Capability]()
	fields := make([]string, 0, recordType.NumField())
	for i := range recordType.NumField() {
		name := recordType.Field(i).Tag.Get("json")
		if name != "" && name != "-" {
			fields = append(fields, name)
		}
	}
	return fields
}()

// overlayCapabilityField decodes one downloaded field into record.
func overlayCapabilityField(record *config.Capability, field string, raw json.RawMessage) error {
	var target any
	switch field {
	case "context_window":
		target = &record.Context
	case "max_output_tokens":
		target = &record.Output
	case "tool_support":
		target = &record.ToolSupport
	case "image_input":
		target = &record.ImageInput
	case "pdf_input":
		target = &record.PDFInput
	case "image_resize":
		target = &record.ImageResize
	case "thinking":
		target = &record.Thinking
	case "efforts":
		// Supplied lists replace inherited storage rather than mutating another model's seed.
		var values []string
		if err := json.Unmarshal(raw, &values); err != nil {
			return err
		}
		record.Efforts = values
		return nil
	case "effort_map":
		values := maps.Clone(record.EffortMap)
		if err := json.Unmarshal(raw, &values); err != nil {
			return err
		}
		record.EffortMap = values
		return nil
	case "input_price", "output_price", "cache_read_price", "cache_write_price", "cache_write_1h_price":
		// Price pointers are shared by copies of a record; decode a replacement without changing them.
		var price *float64
		if err := json.Unmarshal(raw, &price); err != nil {
			return err
		}
		switch field {
		case "input_price":
			record.InputPrice = price
		case "output_price":
			record.OutputPrice = price
		case "cache_read_price":
			record.CachePrice = price
		case "cache_write_price":
			record.CacheWritePrice = price
		case "cache_write_1h_price":
			record.CacheWrite1hPrice = price
		}
		return nil
	default:
		return fmt.Errorf("unsupported cached model field %q", field)
	}
	return json.Unmarshal(raw, target)
}

// admittedListing returns the admitted catalog of a provider when it is bound to this invocation's endpoint, never another service's cache.
func (catalog Catalog) admittedListing(provider string) *providerCatalog {
	if catalog.generation == nil || catalog.Providers[provider].ModelListing == "disabled" {
		return nil
	}
	providerData := catalog.generation.Providers[provider]
	if providerData == nil || providerData.listed.Source != ProviderSource(provider, catalog.Providers[provider]) {
		return nil
	}
	return providerData
}

// ListedModels returns every identity of a provider's admitted listing, in listing order.
func (catalog Catalog) ListedModels(provider string) []string {
	providerData := catalog.admittedListing(provider)
	if providerData == nil {
		return nil
	}
	ids := make([]string, 0, len(providerData.listed.Models))
	for _, model := range providerData.listed.Models {
		ids = append(ids, model.ID)
	}
	return ids
}

// ListingObservation returns the source and observation time of a provider's admitted listing, without its records.
func (catalog Catalog) ListingObservation(provider string) (listing.Generation, bool) {
	providerData := catalog.admittedListing(provider)
	if providerData == nil {
		return listing.Generation{}, false
	}
	return listing.Generation{Version: 1, Source: providerData.listed.Source, Observed: providerData.listed.Observed}, true
}

// LoadAllModels overlays and validates every record of every admitted listing as a whole, for commands that list or inspect the complete catalog. A listing that fails is left out with the warning loading gives for it.
func (catalog *Catalog) LoadAllModels() error {
	generation := catalog.generation
	if generation == nil {
		return nil
	}
	base := *generation
	base.Providers = maps.Clone(generation.Providers)
	embedded := baseCatalog{Models: generation.Models, Evidence: generation.Evidence}
	providers := make([]string, 0, len(base.Providers))
	for provider := range base.Providers {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	for _, provider := range providers {
		providerData := base.Providers[provider]
		if providerData.models != nil {
			continue
		}
		decoded, err := decodeGeneration(providerData, embedded)
		if err != nil {
			catalog.Warnings = append(catalog.Warnings, incompatible(provider))
			delete(base.Providers, provider)
			continue
		}
		base.Providers[provider] = decoded
	}
	return catalog.apply(base)
}
