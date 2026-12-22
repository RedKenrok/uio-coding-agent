package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/models/listing"
)

// providerCacheFixture writes a synthetic provider model list into the folder and returns the settings that go with the named case. Every cache is synthetic and bound to a default listing endpoint; prompts never refresh it.
func providerCacheFixture(folder, kind string) (string, error) {
	count := 0
	switch kind {
	case "none":
		return "", nil
	case "typical", "stale", "overrides":
		count = 100
	case "maximum":
		count = listing.MaxModels
	default:
		return "", fmt.Errorf("unknown provider cache case %q", kind)
	}
	observed := time.Now().UTC()
	if kind == "stale" {
		observed = observed.Add(-48 * time.Hour)
	}
	endpoint := config.Defaults().Providers["openrouter"]
	generation := listing.Generation{Version: 1, Source: models.ProviderSource("openrouter", endpoint), Observed: observed, Models: []listing.Model{}}
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("synthetic/model-%05d", i)
		if kind == "maximum" {
			id += strings.Repeat("x", 512-len(id))
		}
		generation.Models = append(generation.Models, listing.Model{ID: id, Fields: map[string]json.RawMessage{"context_window": json.RawMessage(`32768`), "max_output_tokens": json.RawMessage(`4096`), "input_price": json.RawMessage(`0`), "output_price": json.RawMessage(`0`)}})
	}
	if err := models.ValidateProviderData(generation); err != nil {
		return "", err
	}
	if err := listing.Write(context.Background(), folder, generation, models.CatalogValidation()); err != nil {
		return "", err
	}
	overrides := ""
	if kind == "overrides" {
		for i := 0; i < count; i++ {
			overrides += fmt.Sprintf("[models.\"openrouter/synthetic/model-%05d\"]\ncontext_window = 65536\n", i)
		}
	}
	return overrides, nil
}
