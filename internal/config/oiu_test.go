package config

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeOIUDiscoveryFile creates ~/Library/Application Support/oiu/endpoint.json inside homeDir with the given raw JSON payload.
func writeOIUDiscoveryFile(t *testing.T, homeDir, body string) string {
	t.Helper()
	path := filepath.Join(homeDir, "Library", "Application Support", "oiu", "endpoint.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestOIUDiscoveryMissingFileIsSilent verifies that a missing endpoint.json produces no error and leaves oiu absent from loaded providers and default selection.
func TestOIUDiscoveryMissingFileIsSilent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, name := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "OPENROUTER_API_KEY"} {
		t.Setenv(name, "")
	}
	discovered := DiscoverOIU()
	if discovered.Found || discovered.Err != nil {
		t.Fatalf("expected missing discovery file without error, got %+v", discovered)
	}
	loaded, err := LoadPaths(filepath.Join(t.TempDir(), "config.toml"), "")
	if err != nil {
		t.Fatalf("LoadPaths failed with missing endpoint.json: %v", err)
	}
	if _, exists := loaded.Providers[OIUProviderName]; exists {
		t.Fatalf("expected oiu to be absent when endpoint.json is missing")
	}
	model, reason, fromCredentials := ChooseDefaultModel(loaded, false)
	if model != "openai/gpt-6-sol" || fromCredentials || reason != "built-in default" {
		t.Fatalf("expected built-in default when no credentials and no oiu, got (%q, %q, %v)", model, reason, fromCredentials)
	}
}

// TestOIUDiscoverySocketFirstAndPrecedence verifies Unix socket priority over HTTP/HTTPS, default credential ordering after cloud keys, and user config merging over discovered defaults.
func TestOIUDiscoverySocketFirstAndPrecedence(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	for _, name := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "OPENROUTER_API_KEY"} {
		t.Setenv(name, "")
	}
	payload, _ := json.Marshal(map[string]any{
		"version": 1,
		"socket":  "/tmp/oiu-test.sock",
		"apis":    []string{"openai-chat", "openai-responses", "anthropic-messages"},
		"https":   map[string]any{"url": "https://127.0.0.1:8443", "api_key_file": "/tmp/key"},
		"http":    map[string]any{"url": "http://127.0.0.1:11435", "api_key_file": "/tmp/key"},
	})
	discoveryPath := writeOIUDiscoveryFile(t, homeDir, string(payload))

	loaded, err := LoadPaths(filepath.Join(t.TempDir(), "config.toml"), "")
	if err != nil {
		t.Fatalf("LoadPaths failed: %v", err)
	}
	endpoint, exists := loaded.Providers[OIUProviderName]
	if !exists {
		t.Fatal("expected discovered oiu provider")
	}
	if endpoint.URL != "unix:///tmp/oiu-test.sock" || endpoint.Protocol != "openai-chat" || endpoint.KeyEnv != "" || endpoint.KeyFile != "" || endpoint.Chat.CacheKey != "standard" {
		t.Fatalf("unexpected discovered oiu endpoint: %+v", endpoint)
	}
	origin := loaded.EffectiveOrigin([]string{"providers", OIUProviderName, "base_url"})
	if origin.Kind != "oiu_discovery" || origin.Path != discoveryPath {
		t.Fatalf("unexpected origin for discovered oiu base_url: %+v", origin)
	}

	// With no cloud keys, ChooseDefaultModel picks oiu.
	model, reason, fromCredentials := ChooseDefaultModel(loaded, false)
	if model != "oiu/" || !fromCredentials || reason != "oiu discovery" {
		t.Fatalf("expected oiu discovery default, got (%q, %q, %v)", model, reason, fromCredentials)
	}

	// Any cloud credential comes before oiu.
	t.Setenv("OPENROUTER_API_KEY", "sk-or-test")
	model, reason, fromCredentials = ChooseDefaultModel(loaded, false)
	if model != "openrouter/openai/gpt-6-sol" || !fromCredentials || reason != "OPENROUTER_API_KEY" {
		t.Fatalf("expected openrouter before oiu, got (%q, %q, %v)", model, reason, fromCredentials)
	}
}

// TestOIUDiscoveryHTTPFallbackAndKeyFile verifies HTTPS and HTTP fallback when socket is absent and ResolveAPIKey reads the referenced api_key_file without leaking errors.
func TestOIUDiscoveryHTTPFallbackAndKeyFile(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	keyPath := filepath.Join(homeDir, "oiu-key")
	if err := os.WriteFile(keyPath, []byte("secret-oiu-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{
		"version": 1,
		"apis":    []string{"openai-chat"},
		"https":   map[string]any{"url": "https://127.0.0.1:8443", "api_key_file": keyPath},
		"http":    map[string]any{"url": "http://127.0.0.1:11435", "api_key_file": keyPath},
	})
	writeOIUDiscoveryFile(t, homeDir, string(payload))

	loaded, err := LoadPaths(filepath.Join(t.TempDir(), "config.toml"), "")
	if err != nil {
		t.Fatalf("LoadPaths failed: %v", err)
	}
	endpoint := loaded.Providers[OIUProviderName]
	if endpoint.URL != "https://127.0.0.1:8443/v1" || endpoint.KeyFile != keyPath {
		t.Fatalf("expected HTTPS fallback with /v1 and key file, got %+v", endpoint)
	}
	key, err := ResolveAPIKey(context.Background(), OIUProviderName, endpoint)
	if err != nil || key != "secret-oiu-token" {
		t.Fatalf("ResolveAPIKey from KeyFile = (%q, %v)", key, err)
	}

	// Removing https falls back to http.
	httpPayload, _ := json.Marshal(map[string]any{
		"version": 1,
		"apis":    []string{"openai-chat"},
		"http":    map[string]any{"url": "http://127.0.0.1:11435", "api_key_file": keyPath},
	})
	writeOIUDiscoveryFile(t, homeDir, string(httpPayload))
	loaded, err = LoadPaths(filepath.Join(t.TempDir(), "config.toml"), "")
	if err != nil {
		t.Fatalf("LoadPaths failed on http fallback: %v", err)
	}
	if loaded.Providers[OIUProviderName].URL != "http://127.0.0.1:11435/v1" {
		t.Fatalf("expected HTTP fallback with /v1, got %+v", loaded.Providers[OIUProviderName])
	}
}

// TestOIUDiscoveryUnknownVersionRefused verifies that an unknown version in endpoint.json is refused with a message naming that version, unless user settings explicitly override providers.oiu.base_url.
func TestOIUDiscoveryUnknownVersionRefused(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	writeOIUDiscoveryFile(t, homeDir, `{"version": 2, "socket": "/tmp/oiu.sock"}`)

	_, err := LoadPaths(filepath.Join(t.TempDir(), "config.toml"), "")
	if err == nil || !strings.Contains(err.Error(), "version 2") {
		t.Fatalf("expected error naming unsupported version 2, got %v", err)
	}

	// Explicit user override of providers.oiu.base_url bypasses the incompatible discovery file.
	userConfig := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(userConfig, []byte("[providers.oiu]\nprotocol = \"openai-chat\"\nbase_url = \"unix:///tmp/manual.sock\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadPaths(userConfig, "")
	if err != nil {
		t.Fatalf("expected manual providers.oiu override to succeed, got %v", err)
	}
	if loaded.Providers[OIUProviderName].URL != "unix:///tmp/manual.sock" {
		t.Fatalf("expected manual URL, got %+v", loaded.Providers[OIUProviderName])
	}
}
