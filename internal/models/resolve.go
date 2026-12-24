package models

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
)

// Resolve completes a model name with the configured provider and returns its capability record. A model without a record gets the limits assumed for its service, and an effort is only accepted when the record lists it.
func (catalog Catalog) Resolve(model, effort string) (string, config.Capability, error) {
	if model == FakeModel {
		if effort != "" && !slices.Contains(fakeCapability.Efforts, effort) {
			return "", config.Capability{}, fmt.Errorf("unknown effort %q", effort)
		}
		capability := fakeCapability
		// A configured window lets tests and trials fill the scripted model's context quickly, for example to exercise compaction; nothing else of the record changes.
		if configured, ok := catalog.Models[FakeModel]; ok && configured.Context > 0 {
			capability.Context = configured.Context
		}
		return model, capability, nil
	}
	provider, _, _ := strings.Cut(catalog.Model, "/")
	if catalog.DefaultProvider != "" {
		provider = catalog.DefaultProvider
	}
	if catalog.Providers[provider].Protocol == "" {
		provider = "openai"
	}
	prefix, _, slash := strings.Cut(model, "/")
	if slash && prefix == config.OIUProviderName && catalog.Providers[prefix].Protocol == "" {
		return "", config.Capability{}, errors.New(config.OIUMissingMessage())
	}
	if !slash || catalog.Providers[prefix].Protocol == "" {
		model = provider + "/" + model
	}
	prefix, id, _ := strings.Cut(model, "/")
	if id == "" || catalog.Providers[prefix].Protocol == "" {
		return "", config.Capability{}, fmt.Errorf("unknown provider or empty model in %q", model)
	}
	capability, _, verified, err := catalog.record(model)
	if err != nil {
		return "", config.Capability{}, err
	}
	if !verified {
		capability = assumedLimits(catalog.Providers[prefix])
	}
	if capability.Context <= 0 || capability.Output <= 0 {
		return "", capability, fmt.Errorf("invalid capability record for %s", model)
	}
	if err := checkRecordModes(model, capability); err != nil {
		return "", capability, err
	}
	if effort != "" {
		if !slices.Contains(config.EffortLevels, effort) {
			return "", capability, fmt.Errorf("unknown effort %q", effort)
		}
		if !verified {
			return "", capability, fmt.Errorf("no effort capability record for %s; set --effort \"\" or configure [models.%q] in config.toml", model, model)
		}
		if !slices.Contains(capability.Efforts, effort) {
			if len(capability.Efforts) == 0 {
				return "", capability, fmt.Errorf("unsupported effort %q for %s; this capability record allows no explicit effort setting", effort, model)
			}
			return "", capability, fmt.Errorf("unsupported effort %q for %s; supported: %s", effort, model, strings.Join(capability.Efforts, " "))
		}
	}
	return model, capability, nil
}

// ValidateChoices checks the configured model, effort, cache lifetime and subagent policy when settings are written. It resolves the configured values only, so neither the environment nor a sticky conversation choice can hide a mistake in the file.
func (catalog Catalog) ValidateChoices() error {
	_, capability, err := catalog.Resolve(catalog.Model, catalog.Effort)
	if err != nil {
		return err
	}
	if catalog.Cache.TTL != "" && !capability.CacheBreakpoints {
		return ErrCacheTTL
	}
	_, _, err = catalog.SubagentChoice(catalog.Model, catalog.Effort)
	return err
}
