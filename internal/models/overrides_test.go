package models

import (
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
)

// A model chosen with a flag resolves with that model's own effort list, so an effort the record does not offer is refused, while a model of another configured provider still resolves even without a record.
func TestOverriddenModelAndEffort(t *testing.T) {
	model := "openai/gpt-6-sol"
	catalog := embeddedCatalog(t)
	if err := catalog.Override(config.Overrides{Model: &model}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := catalog.Resolve("gpt-6-sol", "minimal"); err == nil || !strings.Contains(err.Error(), "low medium high") {
		t.Fatal(err)
	}
	catalog.Providers["openrouter"] = config.Endpoint{Protocol: "openai-chat"}
	model, _, err := catalog.Resolve("openrouter/openai/gpt-x", "")
	if err != nil || model != "openrouter/openai/gpt-x" {
		t.Fatal(model, err)
	}
}

// A model flag without a provider prefix is completed with the provider of the configured model, not with a built-in default, so users of one provider can type short names.
func TestBareModelFlagUsesConfiguredProvider(t *testing.T) {
	catalog := embeddedCatalog(t)
	catalog.Model = "chatgpt/gpt-6-sol"
	model := "gpt-6-sol"
	if err := catalog.Override(config.Overrides{Model: &model}); err != nil {
		t.Fatal(err)
	}
	resolved, _, err := catalog.Resolve(catalog.Model, catalog.Effort)
	if err != nil || resolved != "chatgpt/gpt-6-sol" {
		t.Fatal(resolved, err)
	}
}
