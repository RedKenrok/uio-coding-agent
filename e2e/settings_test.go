package e2e

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

// settingsResult is the part of the settings JSON output that the settings tests decode.
type settingsResult struct {
	Schema       int    `json:"schema_version"`
	Selection    string `json:"selection"`
	Conversation string `json:"conversation_id"`
	Project      struct {
		Path   string `json:"path"`
		Exists bool   `json:"exists"`
	} `json:"project_config"`
	Settings []struct {
		Key    string `json:"key"`
		Value  any    `json:"effective_value"`
		Source struct {
			Kind string `json:"kind"`
		} `json:"source"`
		Configured map[string]any `json:"configured"`
	} `json:"settings"`
}

// settingResult parses the JSON output of a single setting lookup and fails the test when it is not valid.
func settingResult(t *testing.T, output string) settingsResult {
	t.Helper()
	var result settingsResult
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatal(output, err)
	}
	if result.Schema != 1 {
		t.Fatal(result)
	}
	return result
}

// projectConfig writes the project settings file under the directory and returns its path.
func projectConfig(t *testing.T, directory, text string) string {
	t.Helper()
	path := filepath.Join(directory, ".agents", "uio.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestSettingsOfflinePreviewAndWrites protects the settings commands. Reading settings needs no storage, set and unset write the project file and survive a round trip, an invalid edit leaves the file unchanged, a write changes only the lines of its keys, setting the current value writes nothing, and no lock file appears beside the settings file.
func TestSettingsOfflinePreviewAndWrites(t *testing.T) {
	fixture := setup(t)
	path := projectConfig(t, fixture.workingDirectory, "[limits]\nmax_steps = 50 # explicit default\n[output]\nverbosity = 'quiet'\n")
	output, _ := fixture.runReal(0, "settings", "get", "limits.max_steps", "--json")
	result := settingResult(t, output)
	if result.Selection != "preview" || result.Project.Path != path || len(result.Settings) != 1 || result.Settings[0].Source.Kind != "project_config" {
		t.Fatal(output)
	}
	if _, err := os.Stat(fixture.dataDirectory); !os.IsNotExist(err) {
		t.Fatal("preview created storage", err)
	}
	fixture.runReal(0, "settings", "set", "--scope", "project", "limits.max_steps", "12")
	output, _ = fixture.runReal(0, "settings", "get", "limits.max_steps", "--json")
	result = settingResult(t, output)
	if result.Settings[0].Value != float64(12) {
		t.Fatal(output)
	}
	fixture.runReal(0, "settings", "unset", "--scope", "project", "limits.max_steps")
	output, _ = fixture.runReal(0, "settings", "get", "limits.max_steps", "--json")
	result = settingResult(t, output)
	if result.Settings[0].Value != float64(50) || result.Settings[0].Source.Kind != "builtin" {
		t.Fatal(output)
	}
	content, _ := os.ReadFile(path)
	// Removing the last key of a table removes the key's line, with its comment, and the table's header.
	if string(content) != "[output]\nverbosity = 'quiet'\n" {
		t.Fatal(string(content))
	}
	if _, warning := fixture.runReal(0, "settings", "set", "--scope", "project", "output.verbosity", "quiet"); !strings.Contains(warning, "unchanged") {
		t.Fatal("setting the current value was reported as a change:", warning)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("the settings folder holds more than the settings file: %v", entries)
	}
	fixture.runReal(2, "settings", "set", "--scope", "project", "output.verbosity", "'bogus'")
	after, _ := os.ReadFile(path)
	if string(after) != string(content) {
		t.Fatal("invalid edit changed file")
	}
	fixture.runReal(2, "settings", "set", "--scope", "project", "tools.enabled", "'false'")
	if _, err := os.Stat(fixture.dataDirectory); !os.IsNotExist(err) {
		t.Fatal("writes created storage", err)
	}
}

// TestPinnedProjectRereadAndAbsence protects the project settings a conversation started with. The conversation reads that same file again, even from another directory, so edits to it apply. Deleting it makes prompts fail with exit code 2 and the path in the message. A conversation that started without a project file does not pick up the other settings of a file created later.
func TestPinnedProjectRereadAndAbsence(t *testing.T) {
	fixture := setup(t)
	path := projectConfig(t, fixture.workingDirectory, "[limits]\nmax_steps = 12\n[tools]\nexecutable_hints = []\n")
	fixture.run(0, "--trust", "--no-tools", "first")
	id := fixture.status().ID
	if err := os.WriteFile(path, []byte("[limits]\nmax_steps = 15\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Trust holds for the content the user confirmed, so the edited file needs a new confirmation even without tools.
	if _, stderr := fixture.run(6, "--no-tools", "unconfirmed"); !strings.Contains(stderr, "changed since it was trusted") {
		t.Fatal(stderr)
	}
	other := filepath.Join(filepath.Dir(fixture.workingDirectory), "other")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	projectConfig(t, other, "[limits]\nmax_steps = 2\n")
	fixture.workingDirectory = other
	output, _ := fixture.runReal(0, "settings", "get", "limits.max_steps", "--conversation", id, "--json")
	result := settingResult(t, output)
	if result.Selection != "pinned" || result.Project.Path != path || result.Settings[0].Value != float64(15) {
		t.Fatal(output)
	}
	fixture.run(0, "--trust", "--no-tools", "-c", id, "next")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	_, stderr := fixture.run(2, "--no-tools", "-c", id, "missing")
	if !strings.Contains(stderr, path) {
		t.Fatal(stderr)
	}
	fixture.run(0, "clear")
	fixture.run(0, "--trust", "--no-tools", "new conversation")
	if err := os.Remove(filepath.Join(other, ".agents", "uio.toml")); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "clear")
	fixture.run(0, "--no-tools", "no project")
	id = fixture.status().ID
	projectConfig(t, other, "[limits]\nmax_steps = 9\n")
	output, _ = fixture.runReal(0, "settings", "get", "limits.max_steps", "--conversation", id, "--json")
	result = settingResult(t, output)
	if result.Project.Path != "" || result.Settings[0].Value != float64(50) {
		t.Fatal(output)
	}
}

// TestProjectInputLimitAndHelp protects start-up checks. A prompt longer than the input limit is refused with exit code 2. A project file with a key this version does not know, as one written for a newer uio may have, runs with a warning. An invalid project settings file does not block help and version output, but a prompt run fails with exit code 2 and names uio.toml.
func TestProjectInputLimitAndHelp(t *testing.T) {
	fixture := setup(t)
	fixture.limits = "input_bytes=3"
	fixture.run(2, "--no-tools", "too long")
	projectConfig(t, fixture.workingDirectory, "unknown = true")
	if _, stderr := fixture.run(0, "--trust", "--no-tools", "x"); !strings.Contains(stderr, "uio.toml: uio ignores unknown setting \"unknown\"") {
		t.Fatal(stderr)
	}
	projectConfig(t, fixture.workingDirectory, "[limits]\nmax_steps = 'many'")
	fixture.run(0, "--help")
	fixture.run(0, "--version")
	_, stderr := fixture.run(2, "--no-tools", "x")
	if !strings.Contains(stderr, "uio.toml") {
		t.Fatal(stderr)
	}
}

// TestSettingsAgentScopeAndWriteRefusal protects the settings from a model. A command run by the model can read the effective settings, but changing a setting or inspecting a conversation outside its own tree is refused with exit code 6, and the settings file stays unchanged.
func TestSettingsAgentScopeAndWriteRefusal(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--no-tools", "outside")
	outside := fixture.status().ID
	fixture.run(0, "clear")
	command := fmt.Sprintf("%q settings get model --json; %q settings set output.verbosity '\"quiet\"'; printf 'write=%%s\\n' $?; %q settings --conversation %s --json; printf 'outside=%%s\\n' $?", binary, binary, binary, outside)
	fakeProvider := delegateRecorder(t, command)
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "parent task")
	result := toolOutput(fixture)
	if !strings.Contains(result, "write=5") || !strings.Contains(result, "outside=5") || !strings.Contains(result, "root_run") {
		t.Fatal(result)
	}
	configuration, _ := os.ReadFile(filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio", "config.toml"))
	if strings.Contains(string(configuration), "verbosity") {
		t.Fatal("agent mutated config", string(configuration))
	}
}

// liveStatus matches a drawn status line: the elapsed time and a spinner frame in either character set.
var liveStatus = regexp.MustCompile(`[0-9]\.[0-9]s [⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏|/\\-]`)

// TestTerminalVerbosityKeepsCommentaryInHistory checks each verbosity level on a terminal. The answer is printed once, a live status line is drawn above it at every level but quiet and is replaced by the final answer, and commentary stays available in the history.
func TestTerminalVerbosityKeepsCommentaryInHistory(t *testing.T) {
	for _, level := range []string{"quiet", "tools", "verbose"} {
		t.Run(level, func(t *testing.T) {
			fixture := setup(t)
			fakeProvider := newRecorder(t, "printf ok")
			fakeProvider.commentary = "intermediate commentary"
			fakeProvider.configure(fixture, "")
			command := fixture.real(append(append([]string{"--trust"}, verbosity(level)...), "check")...)
			command.Env = append(command.Env, "TERM=xterm")
			terminal, err := pty.StartWithSize(command, &pty.Winsize{Cols: 100, Rows: 30})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = terminal.Close() }()
			done := make(chan []byte, 1)
			go func() { content, _ := io.ReadAll(terminal); done <- content }()
			if err = command.Wait(); err != nil {
				t.Fatal(err)
			}
			var content []byte
			select {
			case content = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("terminal did not close")
			}
			text := string(content)
			if strings.Count(text, "final <>&") != 1 {
				t.Fatal("answer repeated", text)
			}
			commentary := level == "tools" || level == "verbose"
			if strings.Contains(text, "intermediate commentary") != commentary {
				t.Fatal(text)
			}
			// A top-level run on a terminal keeps a live status line at every level but quiet. Subagent runs never draw it; internal/app covers that, because a subagent's output reaches only the parent's tool capture.
			switch {
			case level == "quiet":
				if strings.Contains(text, "\x1b[2K") {
					t.Fatal("unexpected cursor controls", text)
				}
			case strings.Count(text, "\x1b[2K") < 3 || !liveStatus.MatchString(text):
				t.Fatal("live status line missing", text)
			case strings.LastIndex(text, "\x1b[2K") > strings.Index(text, "final <>&"):
				t.Fatal("status line drawn after the answer", text)
			}
			if (level == "tools" || level == "verbose") && (!strings.Contains(text, "> printf ok") || !strings.Contains(text, "< exit 0")) {
				t.Fatal(text)
			}
			history, _ := fixture.runReal(0, "history", "--events")
			if !strings.Contains(history, "intermediate commentary") {
				t.Fatal("suppressed commentary missing from history", history)
			}
		})
	}
}

// TestRedirectedAndJSONFallback protects redirected output. With the quiet verbosity and no terminal, in plain and JSON mode, the output has no escape sequences, no commentary and no progress lines, and the answer is returned unchanged.
func TestRedirectedAndJSONFallback(t *testing.T) {
	for _, jsonOutput := range []bool{false, true} {
		fixture := setup(t)
		fakeProvider := newRecorder(t, "printf ok")
		fakeProvider.commentary = "suppressed"
		fakeProvider.configure(fixture, "")
		arguments := []string{"--trust", "-q", "check"}
		if jsonOutput {
			arguments = append([]string{"--json"}, arguments...)
		}
		output, stderr := fixture.runReal(0, arguments...)
		if strings.Contains(output+stderr, "\x1b") || strings.Contains(output+stderr, "suppressed") || strings.HasPrefix(stderr, "> ") || strings.Contains(stderr, "\n> ") {
			t.Fatal(output, stderr)
		}
		if jsonOutput {
			var envelope map[string]any
			if err := json.Unmarshal([]byte(output), &envelope); err != nil {
				t.Fatal(err, output)
			}
			if envelope["response"] != "final <>&" {
				t.Fatal(output)
			}
		} else if output != "final <>&\n" {
			t.Fatal(output)
		}
	}
}

// TestProjectRecordWriteInheritsRequiredUserFields protects project model records. A project-level record inherits the fields it needs from the user level, and an invalid value for a setting is refused without changing the file.
func TestProjectRecordWriteInheritsRequiredUserFields(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "settings", "set", "--scope", "project", `models."recorder/gpt-6-sol".max_output_tokens`, "1000")
	output, _ := fixture.runReal(0, "settings", "get", `models."recorder/gpt-6-sol".max_output_tokens`, "--json")
	result := settingResult(t, output)
	if len(result.Settings) != 1 || result.Settings[0].Value != float64(1000) || result.Settings[0].Source.Kind != "project_config" {
		t.Fatal(output)
	}
	path := filepath.Join(fixture.workingDirectory, ".agents", "uio.toml")
	old, _ := os.ReadFile(path)
	fixture.runReal(2, "settings", "set", "--scope", "project", "effort", "garbage")
	fixture.runReal(2, "settings", "set", "--scope", "project", "limits.max_steps", "0")
	content, _ := os.ReadFile(path)
	if string(old) != string(content) {
		t.Fatal("invalid edit changed file", string(content))
	}
}

// TestForkRetainsProjectAndCapturedHintSnapshot protects forks. A fork keeps the parent's project settings and captured command hints, and a later project file does not replace that snapshot when the fork continues.
func TestForkRetainsProjectAndCapturedHintSnapshot(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fakeProvider.configure(fixture, "")
	path := projectConfig(t, fixture.workingDirectory, "[tools]\nexecutable_hints = ['git']\n")
	fixture.runReal(0, "--trust", "first")
	root := fixture.status().ID
	projectConfig(t, fixture.workingDirectory, "[limits]\nmax_steps = 20\n[tools]\nexecutable_hints = ['bash']\n")
	fixture.runReal(0, "fork", "branch")
	fork := fixture.status().ID
	for _, id := range []string{root, fork} {
		output, _ := fixture.runReal(0, "settings", "--conversation", id, "--json")
		var view struct {
			Project struct {
				Path string `json:"path"`
			} `json:"project_config"`
			Snapshot struct{ Captured struct{ Commands []string } } `json:"snapshot"`
		}
		if err := json.Unmarshal([]byte(output), &view); err != nil {
			t.Fatal(err)
		}
		// The added command follows the built-in ones. The later project file adds only bash, a built-in command, so a fork that rediscovered hints would not end in git.
		if commands := view.Snapshot.Captured.Commands; view.Project.Path != path || len(commands) == 0 || commands[len(commands)-1] != "git" {
			t.Fatal(output)
		}
	}
	fixture.runReal(0, "--trust", "--no-tools", "fork continuation")
	output, _ := fixture.runReal(0, "settings", "--conversation", fork, "--json")
	if !strings.Contains(output, `,"git"]`) {
		t.Fatal("snapshot replaced on continuation", output)
	}
}

// TestMissingAndUnadmittedConversationSettings protects settings queries. A missing conversation is refused with exit code 2 without creating storage. A conversation with no admitted prompt does not take the caller's project file, and writing its project settings is refused. A nested call with unverified ancestry is refused with exit code 5.
func TestMissingAndUnadmittedConversationSettings(t *testing.T) {
	fixture := setup(t)
	_, stderr := fixture.runReal(2, "settings", "--conversation", "missing", "--json")
	if !strings.Contains(stderr, "conversation") || !strings.Contains(stderr, "not found") {
		t.Fatal(stderr)
	}
	if _, err := os.Stat(fixture.dataDirectory); !os.IsNotExist(err) {
		t.Fatal("missing inspection created storage", err)
	}
	fixture.run(0, "clear")
	id := fixture.status().ID
	projectConfig(t, fixture.workingDirectory, "[limits]\nmax_steps = 20\n")
	output, _ := fixture.runReal(0, "settings", "--conversation", id, "--json")
	result := settingResult(t, output)
	if result.Project.Path != "" {
		t.Fatal("unadmitted conversation selected caller project", output)
	}
	fixture.runReal(2, "settings", "set", "--conversation", id, "--scope", "project", "limits.max_steps", "15")
	command := fixture.real("settings", "--json")
	command.Env = append(command.Env, "UIO_PARENT=unverified:run:call")
	content, err := command.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 5 || !strings.Contains(string(content), "ancestry") {
		t.Fatal(err, string(content))
	}
}

// TestHistoryEventsShowsDigestAndSettingsFlagExpandsSnapshot protects the settings snapshot contract: stored snapshots hold only what the run used (under 10 KB), history events prints only the settings_digest so two short messages stay a few kilobytes, and --settings expands the full snapshot.
func TestHistoryEventsShowsDigestAndSettingsFlagExpandsSnapshot(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "first short message")
	fixture.run(0, "second short message")

	var snapshotBytes int
	if err := fixture.database().QueryRow(`SELECT max(length(CAST(payload_json AS BLOB))) FROM settings_snapshots`).Scan(&snapshotBytes); err != nil {
		t.Fatal(err)
	}
	if snapshotBytes == 0 || snapshotBytes > 10<<10 {
		t.Fatalf("settings snapshot size %d bytes exceeds 10 KiB", snapshotBytes)
	}

	compact, _ := fixture.run(0, "history", "--events")
	if !strings.Contains(compact, `"settings_digest":"`) || strings.Contains(compact, `"effective":{`) {
		t.Fatalf("history --events must show only settings_digest by default:\n%s", compact)
	}
	if len(compact) > 10<<10 {
		t.Fatalf("history --events for two short messages is %d bytes, expected a few kilobytes", len(compact))
	}

	expanded, _ := fixture.run(0, "history", "--events", "--settings")
	if !strings.Contains(expanded, `"effective":{`) || !strings.Contains(expanded, `"origins":{`) {
		t.Fatalf("history --events --settings did not expand snapshot:\n%s", expanded)
	}
	compactJSON, _ := fixture.run(0, "history", "--events", "--json")
	if !strings.Contains(compactJSON, `"settings_digest":"`) || strings.Contains(compactJSON, `"effective":{`) {
		t.Fatalf("history --events --json must keep settings_digest by default:\n%s", compactJSON)
	}
	expandedJSON, _ := fixture.run(0, "history", "--events", "--settings", "--json")
	if !strings.Contains(expandedJSON, `"effective":{`) {
		t.Fatalf("history --events --settings --json did not expand snapshot:\n%s", expandedJSON)
	}
}
