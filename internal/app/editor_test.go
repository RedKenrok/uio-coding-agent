package app

import (
	"os/exec"
	"strings"
	"testing"
)

// TestResolveEditor protects the editor selection order: VISUAL, then EDITOR, then the first available of nano, pico, vim and vi on PATH, and an actionable error when none are available.
func TestResolveEditor(test *testing.T) {
	testCases := []struct {
		name           string
		environment    map[string]string
		availablePaths map[string]string
		wantEditor     string
		wantError      string
	}{
		{
			name:           "visual wins over editor and fallbacks",
			environment:    map[string]string{"VISUAL": " code --wait ", "EDITOR": "ed"},
			availablePaths: map[string]string{"nano": "/usr/bin/nano"},
			wantEditor:     "code --wait",
		},
		{
			name:           "editor wins when visual is empty or whitespace",
			environment:    map[string]string{"VISUAL": "   ", "EDITOR": "hx"},
			availablePaths: map[string]string{"nano": "/usr/bin/nano"},
			wantEditor:     "hx",
		},
		{
			name:           "nano is first fallback",
			environment:    map[string]string{},
			availablePaths: map[string]string{"nano": "/usr/bin/nano", "pico": "/usr/bin/pico", "vim": "/usr/bin/vim", "vi": "/usr/bin/vi"},
			wantEditor:     "nano",
		},
		{
			name:           "pico is second fallback",
			environment:    map[string]string{},
			availablePaths: map[string]string{"pico": "/usr/bin/pico", "vim": "/usr/bin/vim", "vi": "/usr/bin/vi"},
			wantEditor:     "pico",
		},
		{
			name:           "vim is third fallback",
			environment:    map[string]string{},
			availablePaths: map[string]string{"vim": "/usr/bin/vim", "vi": "/usr/bin/vi"},
			wantEditor:     "vim",
		},
		{
			name:           "vi is last fallback",
			environment:    map[string]string{},
			availablePaths: map[string]string{"vi": "/usr/bin/vi"},
			wantEditor:     "vi",
		},
		{
			name:           "whitespace editor falls through to available fallback",
			environment:    map[string]string{"VISUAL": "", "EDITOR": "\t"},
			availablePaths: map[string]string{"vim": "/path with spaces/vim"},
			wantEditor:     "vim",
		},
		{
			name:           "missing editor returns actionable error",
			environment:    map[string]string{},
			availablePaths: map[string]string{},
			wantError:      "no editor found",
		},
	}

	for _, testCase := range testCases {
		test.Run(testCase.name, func(subtest *testing.T) {
			lookupEnvironment := func(key string) string {
				return testCase.environment[key]
			}
			lookPath := func(name string) (string, error) {
				if path, ok := testCase.availablePaths[name]; ok {
					return path, nil
				}
				return "", exec.ErrNotFound
			}
			editor, resolveError := resolveEditor(lookupEnvironment, lookPath)
			if testCase.wantError != "" {
				if resolveError == nil || !strings.Contains(resolveError.Error(), testCase.wantError) {
					subtest.Fatalf("got (%q, %v), want error containing %q", editor, resolveError, testCase.wantError)
				}
				return
			}
			if resolveError != nil {
				subtest.Fatalf("unexpected error: %v", resolveError)
			}
			if editor != testCase.wantEditor {
				subtest.Fatalf("got %q, want %q", editor, testCase.wantEditor)
			}
		})
	}
}
