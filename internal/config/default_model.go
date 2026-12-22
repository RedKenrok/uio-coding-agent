package config

import (
	"os"

	"github.com/RedKenrok/uio-coding-agent/internal/baseurl"
)

// defaultProviderChoice pairs a built-in provider with the default model used when that provider is selected automatically from available credentials.
type defaultProviderChoice struct {
	provider string
	model    string
}

// DefaultProviderOrder lists the built-in providers checked in order when no model is explicitly configured. Cloud credentials come before oiu because a set key is the more explicit choice.
var DefaultProviderOrder = []defaultProviderChoice{
	{provider: "chatgpt", model: "chatgpt/gpt-6-sol"},
	{provider: "openai", model: "openai/gpt-6-sol"},
	{provider: "anthropic", model: "anthropic/claude-sonnet-5-6"},
	{provider: "gemini", model: "gemini/gemini-4-carbon"},
	{provider: "openrouter", model: "openrouter/openai/gpt-6-sol"},
	{provider: OIUProviderName, model: OIUProviderName + "/"},
}

// ChooseDefaultModel returns the model a fresh prompt would use and why. When model is explicitly configured (via flag, project config or user config), it keeps that model and reports its origin. Otherwise it inspects available credentials in DefaultProviderOrder (ChatGPT sign-in, OPENAI_API_KEY, ANTHROPIC_API_KEY, GEMINI_API_KEY, OPENROUTER_API_KEY, oiu discovery) and returns the first matching provider's default model with fromCredentials=true. For oiu, which has no fixed model ID, the returned model is "oiu/" so the caller resolves the first model from oiu's /v1/models listing.
func ChooseDefaultModel(loaded Loaded, subscriptionSignedIn bool) (model, reason string, fromCredentials bool) {
	if loaded.Present("model") {
		origin := loaded.EffectiveOrigin([]string{"model"})
		switch origin.Kind {
		case "flag":
			return loaded.Model, "flag " + origin.Detail, false
		case "project_config":
			return loaded.Model, "project config", false
		case "user_config":
			return loaded.Model, "user config", false
		default:
			return loaded.Model, origin.Kind, false
		}
	}
	for _, candidate := range DefaultProviderOrder {
		endpoint, exists := loaded.Providers[candidate.provider]
		if !exists || endpoint.Protocol == "" {
			continue
		}
		if endpoint.Auth == AuthChatGPT {
			if subscriptionSignedIn {
				return candidate.model, "ChatGPT sign-in", true
			}
			continue
		}
		if endpoint.KeyCommand != "" {
			return candidate.model, "providers." + candidate.provider + ".api_key_command", true
		}
		if endpoint.KeyEnv != "" && os.Getenv(endpoint.KeyEnv) != "" {
			return candidate.model, endpoint.KeyEnv, true
		}
		if candidate.provider == OIUProviderName && endpoint.KeyEnv == "" && oiuEndpointAvailable(endpoint) {
			reason := "providers.oiu"
			if loaded.EffectiveOrigin([]string{"providers", OIUProviderName, "base_url"}).Kind == "oiu_discovery" {
				reason = "oiu discovery"
			}
			return candidate.model, reason, true
		}
	}
	return loaded.Model, "built-in default", false
}

// oiuEndpointAvailable reports whether a configured or discovered oiu endpoint has usable access without an API key environment variable.
func oiuEndpointAvailable(endpoint Endpoint) bool {
	if endpoint.URL == "" {
		return false
	}
	if baseurl.IsSocket(endpoint.URL) {
		return true
	}
	if endpoint.KeyFile != "" {
		info, err := os.Stat(endpoint.KeyFile)
		return err == nil && info.Mode().IsRegular()
	}
	return true
}
