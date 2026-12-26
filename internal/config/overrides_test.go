package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPrecedence protects the order of settings sources: a flag beats the settings files, the origin records which source won, and the environment variables that once copied settings change nothing.
func TestPrecedence(t *testing.T) {
	t.Setenv("UIO_MODEL", "openai/gpt-6-sol")
	t.Setenv("UIO_MAX_STEPS", "3")
	loaded := Loaded{Settings: Defaults()}
	model := loaded.Model
	steps := 7
	if err := loaded.Override(Overrides{MaxSteps: &steps}); err != nil || loaded.Limits.MaxSteps != 7 || loaded.Origins["limits.max_steps"].Kind != "flag" {
		t.Fatal(err, loaded.Limits.MaxSteps)
	}
	if loaded.Model != model {
		t.Fatal(loaded.Model, loaded.Origins["model"])
	}
}

// TestBareModelFlagKeepsConfiguredProvider protects the default provider that completes a model flag without a provider prefix: it comes from the configured model, not from the flag.
func TestBareModelFlagKeepsConfiguredProvider(t *testing.T) {
	loaded := Loaded{Settings: Defaults()}
	loaded.Model = "chatgpt/gpt-6-sol"
	model := "gpt-6-sol"
	if err := loaded.Override(Overrides{Model: &model}); err != nil {
		t.Fatal(err)
	}
	if loaded.Model != "gpt-6-sol" || loaded.DefaultProvider != "chatgpt" {
		t.Fatal(loaded.Model, loaded.DefaultProvider)
	}
}

// TestNetworkOverride protects --network and --network=on, the ways to widen sandbox network access for one prompt without editing settings.
func TestNetworkOverride(t *testing.T) {
	loaded := Loaded{Settings: Defaults()}
	if err := loaded.Override(Overrides{Network: "proxy"}); err != nil || loaded.Sandbox.Network != "proxy" || loaded.Origins["sandbox.network"].Kind != "flag" {
		t.Fatal(err, loaded.Sandbox, loaded.Origins["sandbox.network"])
	}
	if err := loaded.Override(Overrides{Network: "on"}); err != nil || loaded.Sandbox.Network != "on" || loaded.Origins["sandbox.network"].Kind != "flag" {
		t.Fatal(err, loaded.Sandbox, loaded.Origins["sandbox.network"])
	}
}

// TestSandboxPaths protects the path rules: absolute and ~/ paths are accepted, a relative path is refused because its meaning would depend on where uio starts, and a project file that loosens the sandbox is described for the trust question.
func TestSandboxPaths(t *testing.T) {
	settings := Defaults()
	settings.Sandbox.ReadPaths = []string{"/opt/toolchain", "~/sdk"}
	if err := settings.ValidateLimits(); err != nil {
		t.Fatal(err)
	}
	settings.Sandbox.WritePaths = []string{"../sibling"}
	if err := settings.ValidateLimits(); err == nil {
		t.Fatal("a relative sandbox path was accepted")
	}
	loaded := Loaded{Layers: map[string]map[string]any{"project_config": {
		"sandbox.network":               "on",
		"sandbox.enabled":               true,
		"sandbox.write_paths":           []any{"/srv/shared"},
		"sandbox.allow_localhost_ports": []any{int64(5432), int64(6379)},
		"sandbox.pass_env":              []any{"CUSTOM_FLAG", "CI_*"},
	}}}
	loosened := loaded.LoosenedSandbox()
	if len(loosened) != 4 ||
		loosened[0] != "lets commands use the network (sandbox.network = \"on\")" ||
		loosened[1] != "lets commands reach localhost TCP ports 5432, 6379 (sandbox.allow_localhost_ports)" ||
		loosened[2] != "passes environment variables CUSTOM_FLAG, CI_* (sandbox.pass_env)" ||
		loosened[3] != "lets commands read and write /srv/shared (sandbox.write_paths)" {
		t.Fatal(loosened)
	}
	settings.Sandbox.WritePaths = nil
	settings.Sandbox.AllowLocalhostPorts = []int{5432, 0}
	if err := settings.ValidateLimits(); err == nil {
		t.Fatal("port 0 was accepted in sandbox.allow_localhost_ports")
	}
	settings.Sandbox.AllowLocalhostPorts = []int{5432}
	settings.Sandbox.PassEnv = []string{"BAD=NAME"}
	if err := settings.ValidateLimits(); err == nil {
		t.Fatal("invalid variable name with = was accepted in sandbox.pass_env")
	}
}

// TestProjectChecks protects how a project settings file's checks reach the trust question, and that --no-checks turns them off for one prompt. A cloned repository can ship the file, so the question must name each command uio would run.
func TestProjectChecks(t *testing.T) {
	directory := t.TempDir()
	project := filepath.Join(directory, "uio.toml")
	if err := os.WriteFile(project, []byte("[checks]\ncommands = [\"make test\", \"gofmt -l .\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadPaths(filepath.Join(directory, "missing.toml"), project)
	if err != nil {
		t.Fatal(err)
	}
	if checks := loaded.ProjectChecks(); len(checks) != 1 || !strings.Contains(checks[0], "make test; gofmt -l . (checks.commands)") {
		t.Fatal(checks)
	}
	if err = loaded.Override(Overrides{Set: []string{"checks.commands="}}); err != nil || len(loaded.Checks.Commands) != 0 {
		t.Fatal(err, loaded.Checks.Commands)
	}
	if err = loaded.Override(Overrides{Set: []string{"unknown.key=1"}}); err == nil {
		t.Fatal("expected unknown key to fail --set")
	}
	settings := Defaults()
	settings.Checks.Commands = []string{" "}
	if settings.ValidateLimits() == nil {
		t.Fatal("an empty check command was accepted")
	}
}

// TestProjectHooks protects how a project settings file's hooks reach the trust question, that they are validated like checks and that --no-hooks turns both lists off for one prompt without touching the checks.
func TestProjectHooks(t *testing.T) {
	directory := t.TempDir()
	project := filepath.Join(directory, "uio.toml")
	content := "[checks]\ncommands = [\"make test\"]\n[hooks]\nafter_edit = [\"gofmt -w .\"]\nafter_run = [\"./notify\"]\ntimeout_seconds = 30\n"
	if err := os.WriteFile(project, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadPaths(filepath.Join(directory, "missing.toml"), project)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Hooks.TimeoutSeconds != 30 || len(loaded.Hooks.AfterEdit) != 1 || len(loaded.Hooks.AfterRun) != 1 {
		t.Fatal(loaded.Hooks)
	}
	phrases := strings.Join(loaded.ProjectChecks(), "\n")
	if !strings.Contains(phrases, "gofmt -w . (hooks.after_edit)") || !strings.Contains(phrases, "./notify (hooks.after_run)") {
		t.Fatal(phrases)
	}
	if err = loaded.Override(Overrides{Set: []string{"hooks.after_edit=", "hooks.after_run="}}); err != nil || len(loaded.Hooks.AfterEdit) != 0 || len(loaded.Hooks.AfterRun) != 0 || len(loaded.Checks.Commands) != 1 {
		t.Fatal(err, loaded.Hooks, loaded.Checks)
	}
	settings := Defaults()
	settings.Hooks.AfterRun = []string{""}
	if settings.ValidateLimits() == nil {
		t.Fatal("an empty hook command was accepted")
	}
}

// TestOverridesSetVerbosityAndTools protects the verbosity and no-tools flags and their recorded origin.
func TestOverridesSetVerbosityAndTools(t *testing.T) {
	loaded := Loaded{Settings: Defaults()}
	if err := loaded.Override(Overrides{Verbosity: "quiet", NoTools: true}); err != nil {
		t.Fatal(err)
	}
	if !loaded.Quiet() || loaded.Verbose() || loaded.Tools.Enabled || loaded.Origins["output.verbosity"].Kind != "flag" {
		t.Fatal(loaded.Output, loaded.Tools, loaded.Origins)
	}
}

// TestNetworkModeFromFile protects the forms sandbox.network takes in a settings file: the mode names, and true and false for on and off. A project file that loosens the network is named by the trust question.
func TestNetworkModeFromFile(t *testing.T) {
	for content, want := range map[string]string{"network = true": "on", "network = false": "off", "network = \"proxy\"": "proxy"} {
		path := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(path, []byte("[sandbox]\n"+content+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		loaded, err := LoadPaths(path, "")
		if err != nil || loaded.Sandbox.Network != want {
			t.Fatal(content, err, loaded.Sandbox.Network)
		}
	}
	loaded := Loaded{Layers: map[string]map[string]any{"project_config": {"sandbox.network": "proxy", "sandbox.allowed_domains": []any{"example.com"}}}}
	if loosened := strings.Join(loaded.LoosenedSandbox(), "\n"); !strings.Contains(loosened, "proxy") || !strings.Contains(loosened, "example.com") {
		t.Fatal(loosened)
	}
}

// TestUserPassEnv protects exact credential names in sandbox.pass_env: an entry of the user's own file counts, also when a project file repeats it or a conversation pinned an older list, while an entry that only the project names never does.
func TestUserPassEnv(t *testing.T) {
	directory := t.TempDir()
	user, project := filepath.Join(directory, "config.toml"), filepath.Join(directory, "uio.toml")
	for path, text := range map[string]string{user: "[sandbox]\npass_env = [\"NPM_TOKEN\", \"EXTRA\"]\n", project: "[sandbox]\npass_env = [\"NPM_TOKEN\", \"PROJECT_TOKEN\"]\n"} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	loaded, err := LoadPaths(user, project)
	if err != nil {
		t.Fatal(err)
	}
	if names := strings.Join(loaded.UserPassEnv(), " "); names != "NPM_TOKEN" {
		t.Fatal(names)
	}
	if loaded, err = LoadPaths(user, ""); err != nil {
		t.Fatal(err)
	}
	loaded.ApplyPinnedSandbox(map[string]any{"sandbox.pass_env": []any{"NPM_TOKEN"}})
	if names := strings.Join(loaded.UserPassEnv(), " "); names != "NPM_TOKEN" {
		t.Fatal(names)
	}
	if err = loaded.Override(Overrides{Set: []string{"sandbox.pass_env=FLAG_TOKEN"}}); err != nil {
		t.Fatal(err)
	}
	if names := strings.Join(loaded.UserPassEnv(), " "); names != "FLAG_TOKEN" {
		t.Fatal(names)
	}
}

// TestStricterListsCombine protects the user's own list of secret and protected files: a project file adds to it and cannot empty it, while sandbox.editable_paths, which opens files, is refused in a project file.
func TestStricterListsCombine(t *testing.T) {
	directory := t.TempDir()
	user, project := filepath.Join(directory, "config.toml"), filepath.Join(directory, "uio.toml")
	load := func(userText, projectText string) (Loaded, error) {
		for path, text := range map[string]string{user: userText, project: projectText} {
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return LoadPaths(user, project)
	}
	own := "[sandbox]\nhidden_files = [\"own.key\", \"both\"]\nprotected_paths = [\"deploy.sh\"]\neditable_paths = [\".husky\"]\n"
	loaded, err := load(own, "[sandbox]\nhidden_files = [\"both\", \"theirs\"]\nprotected_paths = []\n")
	if err != nil || strings.Join(loaded.Sandbox.HiddenFiles, " ") != "own.key both theirs" || strings.Join(loaded.Sandbox.ProtectedPaths, " ") != "deploy.sh" || len(loaded.Sandbox.EditablePaths) != 1 {
		t.Fatal(err, loaded.Sandbox.HiddenFiles, loaded.Sandbox.ProtectedPaths, loaded.Sandbox.EditablePaths)
	}
	if loaded, err = load(own, "[sandbox]\nhidden_files = []\n"); err != nil || len(loaded.Sandbox.HiddenFiles) != 2 {
		t.Fatal("an empty project list opened the user's files", err, loaded.Sandbox.HiddenFiles)
	}
	if _, err = load("", "[sandbox]\neditable_paths = [\".vscode\"]\n"); err == nil || !strings.Contains(err.Error(), "sandbox.editable_paths") {
		t.Fatal("a project file opened protected files", err)
	}
	if _, err = load("[sandbox]\neditable_paths = [\".git\"]\n", ""); err == nil {
		t.Fatal("the user settings opened the Git directory")
	}
}
