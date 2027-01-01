package models

import (
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/baseurl"
	"github.com/RedKenrok/uio-coding-agent/internal/config"
)

// openAIWindow is the window assumed for an unknown OpenAI model. Its large models cost more above this many input tokens, and a 400,000-token window leaves this much for input next to 128,000 output tokens.
const openAIWindow = 272000

// assumedLimits returns the context window and output ceiling of a model that has no record: those of its service, or small ones for any other server, since it may run a local model.
func assumedLimits(endpoint config.Endpoint) config.Capability {
	if capability, hosted := hostedLimits(endpoint); hosted {
		return capability
	}
	return config.Capability{Context: 65536, Output: 4096}
}

// hostedLimits returns the context window and output ceiling to assume for a model of a hosted service that uio knows, and whether endpoint is one. The hosted services get a window that most of their current models exceed, because a window far below the real one compacts a conversation long before that is needed. A provider's overflow error still compacts the history when the assumption is too high. The output ceilings are what older models of the same service accept, because a request that asks for more is refused. The ChatGPT subscription ignores the requested ceiling, so its value is what its models can write.
func hostedLimits(endpoint config.Endpoint) (capability config.Capability, hosted bool) {
	if endpoint.Auth == config.AuthChatGPT {
		return config.Capability{Context: openAIWindow, Output: 128000}, true
	}
	switch baseurl.Host(endpoint.URL) {
	case "api.openai.com":
		return config.Capability{Context: openAIWindow, Output: 16384}, true
	case "api.anthropic.com":
		return config.Capability{Context: 400000, Output: 32000}, true
	case "generativelanguage.googleapis.com":
		return config.Capability{Context: 1048576, Output: 65536}, true
	}
	return config.Capability{}, false
}

// LacksLimits reports whether uio only guesses the limits of model and its server may state them: nothing states the window, the server is not a hosted service with limits of its own, and its model list is in use.
func (catalog Catalog) LacksLimits(model string) bool {
	provider, _, _ := strings.Cut(model, "/")
	endpoint := catalog.Providers[provider]
	_, hosted := hostedLimits(endpoint)
	return !hosted && endpoint.ModelListing != "disabled" && catalog.assumesWindow(model)
}

// assumesWindow reports whether the context window of model is an assumption, because neither uio, the provider's listing nor the settings state it.
func (catalog Catalog) assumesWindow(model string) bool {
	if model == FakeModel {
		return false
	}
	evidence := catalog.EvidenceFor(model)
	return evidence.Source == "fallback" || evidence.Fields["context_window"] == "fallback"
}
