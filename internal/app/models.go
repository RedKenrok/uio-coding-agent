package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/models/listing"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/openaiauth"
	"github.com/RedKenrok/uio-coding-agent/internal/report"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// modelEntry is one row of the model listing, in its text and JSON forms.
// Efforts and Context are null for a model without a record, because a listing alone does not establish them.
type modelEntry struct {
	Model   string `json:"model"`
	Default bool   `json:"default"`
	// Preview marks a model of a provider whose behavior is not yet covered by the stability promise.
	Preview  bool            `json:"preview"`
	Record   bool            `json:"capability_record"`
	Efforts  []string        `json:"efforts"`
	Context  *int64          `json:"context_window"`
	Evidence models.Evidence `json:"evidence"`
}

// modelsListRefreshTimeout bounds automatic per-provider refreshes during "uio models" so one unreachable endpoint never blocks the listing for long.
const modelsListRefreshTimeout = 4 * time.Second

// handleModels lists the models of the selected providers, showing embedded records and fresh caches immediately and refreshing only missing or stale caches in parallel with a short timeout.
func handleModels(invocation *invocation) error {
	if invocation.options.Refresh {
		return refreshModels(invocation)
	}
	ctx, catalog, options, directory, conversationStore, presentation := invocation.ctx, invocation.catalog, invocation.options, invocation.dataDirectory, invocation.store, invocation.presentation
	found := map[string]modelEntry{}
	providers := []string{}
	if options.Provider != "" {
		if catalog.Providers[options.Provider].Protocol == "" {
			return exitcode.With(core.ExitUsage, unknownProvider(catalog.Loaded, options.Provider))
		}
		providers = append(providers, options.Provider)
	} else {
		for provider := range catalog.Providers {
			providers = append(providers, provider)
		}
	}
	now := time.Now()
	var toRefresh []string
	for _, provider := range providers {
		if catalog.Providers[provider].ModelListing == "disabled" {
			continue
		}
		if generation, saved := catalog.ListingObservation(provider); saved && !generation.Stale(now) {
			continue
		}
		toRefresh = append(toRefresh, provider)
	}
	failures := map[string]error{}
	if len(toRefresh) > 0 {
		refreshCtx, cancel := context.WithTimeout(ctx, modelsListRefreshTimeout)
		defer cancel()
		var failureMutex sync.Mutex
		var group sync.WaitGroup
		for _, provider := range toRefresh {
			group.Add(1)
			go func(name string) {
				defer group.Done()
				if err := refreshProvider(refreshCtx, catalog.Loaded, name, directory, conversationStore, presentation); err != nil {
					failureMutex.Lock()
					failures[name] = err
					failureMutex.Unlock()
				}
			}(provider)
		}
		group.Wait()
		refreshed, err := withCatalog(config.LoadPaths(catalog.Path, catalog.ProjectPath))
		if err != nil {
			return exitcode.With(core.ExitFailure, err)
		}
		refreshed.Model = catalog.Model
		catalog = refreshed
	}
	// The listing shows every downloaded record, so it reads the whole catalog.
	if err := catalog.LoadAllModels(); err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	for _, provider := range providers {
		for model, record := range catalog.Models {
			if strings.HasPrefix(model, provider+"/") {
				found[model] = modelEntry{Model: model, Record: true, Evidence: catalog.EvidenceFor(model), Preview: config.Preview(provider, catalog.Providers[provider]), Default: model == catalog.Model, Efforts: append([]string{}, record.Efforts...), Context: positive(record.Context)}
			}
		}
		ids := catalog.ListedModels(provider)
		for _, id := range ids {
			full := provider + "/" + id
			if _, ok := found[full]; !ok {
				generation, _ := catalog.ListingObservation(provider)
				found[full] = modelEntry{
					Model:    full,
					Default:  full == catalog.Model,
					Preview:  config.Preview(provider, catalog.Providers[provider]),
					Evidence: models.Evidence{Source: "provider_list", URL: generation.Source.URL, Protocol: generation.Source.Protocol, ProfileKind: generation.Source.Profile, ObservedAt: &generation.Observed, Stale: generation.Stale(time.Now())},
				}
			}
		}
	}
	keys := []string{}
	for key := range found {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	entries := []modelEntry{}
	for _, key := range keys {
		entries = append(entries, found[key])
	}
	if err := warnUnlisted(presentation, catalog, providers, failures, options.Provider != ""); err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	return invocation.reporter().Write(struct {
		Models []modelEntry `json:"models"`
	}{entries}, func() error {
		printModels(invocation.presentation, entries)
		return nil
	})
}

// positive is a recorded limit, or nil when the record leaves it unset.
func positive(value int64) *int64 {
	if value <= 0 {
		return nil
	}
	return &value
}

// warnUnlisted reports the providers whose model list could not be refreshed. A provider without any saved list, which is how a newly added endpoint starts, gets its own line with the reason and the command to retry, so the empty listing does not look like a server without models. Built-in providers fall back to their embedded records, so a missing key for one of them only adds to the general warning unless the user named it.
func warnUnlisted(presentation *output.Presentation, catalog models.Catalog, providers []string, failures map[string]error, named bool) error {
	general := false
	for _, provider := range providers {
		err := failures[provider]
		if err == nil {
			continue
		}
		_, saved := catalog.ListingObservation(provider)
		if saved || !named && config.ProfileKind(provider, catalog.Providers[provider]) != "custom" {
			general = true
			continue
		}
		if err := presentation.Line(output.Warning, fmt.Sprintf("uio: %s has no saved model list: %v. Fix that, then run \"uio models refresh %s\".", provider, err, provider)); err != nil {
			return err
		}
	}
	if general {
		return presentation.Line(output.Warning, "uio: unavailable model lists; showing capability records for those providers")
	}
	return nil
}

// unknownProvider refuses a provider name that is not configured, naming the nearest configured one.
func unknownProvider(loaded config.Loaded, name string) error {
	if name == config.OIUProviderName {
		return errors.New(config.OIUMissingMessage())
	}
	names := make([]string, 0, len(loaded.Providers))
	for provider := range loaded.Providers {
		names = append(names, provider)
	}
	sort.Strings(names)
	if nearest := textutil.Nearest(name, names); nearest != "" {
		return fmt.Errorf("unknown provider %s; did you mean %s?", name, nearest)
	}
	return fmt.Errorf("unknown provider %s; configured providers: %s", name, strings.Join(names, ", "))
}

// modelMetadata downloads one provider's model list. The subscription provider needs a stored sign-in, so it needs the open store; the others read their key from api_key_command or api_key_env.
func modelMetadata(ctx context.Context, settings config.Settings, provider, directory string, conversationStore *store.Store) (listing.Generation, error) {
	endpoint := settings.Providers[provider]
	var key string
	var err error
	if endpoint.Auth == config.AuthChatGPT {
		if conversationStore == nil {
			return listing.Generation{}, &refreshError{refreshCredentials, errors.New("subscription model credentials unavailable")}
		}
		manager := openaiauth.Manager{Dir: directory, Store: conversationStore}
		key, err = manager.Access(ctx)
		if err != nil {
			return listing.Generation{}, &refreshError{refreshCredentials, errors.New("subscription model credentials unavailable")}
		}
	} else {
		key, err = config.ResolveAPIKey(ctx, provider, endpoint)
		if err != nil {
			return listing.Generation{}, &refreshError{refreshCredentials, err}
		}
		if key == "" && endpoint.KeyEnv != "" {
			return listing.Generation{}, &refreshError{refreshCredentials, errors.New("model list credentials unavailable")}
		}
	}
	generation, err := listing.Fetch(ctx, models.ProviderSource(provider, endpoint), key, nil)
	if err != nil {
		return generation, &refreshError{refreshRequest, err}
	}
	return generation, nil
}

// refreshProvider downloads one provider's model list and stores it beside the settings file for offline use. Entries the listing left out are reported through presentation.
func refreshProvider(ctx context.Context, loaded config.Loaded, provider, directory string, conversationStore *store.Store, presentation *output.Presentation) error {
	generation, err := modelMetadata(ctx, loaded.Settings, provider, directory, conversationStore)
	if err != nil {
		return err
	}
	for _, skipped := range generation.Skipped {
		_ = presentation.Line(output.Warning, "uio: the model list of "+provider+" left out "+textutil.Redact(skipped))
	}
	// Validate field combinations with embedded records before accepting a generation for offline use.
	if err := models.ValidateProviderData(generation); err != nil {
		return &refreshError{refreshConflict, errors.New("provider metadata conflicts with capability limits")}
	}
	if err := listing.Write(ctx, filepath.Dir(loaded.Path), generation, models.CatalogValidation()); err != nil {
		return &refreshError{refreshWrite, err}
	}
	return nil
}

// printModels aligns the listing into columns and marks the configured model with "*". A model whose context window is unknown runs with conservative limits, so the listing ends with the setting that states the real window.
func printModels(presentation *output.Presentation, entries []modelEntry) {
	rows := [][]string{{"", "MODEL", "EFFORT", "CONTEXT", "SOURCE"}}
	current, preview := false, false
	unknownContext := ""
	for _, entry := range entries {
		marker := " "
		if entry.Default {
			marker, current = "*", true
		}
		source := "listed by provider"
		if entry.Record {
			source = recordSource(entry.Evidence)
		}
		if entry.Preview {
			source += ", preview"
			preview = true
		}
		effort, contextWindow := "unknown", "unknown"
		if entry.Record {
			effort = strings.Join(entry.Efforts, " ")
			// A record without effort levels means the model takes no effort setting.
			if effort == "" {
				effort = "provider default"
			}
			if entry.Context != nil {
				contextWindow = report.CompactCount(*entry.Context)
			}
		} else if unknownContext == "" {
			unknownContext = entry.Model
		}
		rows = append(rows, []string{marker, entry.Model, effort, contextWindow, source})
	}
	for _, line := range report.Table(rows) {
		presentation.Println(line)
	}
	if current {
		presentation.Println("\n* configured model")
	}
	if preview {
		presentation.Println("\npreview: the provider works, but its behavior may still change between releases.")
	}
	if unknownContext != "" {
		presentation.Println("\nAn unknown context runs with conservative limits. Set what the server serves:")
		presentation.Println("  uio settings set " + shellWord(config.Key([]string{"models", unknownContext, "context_window"})) + " TOKENS")
	}
}

// recordSource words where a record's values came from, naming the context window's own source when it differs: a window the server listed can be larger than the machine serves, so the user needs to see that it came from the server to know it may need lowering.
func recordSource(evidence models.Evidence) string {
	labels := map[string]string{"builtin": "built-in", "provider": "provider list", "configured": "configured", "user_config": "configured", "project_config": "configured", "fallback": "assumed"}
	label := labels[evidence.Source]
	if label == "" {
		label = evidence.Source
	}
	if field := labels[evidence.Fields["context_window"]]; field != "" && field != label {
		label += ", context " + field
	}
	return label
}
