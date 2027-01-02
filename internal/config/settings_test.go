package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/discovery"
)

// projectFor locates the project settings file the way LoadDirectory does.
func projectFor(directory string) (string, error) {
	paths, err := discovery.Locate(directory)
	if err != nil {
		return "", err
	}
	return ProjectPaths(paths)
}

// writeConfig writes a settings file, creating its folder.
func writeConfig(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

// TestPresenceAndRecordMerge protects the layer merge: explicit empty and false values count as set, a later file replaces a key of an earlier one, and every listed setting key can be parsed back.
func TestPresenceAndRecordMerge(t *testing.T) {
	directory := t.TempDir()
	user := filepath.Join(directory, "user.toml")
	project := filepath.Join(directory, "project.toml")
	writeConfig(t, user, "effort = 'low'\n[tools]\nenabled = false\nexecutable_hints = ['git']\n[providers.openrouter]\napi_key_env = 'MY_KEY'\n[models.\"openai/gpt-6-sol\"]\nefforts = ['low','high']\n")
	writeConfig(t, project, "effort = ''\n[limits]\nmax_steps = 50\n[tools]\nenabled = true\nexecutable_hints = []\n[models.\"openai/gpt-6-sol\"]\nefforts = ['high']\n")
	loaded, err := LoadPaths(user, project)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Effort != "" || !loaded.Tools.Enabled || loaded.Tools.ExecutableHints == nil || len(loaded.Tools.ExecutableHints) != 0 || loaded.Origins["limits.max_steps"].Kind != "project_config" {
		t.Fatalf("presence lost: %+v", loaded)
	}
	if provider := loaded.Providers["openrouter"]; provider.KeyEnv != "MY_KEY" || provider.Protocol == "" {
		t.Fatal(provider)
	}
	// The project's field replaces the user's; the rest of the record comes from the catalog, which the models package lays these fields over.
	if record := loaded.Models["openai/gpt-6-sol"]; len(record.Efforts) != 1 || record.Efforts[0] != "high" {
		t.Fatal(record)
	}
	loaded, err = LoadPaths(filepath.Join(directory, "missing"), "")
	if err != nil || loaded.Tools.ExecutableHints != nil {
		t.Fatal(loaded.Tools.ExecutableHints, err)
	}
	for _, entry := range Registry(loaded, loaded.EffectiveOrigin) {
		if _, err = ParseKey(entry.Key); err != nil {
			t.Fatal(entry.Key, err)
		}
	}
}

// TestProjectCandidates protects the choice of the project settings file: the one beside the start folder wins, the one beside the agents folder is the fallback, and no file is a valid answer.
func TestProjectCandidates(t *testing.T) {
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(directory, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, ".git", "config"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(directory, ".git", "objects"), 0700); err != nil {
		t.Fatal(err)
	}
	workingDirectory := filepath.Join(directory, "a", "b")
	if err := os.MkdirAll(workingDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, filepath.Join(directory, "AGENTS.md"), "instructions")
	fallback := filepath.Join(directory, ".agents", "uio.toml")
	writeConfig(t, fallback, "max_steps = 12")
	middle := filepath.Join(directory, "a", ".agents", "uio.toml")
	writeConfig(t, middle, "max_steps = 7")
	projectPath, err := projectFor(workingDirectory)
	if err != nil || projectPath != middle {
		t.Fatal(projectPath, err)
	}
	primary := filepath.Join(workingDirectory, ".agents", "uio.toml")
	writeConfig(t, primary, "")
	projectPath, err = projectFor(workingDirectory)
	if err != nil || projectPath != primary {
		t.Fatal(projectPath, err)
	}
	if err = os.Remove(filepath.Join(directory, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(primary); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(middle); err != nil {
		t.Fatal(err)
	}
	projectPath, err = projectFor(workingDirectory)
	if err != nil || projectPath != fallback {
		t.Fatal(projectPath, err)
	}
	if err = os.Remove(fallback); err != nil {
		t.Fatal(err)
	}
	projectPath, err = projectFor(workingDirectory)
	if err != nil || projectPath != "" {
		t.Fatal(projectPath, err)
	}
}

// TestConcurrentEditsAndRollback protects that simultaneous edits of different keys all land, that an invalid edit leaves the file byte for byte unchanged, and that the file stays private to the user.
func TestConcurrentEditsAndRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	var waitGroup sync.WaitGroup
	for key, value := range map[string]string{"limits.max_steps": "20", "output.verbosity": "'quiet'", "tools.executable_hints": "[]", "effort": "'low'"} {
		waitGroup.Go(func() {
			if err := Edit(path, key, &value, nil); err != nil {
				t.Error(err)
			}
		})
	}
	waitGroup.Wait()
	loaded, err := LoadPaths(path, "")
	if err != nil || loaded.Limits.MaxSteps != 20 || loaded.Output.Verbosity != "quiet" || loaded.Effort != "low" || loaded.Tools.ExecutableHints == nil {
		t.Fatal(loaded, err)
	}
	old, _ := os.ReadFile(path)
	bad := "-1"
	if err = Edit(path, "limits.max_steps", &bad, nil); err == nil {
		t.Fatal("accepted invalid limit")
	}
	current, _ := os.ReadFile(path)
	if string(current) != string(old) {
		t.Fatal("changed invalid candidate")
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0600 {
		t.Fatal(info.Mode())
	}
}

// TestHintValidation protects the rules for executable hint names and the refusal of keys that do not name a public leaf setting.
func TestHintValidation(t *testing.T) {
	for _, name := range []string{"", ".", "..", "-go", "go test", "/bin/go", "gó", "foo\nbar"} {
		settings := Defaults()
		settings.Tools.ExecutableHints = []string{name}
		if settings.ValidateLimits() == nil {
			t.Fatal(name)
		}
	}
	settings := Defaults()
	settings.Tools.ExecutableHints = []string{"go", "go"}
	if settings.ValidateLimits() == nil {
		t.Fatal("duplicate")
	}
	for _, key := range []string{"Path", "limits", "providers.openai", "models.\"openai/gpt-6-sol\"", "tools.api_key"} {
		if _, err := ParseKey(key); err == nil {
			t.Fatal(key)
		}
	}
}

// TestSettingsEntryJSONFixture compares the JSON of a settings entry with the published fixture, so the documented contract of "uio settings" stays accurate.
func TestSettingsEntryJSONFixture(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "uio.toml")
	writeConfig(t, path, "[limits]\nmax_steps = 50\n")
	loaded, err := LoadPaths(filepath.Join(directory, "missing"), path)
	if err != nil {
		t.Fatal(err)
	}
	var entry Entry
	for _, candidate := range Registry(loaded, loaded.EffectiveOrigin) {
		if candidate.Key == "limits.max_steps" {
			entry = candidate
		}
	}
	entry.Source.Path = "PROJECT/uio.toml"
	actual, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile("../../testdata/settings/max-steps.json")
	if err != nil {
		t.Fatal(err)
	}
	var want, got any
	if err = json.Unmarshal(fixture, &want); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(actual, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("fixture mismatch: %s", actual)
	}
}

// TestThemeRegistryFixture compares the JSON of the theme entry, which has allowed values, with the published fixture.
func TestThemeRegistryFixture(t *testing.T) {
	path := filepath.Join(t.TempDir(), "user.toml")
	writeConfig(t, path, "[output]\ntheme = 'light'\n")
	loaded, err := LoadPaths(path, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range Registry(loaded, loaded.EffectiveOrigin) {
		if entry.Key != "output.theme" {
			continue
		}
		entry.Source.Path = "USER/uio.toml"
		encoded, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		var got, want any
		if err := json.Unmarshal(encoded, &got); err != nil {
			t.Fatal(err)
		}
		fixture, err := os.ReadFile("../../testdata/settings/output-theme.json")
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(fixture, &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("fixture mismatch: %s", encoded)
		}
		return
	}
	t.Fatal("missing theme entry")
}

// TestEncodePlainCommandLineValues protects the conversion of plain command-line text into TOML literals by setting type, and that errors name the expected value instead of mentioning TOML.
func TestEncodePlainCommandLineValues(t *testing.T) {
	for _, testCase := range []struct{ key, input, want string }{
		{"effort", "low", "'low'"},
		{"effort", `"low"`, `"low"`},
		{"effort", "", "''"},
		{"model", "true", "'true'"},
		{"limits.max_steps", "12", "12"},
		{"tools.enabled", "false", "false"},
		{"tools.executable_hints", "git, rg", "['git', 'rg']"},
		{"tools.executable_hints", "", "[]"},
		{"tools.executable_hints", "[]", "[]"},
		{"checks.commands", "go vet ./...", "['go vet ./...']"},
		{"checks.commands", `["go test -tags a,b ./..."]`, `["go test -tags a,b ./..."]`},
	} {
		got, err := Encode(testCase.key, testCase.input)
		if err != nil || got != testCase.want {
			t.Errorf("%s %q: got %q, %v; want %q", testCase.key, testCase.input, got, err, testCase.want)
		}
	}
	for _, testCase := range []struct{ key, input string }{{"limits.max_steps", "many"}, {"tools.enabled", "yes"}, {"tools.enabled", "'false'"}} {
		if _, err := Encode(testCase.key, testCase.input); err == nil || strings.Contains(err.Error(), "TOML") {
			t.Errorf("%s %q: %v", testCase.key, testCase.input, err)
		}
	}
	// A comma can be part of a command, so a command list never splits on one; a repeated key gives one command per value instead.
	if _, err := Encode("checks.commands", "go test -tags a,b ./..."); err == nil || !strings.Contains(err.Error(), "repeat the key") {
		t.Errorf("an ambiguous command list was accepted: %v", err)
	}
	if got, err := EncodeValues("checks.commands", []string{"go vet ./...", "go test -tags a,b ./..."}); err != nil || got != "['go vet ./...', 'go test -tags a,b ./...']" {
		t.Errorf("repeated values: %q, %v", got, err)
	}
	if _, err := EncodeValues("effort", []string{"low", "high"}); err == nil {
		t.Error("a single-value key accepted two values")
	}
}
