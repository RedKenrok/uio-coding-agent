package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// TestDoctorOfflineAndNested protects the doctor command. It must work with an invalid settings file and without storage, report manual routing and a key digest, and never print the file content or the shell key. A nested invocation with an unverified parent is reported as such without printing the parent value, and unsupported flags and arguments are refused.
func TestDoctorOfflineAndNested(t *testing.T) {
	fixture := setup(t)
	configBase := filepath.Join(filepath.Dir(fixture.workingDirectory), "config")
	folder := filepath.Join(configBase, "uio")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "config.toml"), []byte("SECRET [invalid TOML"), 0600); err != nil {
		t.Fatal(err)
	}
	output, stderr := fixture.run(0, "doctor", "--json")
	var report struct {
		Version int `json:"schema_version"`
		Routing struct {
			Digest        string `json:"key_digest"`
			Mode          string `json:"effective_mode"`
			RootValidated bool   `json:"root_validated"`
		} `json:"routing"`
	}
	if err := json.Unmarshal([]byte(output), &report); err != nil {
		t.Fatal(output, err)
	}
	if report.Version != 1 || report.Routing.Mode != "manual" || len(report.Routing.Digest) != 64 || stderr != "" || strings.Contains(output, "SECRET") || strings.Contains(output, fixture.key) {
		t.Fatal(output, stderr)
	}
	if _, err := os.Stat(fixture.dataDirectory); !os.IsNotExist(err) {
		t.Fatal("doctor created storage", err)
	}
	command := fixture.command("doctor", "--json")
	command.Env = append(command.Env, "UIO_PARENT=unverified-parent")
	nested, err := command.CombinedOutput()
	if err != nil || !strings.Contains(string(nested), "nested_unverified") || strings.Contains(string(nested), "unverified-parent") {
		t.Fatal(string(nested), err)
	}
	fixture.run(2, "doctor", "--model", "fake/echo")
	fixture.run(2, "doctor", "extra")
}

// TestGlobalSkillFrozenAcrossInvocations protects replay stability. The first message lists a global skill by path without its body. Deleting the skill file afterwards must not change that stored context, and a fork keeps pointing at the same skill path.
func TestGlobalSkillFrozenAcrossInvocations(t *testing.T) {
	fixture := setup(t)
	configBase := filepath.Join(filepath.Dir(fixture.workingDirectory), "config")
	base := filepath.Join(configBase, "uio", "skills", "global")
	if err := os.MkdirAll(base, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(base, "SKILL.md")
	if err := os.WriteFile(path, []byte("---\nname: global\ndescription: Across projects.\n---\nPRIVATE BODY"), 0600); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "--trust", "first")
	id := fixture.status().ID
	before, message := firstSkillMessage(fixture, id)
	if len(message.Skills) != 1 || message.Skills[0].Scope != "global" || !strings.Contains(message.Text, path) || strings.Contains(message.Text, "PRIVATE BODY") {
		t.Fatal(message)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "--trust", "/skill:global later")
	after, _ := firstSkillMessage(fixture, id)
	if string(before) != string(after) {
		t.Fatal("global context changed")
	}
	fixture.run(0, "fork", "global-fork")
	fixture.run(0, "--trust", "/skill:global fork task")
	_, fork := firstSkillMessage(fixture, fixture.status().ID)
	if fork.Skills[0].Path != path {
		t.Fatal(fork)
	}
}

// TestDoctorAutomaticShellContinuity protects automatic shell identity. Every doctor call made from one shell session (directly, in a pipe, in a command substitution and from a child shell) reports the same routing key digest, while a separate session gets a different one. It is skipped when Bash is not installed.
func TestDoctorAutomaticShellContinuity(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("Bash unavailable")
	}
	fixture := setup(t)
	configBase := filepath.Join(filepath.Dir(fixture.workingDirectory), "config")
	script := `set -eu
"$1" doctor --json
cd "$2"
"$1" doctor --json
"$1" doctor --json | cat
report=$("$1" doctor --json)
printf '%s\n' "$report"
bash -c '"$1" doctor --json; :' fixture "$1"
:`
	invoke := func() []string {
		t.Helper()
		command := exec.Command(bash, "-c", script, "fixture", binary, fixture.workingDirectory)
		command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		for _, value := range os.Environ() {
			if !strings.HasPrefix(value, "UIO_") && !strings.HasPrefix(value, "XDG_CONFIG_HOME=") {
				command.Env = append(command.Env, value)
			}
		}
		command.Env = append(command.Env, "XDG_CONFIG_HOME="+configBase)
		command.Env = append(command.Env, "UIO_DATA_DIR="+fixture.dataDirectory)
		content, err := command.CombinedOutput()
		if err != nil {
			t.Fatal(string(content), err)
		}
		var digests []string
		for _, line := range strings.Split(strings.TrimSpace(string(content)), "\n") {
			var report struct {
				Routing struct {
					Automatic string `json:"automatic"`
					Digest    string `json:"key_digest"`
				} `json:"routing"`
			}
			if err := json.Unmarshal([]byte(line), &report); err != nil {
				t.Fatal(line, err)
			}
			if report.Routing.Automatic != "available" || report.Routing.Digest == "" {
				t.Fatal(line)
			}
			digests = append(digests, report.Routing.Digest)
		}
		if len(digests) != 5 {
			t.Fatal(digests)
		}
		for _, digest := range digests {
			if digest != digests[0] {
				t.Fatal("shell continuity changed", digests)
			}
		}
		return digests
	}
	first, second := invoke(), invoke()
	if first[0] == second[0] {
		t.Fatal("independent sessions shared automatic identity")
	}
	if _, err := os.Stat(fixture.dataDirectory); !os.IsNotExist(err) {
		t.Fatal("doctor created storage", err)
	}
}

// TestSettingsDiscoveryPathOnly protects the settings preview: it reports discovery start, boundary, AGENTS.md path and global skills path without reading any file (the AGENTS.md is not valid UTF-8 and the skills directory is unreadable) and without creating storage.
func TestSettingsDiscoveryPathOnly(t *testing.T) {
	fixture := setup(t)
	agents := filepath.Join(fixture.workingDirectory, "AGENTS.md")
	if err := os.WriteFile(agents, []byte{0xff, 0xfe}, 0600); err != nil {
		t.Fatal(err)
	}
	skills := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio", "skills")
	if err := os.MkdirAll(skills, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(skills, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(skills, 0700) })
	output, _ := fixture.run(0, "settings", "--json")
	var view struct {
		Folder    string `json:"global_folder"`
		Skills    string `json:"global_skills"`
		Discovery struct {
			Start    string `json:"start"`
			Boundary string `json:"boundary"`
			Agents   string `json:"agents"`
		} `json:"discovery"`
	}
	if err := json.Unmarshal([]byte(output), &view); err != nil {
		t.Fatal(output, err)
	}
	if view.Skills != skills || view.Folder != filepath.Dir(skills) || view.Discovery.Start != fixture.workingDirectory || view.Discovery.Boundary != fixture.workingDirectory || view.Discovery.Agents != agents {
		t.Fatal(view)
	}
	if _, err := os.Stat(fixture.dataDirectory); !os.IsNotExist(err) {
		t.Fatal("preview created storage", err)
	}
}

// TestDoctorBashCommandsAndProjectHints runs doctor and a prompt in a project that adds commands, on a PATH of stubs that leave a marker when run. gh is added but missing, rg is an optional built-in command that is missing, and just is added and present.
func TestDoctorBashCommandsAndProjectHints(t *testing.T) {
	fixture := setup(t)
	projectConfig(t, fixture.workingDirectory, "[tools]\nexecutable_hints = ['gh', 'just']\n")
	binaryPath := filepath.Join(filepath.Dir(fixture.workingDirectory), "bin")
	if err := os.Mkdir(binaryPath, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(filepath.Dir(fixture.workingDirectory), "executed")
	for _, name := range []string{"bash", "cat", "head", "tail", "find", "grep", "patch", "sed", "awk", "just"} {
		if err := os.WriteFile(filepath.Join(binaryPath, name), []byte("#!/bin/sh\n: > '"+marker+"'\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	command := fixture.command("doctor", "--json")
	command.Env = append(command.Env, "PATH="+binaryPath)
	output, err := command.Output()
	if err != nil {
		t.Fatal(string(output), err)
	}
	var report struct {
		Status   string `json:"status"`
		Commands []struct {
			Name   string  `json:"name"`
			Found  bool    `json:"found"`
			Path   *string `json:"path"`
			Source string  `json:"source"`
		} `json:"commands"`
		Checks []struct {
			ID      string  `json:"id"`
			Status  string  `json:"status"`
			Message *string `json:"message"`
		} `json:"checks"`
	}
	if err := json.Unmarshal(output, &report); err != nil {
		t.Fatal(string(output), err)
	}
	sources := map[string]string{}
	for _, doctorCommand := range report.Commands {
		sources[doctorCommand.Name] = doctorCommand.Source
		if doctorCommand.Found != (doctorCommand.Path != nil) || doctorCommand.Found != (doctorCommand.Name != "gh" && doctorCommand.Name != "rg" && doctorCommand.Source != "optional") {
			t.Fatal(string(output))
		}
	}
	if report.Status != "warning" || sources["gh"] != "project" || sources["just"] != "project" || sources["rg"] != "optional" || sources["bash"] != "required" || sources["patch"] != "core" {
		t.Fatal(string(output))
	}
	for _, check := range report.Checks {
		if check.ID == "bash_commands" && (check.Status != "warning" || check.Message == nil) {
			t.Fatal(string(output))
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("doctor executed a command", err)
	}
	prompt := fixture.command("--trust", "first")
	prompt.Env = append(prompt.Env, "PATH="+binaryPath)
	if output, err := prompt.CombinedOutput(); err != nil {
		t.Fatal(string(output), err)
	}
	settings, _ := fixture.run(0, "settings", "--conversation", fixture.status().ID, "--json")
	var view struct {
		Snapshot struct{ Captured struct{ Commands []string } } `json:"snapshot"`
	}
	if err := json.Unmarshal([]byte(settings), &view); err != nil {
		t.Fatal(err)
	}
	if commands := view.Snapshot.Captured.Commands; !slices.IsSorted(commands) || !slices.Contains(commands, "just") || slices.Contains(commands, "gh") {
		t.Fatal(commands)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("hint discovery executed a command", err)
	}
}
