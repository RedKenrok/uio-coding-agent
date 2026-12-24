package models

import (
	"github.com/RedKenrok/uio-coding-agent/internal/baseurl"
	"github.com/RedKenrok/uio-coding-agent/internal/config"
)

// openAIWindow is the window assumed for an unknown OpenAI model. Its large models cost more above this many input tokens, and a 400,000-token window leaves this much for input next to 128,000 output tokens.
const openAIWindow = 272000

// assumedLimits returns the context window and output ceiling of a model that has no record, judged by the service that hosts it. The hosted services get a window that most of their current models exceed, because a window far below the real one compacts a conversation long before that is needed. Any other server gets a small one, since it may run a local model. A provider's overflow error still compacts the history when the assumption is too high. The output ceilings are what older models of the same service accept, because a request that asks for more is refused. The ChatGPT subscription ignores the requested ceiling, so its value is what its models can write.
func assumedLimits(endpoint config.Endpoint) config.Capability {
	if endpoint.Auth == config.AuthChatGPT {
		return config.Capability{Context: openAIWindow, Output: 128000}
	}
	switch baseurl.Host(endpoint.URL) {
	case "api.openai.com":
		return config.Capability{Context: openAIWindow, Output: 16384}
	case "api.anthropic.com":
		return config.Capability{Context: 400000, Output: 32000}
	case "generativelanguage.googleapis.com":
		return config.Capability{Context: 1048576, Output: 65536}
	}
	return config.Capability{Context: 65536, Output: 4096}
}

// assumesWindow reports whether the context window of model is an assumption, because neither uio, the provider's listing nor the settings state it.
func (catalog Catalog) assumesWindow(model string) bool {
	if model == FakeModel {
		return false
	}
	evidence := catalog.EvidenceFor(model)
	return evidence.Source == "fallback" || evidence.Fields["context_window"] == "fallback"
}
