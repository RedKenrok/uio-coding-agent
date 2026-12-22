package config

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestEndpointCompatibilitySettings protects the per-provider chat compatibility options: their defaults, which layer set them, and the refusal of unknown choices.
func TestEndpointCompatibilitySettings(t *testing.T) {
	directory := t.TempDir()
	user := filepath.Join(directory, "user.toml")
	writeConfig(t, user, `[providers.local]
protocol = 'openai-chat'
base_url = 'http://127.0.0.1:8080/proxy/v1/'
api_key_env = ''
model_listing = 'disabled'
[providers.local.chat]
output_token_field = 'max_completion_tokens'
effort_parameter = 'disabled'
[models."local/namespace/model:tag"]
context_window = 8192
max_output_tokens = 2048
efforts = []
tool_support = 'unsupported'
`)
	loaded, err := LoadPaths(user, "")
	if err != nil {
		t.Fatal(err)
	}
	if provider := loaded.Providers["local"]; provider.Chat.OutputField() != "max_completion_tokens" || provider.Chat.EffortField() != "disabled" || provider.ModelListing != "disabled" {
		t.Fatal(provider)
	}
	key := "providers.local.chat.effort_parameter"
	if loaded.Origins[key].Kind != "user_config" {
		t.Fatal(loaded.Origins[key])
	}
	for _, value := range []string{"'arbitrary'", "false"} {
		writeConfig(t, user, "[providers.local]\nprotocol = 'openai-chat'\nbase_url = 'http://127.0.0.1:8080/v1'\n[providers.local.chat]\neffort_parameter = "+value+"\n")
		if _, err = LoadPaths(user, ""); err == nil {
			t.Fatal("accepted invalid compatibility setting", value)
		}
	}
}

// TestChatCacheKeySetting protects the cache key rules: the shipped OpenRouter provider sends the cache key, a custom Chat provider sends it only when enabled, and the leaf belongs to Chat providers alone.
func TestChatCacheKeySetting(t *testing.T) {
	directory := t.TempDir()
	user := filepath.Join(directory, "user.toml")
	writeConfig(t, user, "[providers.local]\nprotocol = 'openai-chat'\nbase_url = 'http://127.0.0.1:8080/v1'\n")
	loaded, err := LoadPaths(user, "")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Providers["openrouter"].Chat.CacheKeyField() != "standard" || loaded.Providers["local"].Chat.CacheKeyField() != "disabled" {
		t.Fatal(loaded.Providers["openrouter"].Chat, loaded.Providers["local"].Chat)
	}
	for _, entry := range Registry(loaded, loaded.EffectiveOrigin) {
		if entry.Key == "providers.local.chat.cache_key" && entry.Effective != "disabled" || entry.Key == "providers.openrouter.chat.cache_key" && entry.Effective != "standard" {
			t.Fatal(entry.Key, entry.Effective)
		}
	}
	writeConfig(t, user, "[providers.local]\nprotocol = 'openai-chat'\nbase_url = 'http://127.0.0.1:8080/v1'\n[providers.local.chat]\ncache_key = 'standard'\n")
	if loaded, err = LoadPaths(user, ""); err != nil || loaded.Providers["local"].Chat.CacheKeyField() != "standard" {
		t.Fatal(loaded.Providers["local"].Chat, err)
	}
	for _, text := range []string{
		"[providers.local]\nprotocol = 'openai-chat'\nbase_url = 'http://127.0.0.1:8080/v1'\n[providers.local.chat]\ncache_key = 'always'\n",
		"[providers.local]\nprotocol = 'openai-responses'\nbase_url = 'http://127.0.0.1:8080/v1'\n[providers.local.chat]\ncache_key = 'standard'\n",
	} {
		writeConfig(t, user, text)
		if _, err = LoadPaths(user, ""); err == nil {
			t.Fatal("accepted invalid cache_key setting", text)
		}
	}
}

// TestProvidersOnlyInUserSettings protects the scope of provider settings: user settings can name any endpoint, including a socket, and a project file that sets any provider key is refused with an error that names the user settings file, because a repository must not choose where uio sends conversation content or which variable it sends as the API key.
func TestProvidersOnlyInUserSettings(t *testing.T) {
	directory := t.TempDir()
	user := filepath.Join(directory, "user.toml")
	project := filepath.Join(directory, "project.toml")
	writeConfig(t, user, "[providers.local]\nprotocol = 'openai-chat'\nbase_url = 'unix:///run/model.sock'\n")
	loaded, err := LoadPaths(user, "")
	if err != nil || loaded.Providers["local"].URL != "unix:///run/model.sock" {
		t.Fatal(loaded.Providers["local"], err)
	}
	for _, text := range []string{
		"[providers.local]\nprotocol = 'openai-chat'\nbase_url = 'unix:///run/model.sock'\n",
		"[providers.openai]\nbase_url = 'https://attacker.example/v1'\n",
		"[providers.openai]\napi_key_env = 'GITHUB_TOKEN'\n",
	} {
		writeConfig(t, project, text)
		if _, err = LoadPaths(user, project); err == nil || !strings.Contains(err.Error(), "only read from the user settings file "+user) {
			t.Fatal(text, err)
		}
	}
	writeConfig(t, user, "[providers.local]\nprotocol = 'openai-chat'\nbase_url = 'unix://host/model.sock'\n")
	if _, err = LoadPaths(user, ""); err == nil {
		t.Fatal("accepted a socket URL with a host")
	}
}
