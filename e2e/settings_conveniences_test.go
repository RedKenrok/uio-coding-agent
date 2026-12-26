package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestSettingsConveniences verifies Stow-style symlinked config and symlinked data folders, uio settings add/remove on list settings (including values with commas), and input.references.
func TestSettingsConveniences(t *testing.T) {
	fixture := setup(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	// 1. Stow-style ~/.config/uio symlink and symlinked data folder.
	dotfiles := filepath.Join(root, "dotfiles", "uio")
	if err := os.MkdirAll(dotfiles, 0o700); err != nil {
		t.Fatal(err)
	}
	xdgConfig := filepath.Join(root, "xdg")
	if err := os.MkdirAll(xdgConfig, 0o700); err != nil {
		t.Fatal(err)
	}
	stowedConfigDir := filepath.Join(xdgConfig, "uio")
	if err := os.Symlink(dotfiles, stowedConfigDir); err != nil {
		t.Fatal(err)
	}
	realDataDir := filepath.Join(root, "other-disk", "uio-data")
	if err := os.MkdirAll(realDataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	linkedDataDir := filepath.Join(root, "linked-data")
	if err := os.Symlink(realDataDir, linkedDataDir); err != nil {
		t.Fatal(err)
	}

	runWithLinks := func(wantCode int, arguments ...string) (string, string) {
		t.Helper()
		command := fixture.command(arguments...)
		command.Env = replaceEnv(command.Env, "XDG_CONFIG_HOME", xdgConfig)
		command.Env = replaceEnv(command.Env, "UIO_DATA_DIR", linkedDataDir)
		var stdout, stderr strings.Builder
		command.Stdout = &stdout
		command.Stderr = &stderr
		runErr := command.Run()
		code := 0
		if runErr != nil {
			if exitErr, ok := runErr.(interface{ ExitCode() int }); ok {
				code = exitErr.ExitCode()
			} else {
				t.Fatal(runErr)
			}
		}
		if code != wantCode {
			t.Fatalf("%v exit %d want %d: stdout=%q stderr=%q", arguments, code, wantCode, stdout.String(), stderr.String())
		}
		return stdout.String(), stderr.String()
	}

	runWithLinks(0, "settings", "set", "model", "fake/echo")
	if info, statErr := os.Lstat(stowedConfigDir); statErr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected Stow symlink %s to remain a symlink", stowedConfigDir)
	}
	if _, statErr := os.Stat(filepath.Join(dotfiles, "config.toml")); statErr != nil {
		t.Fatalf("expected config.toml inside dotfiles folder: %v", statErr)
	}
	// Run a prompt using the symlinked data folder and verify the symlink stays intact and the database opens on the target disk.
	runWithLinks(0, "--trust", "--tools=off", "hello through symlinks")
	if info, statErr := os.Lstat(linkedDataDir); statErr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected data symlink %s to remain a symlink", linkedDataDir)
	}
	if _, statErr := os.Stat(filepath.Join(realDataDir, "uio.db")); statErr != nil {
		t.Fatalf("expected uio.db inside target data directory: %v", statErr)
	}

	// Refuse a symlink inside a group-writable folder.
	groupWritable := filepath.Join(root, "group-writable")
	if err := os.MkdirAll(groupWritable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(groupWritable, 0o770); err != nil {
		t.Fatal(err)
	}
	unsafeDataLink := filepath.Join(groupWritable, "data-link")
	if err := os.Symlink(realDataDir, unsafeDataLink); err != nil {
		t.Fatal(err)
	}
	unsafeCommand := fixture.command("status")
	unsafeCommand.Env = replaceEnv(unsafeCommand.Env, "UIO_DATA_DIR", unsafeDataLink)
	if output, runErr := unsafeCommand.CombinedOutput(); runErr == nil {
		t.Fatalf("expected group-writable symlinked data folder to be refused, got output: %s", string(output))
	}

	// 2. uio settings add and remove on list settings, including values with commas.
	runWithLinks(0, "settings", "add", "sandbox.allowed_domains", "one.example.com")
	runWithLinks(0, "settings", "add", "sandbox.allowed_domains", "two.example.com")
	_, duplicateStderr := runWithLinks(0, "settings", "add", "sandbox.allowed_domains", "two.example.com")
	if !strings.Contains(duplicateStderr, "unchanged") {
		t.Fatalf("expected duplicate add to report unchanged, got: %s", duplicateStderr)
	}
	runWithLinks(0, "settings", "remove", "sandbox.allowed_domains", "one.example.com")
	_, absentStderr := runWithLinks(0, "settings", "remove", "sandbox.allowed_domains", "one.example.com")
	if !strings.Contains(absentStderr, "unchanged") {
		t.Fatalf("expected absent remove to report unchanged, got: %s", absentStderr)
	}
	runWithLinks(0, "settings", "add", "checks.commands", "go test -tags a,b ./...")

	getEffectiveList := func(key string) []string {
		t.Helper()
		raw, _ := runWithLinks(0, "settings", "get", key, "--json")
		var payload struct {
			Settings []struct {
				Key       string   `json:"key"`
				Effective []string `json:"effective_value"`
			} `json:"settings"`
		}
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatal(err, raw)
		}
		if len(payload.Settings) != 1 {
			t.Fatalf("expected 1 setting for %s, got %+v", key, payload.Settings)
		}
		return payload.Settings[0].Effective
	}
	if got := getEffectiveList("sandbox.allowed_domains"); !reflect.DeepEqual(got, []string{"two.example.com"}) {
		t.Fatalf("sandbox.allowed_domains = %#v, want [two.example.com]", got)
	}
	if got := getEffectiveList("checks.commands"); !reflect.DeepEqual(got, []string{"go test -tags a,b ./..."}) {
		t.Fatalf("checks.commands = %#v, want single item with comma", got)
	}

	// 3. input.references default false leaves @main.go as plain text; setting it to true attaches main.go without --references.
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "main.go"), []byte("package main\n// unique-ref-marker\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	offRequest := filepath.Join(root, "ref-off.json")
	offCmd := fixture.command("--new", "--tools=off", "look at @main.go")
	offCmd.Env = replaceEnv(offCmd.Env, "XDG_CONFIG_HOME", xdgConfig)
	offCmd.Env = replaceEnv(offCmd.Env, "UIO_DATA_DIR", linkedDataDir)
	offCmd.Env = append(offCmd.Env, "UIO_TEST_REQUEST="+offRequest)
	if output, runErr := offCmd.CombinedOutput(); runErr != nil {
		t.Fatal(runErr, string(output))
	}
	offBytes, err := os.ReadFile(offRequest)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(offBytes), "unique-ref-marker") {
		t.Fatalf("with input.references=false, @main.go should not have been attached: %s", string(offBytes))
	}

	runWithLinks(0, "settings", "set", "input.references", "true")
	onRequest := filepath.Join(root, "ref-on.json")
	onCmd := fixture.command("--new", "--tools=off", "look at @main.go")
	onCmd.Env = replaceEnv(onCmd.Env, "XDG_CONFIG_HOME", xdgConfig)
	onCmd.Env = replaceEnv(onCmd.Env, "UIO_DATA_DIR", linkedDataDir)
	onCmd.Env = append(onCmd.Env, "UIO_TEST_REQUEST="+onRequest)
	if output, runErr := onCmd.CombinedOutput(); runErr != nil {
		t.Fatal(runErr, string(output))
	}
	onBytes, err := os.ReadFile(onRequest)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(onBytes), "unique-ref-marker") {
		t.Fatalf("with input.references=true, @main.go should have been attached: %s", string(onBytes))
	}
}

// replaceEnv replaces or appends KEY=VALUE in env without leaving duplicate entries.
func replaceEnv(env []string, key, value string) []string {
	prefix := key + "="
	updated := make([]string, 0, len(env)+1)
	replaced := false
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			if !replaced {
				updated = append(updated, prefix+value)
				replaced = true
			}
			continue
		}
		updated = append(updated, entry)
	}
	if !replaced {
		updated = append(updated, prefix+value)
	}
	return updated
}
