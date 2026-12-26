package config

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestChooseDefaultModelFromCredentials verifies Plan 1 Item 1: when model is unset, ChooseDefaultModel picks the first provider with available credentials in documented order.
func TestChooseDefaultModelFromCredentials(t *testing.T) {
	for _, name := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "OPENROUTER_API_KEY"} {
		t.Setenv(name, "")
	}
	loaded := Loaded{Settings: Defaults(), Origins: map[string]core.SettingOrigin{}}

	model, reason, fromCreds := ChooseDefaultModel(loaded, false)
	if model != "openai/gpt-6-sol" || fromCreds || reason != "built-in default" {
		t.Fatalf("no credentials: got (%q, %q, %v)", model, reason, fromCreds)
	}

	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	model, reason, fromCreds = ChooseDefaultModel(loaded, false)
	if model != "anthropic/claude-sonnet-5-6" || !fromCreds || reason != "ANTHROPIC_API_KEY" {
		t.Fatalf("anthropic only: got (%q, %q, %v)", model, reason, fromCreds)
	}

	t.Setenv("OPENAI_API_KEY", "sk-openai-test")
	model, reason, fromCreds = ChooseDefaultModel(loaded, false)
	if model != "openai/gpt-6-sol" || !fromCreds || reason != "OPENAI_API_KEY" {
		t.Fatalf("openai precedes anthropic: got (%q, %q, %v)", model, reason, fromCreds)
	}

	model, reason, fromCreds = ChooseDefaultModel(loaded, true)
	if model != "chatgpt/gpt-6-sol" || !fromCreds || reason != "ChatGPT sign-in" {
		t.Fatalf("chatgpt precedes openai: got (%q, %q, %v)", model, reason, fromCreds)
	}

	loaded.Mark("model", "user_config", "/tmp/config.toml")
	loaded.Model = "gemini/gemini-4-carbon"
	model, reason, fromCreds = ChooseDefaultModel(loaded, true)
	if model != "gemini/gemini-4-carbon" || fromCreds || reason != "user config" {
		t.Fatalf("explicit model must win: got (%q, %q, %v)", model, reason, fromCreds)
	}
}

// TestResolveAPIKeyCommandLimit protects the time limit of api_key_command: it holds although the run has a later deadline, a stopped command is reported as timed out, and a program that the command leaves behind does not hold up the key.
func TestResolveAPIKeyCommandLimit(t *testing.T) {
	before := apiKeyCommandTimeout
	apiKeyCommandTimeout = 300 * time.Millisecond
	t.Cleanup(func() { apiKeyCommandTimeout = before })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	started := time.Now()
	if _, err := ResolveAPIKey(ctx, "local", Endpoint{KeyCommand: "sleep 20; echo key"}); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatal(err)
	}
	if key, err := ResolveAPIKey(ctx, "local", Endpoint{KeyCommand: "sleep 20 & echo key"}); err != nil || key != "key" {
		t.Fatal(key, err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatal("the command held up the run for", elapsed)
	}
}

// TestResolveAPIKeyCommand verifies Plan 1 Item 2: api_key_command returns trimmed stdout, never leaks output on failure, and is refused in project settings files.
func TestResolveAPIKeyCommand(t *testing.T) {
	key, err := ResolveAPIKey(context.Background(), "local", Endpoint{KeyCommand: `printf 'secret-from-cmd\n'`})
	if err != nil || key != "secret-from-cmd" {
		t.Fatalf("ResolveAPIKey success = %q, %v", key, err)
	}
	_, err = ResolveAPIKey(context.Background(), "local", Endpoint{KeyCommand: `echo LEAKED_STDOUT; echo LEAKED_STDERR >&2; exit 7`})
	if err == nil || strings.Contains(err.Error(), "LEAKED_STDOUT") || strings.Contains(err.Error(), "LEAKED_STDERR") || !strings.Contains(err.Error(), "exit code 7") {
		t.Fatalf("ResolveAPIKey failure leaked output or wrong error: %v", err)
	}

	// Project settings file setting providers.*.api_key_command must be refused.
	dir := t.TempDir()
	project := filepath.Join(dir, "uio.toml")
	if err := os.WriteFile(project, []byte("[providers.openai]\napi_key_command = \"echo nope\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadPaths("", project); err == nil {
		t.Fatal("expected project settings file setting providers.openai.api_key_command to be refused")
	}
}
