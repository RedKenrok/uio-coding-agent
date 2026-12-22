package models

import (
	"path/filepath"
	"strings"
	"testing"
)

// Loading refuses a settings file whose model record could never work: an output limit above the context window, an effort the record cannot send, a price that is not a number, or a model of a provider that is not configured. Refusing at load time reports the mistake before a run fails on it.
func TestCatalogRejectsInvalidRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cases := []struct {
		input string
		want  string
	}{
		{"[models.'openai/custom']\ncontext_window = 100\nmax_output_tokens = 101", "limits"},
		{"[models.'openai/custom']\ncontext_window = 100\nmax_output_tokens = 10\nefforts = ['super']", "effort"},
		{"[models.'openai/custom']\ncontext_window = 100\nmax_output_tokens = 10\ninput_price = nan", "prices"},
		{"[models.'missing/custom']\ncontext_window = 100\nmax_output_tokens = 10", "configured provider"},
	}
	for _, testCase := range cases {
		t.Run(testCase.want, func(t *testing.T) {
			writeConfig(t, path, testCase.input)
			if _, err := loadPaths(path, ""); err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatal(err)
			}
		})
	}
}
