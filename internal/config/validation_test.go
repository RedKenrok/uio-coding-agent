package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestConfigRejectsTyposAndInvalidRecords protects the refusal of invalid values and provider records when settings load, also when the file holds a key this version does not know.
func TestConfigRejectsTyposAndInvalidRecords(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := Path()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		input string
		want  string
	}{
		{"[limits]\nmax_steps = 'many'\ntimout_seconds = 5", "invalid TOML"},
		{"[providers.local]\nprotocol = 'wrong'\nbase_url = 'http://localhost:8000/v1'", "unsupported protocol"},
		{"[providers.local]\nprotocol = 'openai-chat'\nbase_url = 'https://user:password@example.com/v1'", "without credentials"},
		{"[providers.local]\nprotocol = 'openai-chat'\nbase_url = 'http://localhost:8000/v1'\nreplay_fields = ['content']", "replay field"},
	}
	for _, testCase := range cases {
		t.Run(testCase.want+testCase.input[:8], func(t *testing.T) {
			if err := os.WriteFile(path, []byte(testCase.input), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatal(err)
			}
		})
	}
}

// TestUnknownKeysWarn protects settings files written for a newer uio or with a typo: the unknown key is ignored with a warning that names the file and the nearest known key, and the rest of the file still applies.
func TestUnknownKeysWarn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := Path()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("[limits]\nmax_steps = 7\ntimout_seconds = 5\n[future]\nfeature = true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Limits.MaxSteps != 7 {
		t.Fatal(loaded.Limits.MaxSteps)
	}
	warnings := strings.Join(loaded.Warnings, "\n")
	for _, want := range []string{path + ": uio ignores unknown setting \"limits.timout_seconds\"; did you mean limits.timeout_seconds?", "uio ignores unknown setting \"future\""} {
		if !strings.Contains(warnings, want) {
			t.Errorf("missing warning %s in:\n%s", want, warnings)
		}
	}
}
