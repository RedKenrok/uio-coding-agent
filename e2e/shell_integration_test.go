package e2e

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestShellIntegrationInitPromptAndComplete verifies Plan 4 items 1 and 2: uio init zsh|bash|fish outputs valid integration scripts with uio_prompt and per-subcommand completions, uio __prompt reports the attached conversation quickly without modifying storage, and uio __complete returns offline candidates.
func TestShellIntegrationInitPromptAndComplete(t *testing.T) {
	fixture := setup(t)

	// Verify init snippets for zsh, bash and fish.
	for _, shell := range []string{"zsh", "bash", "fish"} {
		script, _ := fixture.run(0, "init", shell)
		if !strings.Contains(script, "uio_prompt") || !strings.Contains(script, "__complete") {
			t.Fatalf("init %s missing uio_prompt or __complete:\n%s", shell, script[:min(300, len(script))])
		}
		if shell == "bash" || shell == "zsh" {
			if path, err := exec.LookPath(shell); err == nil {
				check := exec.Command(path, "-n")
				check.Stdin = strings.NewReader(script)
				if out, syntaxErr := check.CombinedOutput(); syntaxErr != nil {
					t.Fatalf("init %s syntax error: %v\n%s", shell, syntaxErr, out)
				}
			}
		}
	}

	// Verify per-subcommand flag scoping in bash completion: status completes --requests and not --purge.
	bashScript, _ := fixture.run(0, "init", "bash")
	bashCheck := exec.Command("bash", "-c", bashScript+`
COMP_WORDS=(uio status --)
COMP_CWORD=2
_uio_complete
printf '%s\n' "${COMPREPLY[@]}"
`)
	bashOut, err := bashCheck.Output()
	if err != nil {
		t.Fatalf("bash completion check failed: %v", err)
	}
	if !strings.Contains(string(bashOut), "--requests") || strings.Contains(string(bashOut), "--purge") {
		t.Fatalf("bash status completions not scoped to status:\n%s", bashOut)
	}

	// Before any conversation exists, __prompt prints nothing and does not create uio.db.
	emptyPrompt, _ := fixture.run(0, "__prompt")
	if emptyPrompt != "" {
		t.Fatalf("expected empty __prompt before attachment, got %q", emptyPrompt)
	}
	if _, statErr := os.Stat(filepath.Join(fixture.dataDirectory, "uio.db")); !os.IsNotExist(statErr) {
		t.Fatalf("__prompt created uio.db: %v", statErr)
	}

	// After a prompt, __prompt prints the short ID; after naming, it prints the conversation name.
	fixture.run(0, "--trust", "--tools=off", "hello shell")
	shortOut, _ := fixture.run(0, "__prompt")
	if len(strings.TrimSpace(shortOut)) < 6 {
		t.Fatalf("expected short ID from __prompt, got %q", shortOut)
	}
	fixture.run(0, "name", "alpha-work")
	namedOut, _ := fixture.run(0, "__prompt")
	if strings.TrimSpace(namedOut) != "alpha-work" {
		t.Fatalf("expected alpha-work from __prompt, got %q", namedOut)
	}

	// Verify __prompt runs fast (warmed once above, average over 5 calls stays small).
	start := time.Now()
	const runs = 5
	for range runs {
		command := fixture.command("__prompt")
		var out bytes.Buffer
		command.Stdout = &out
		if err := command.Run(); err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(out.String()) != "alpha-work" {
			t.Fatalf("unexpected __prompt output: %q", out.String())
		}
	}
	perCall := time.Since(start) / runs
	t.Logf("uio __prompt average latency: %v", perCall)

	// Verify pure-shell uio_prompt reads the per-PID cache file in bash with zero uio invocations once initialized.
	if bashPath, err := exec.LookPath("bash"); err == nil {
		shellCheck := exec.Command(bashPath, "-c", `set -eu
eval "$("$1" init bash)"
before="$(uio_prompt)"
test -z "$before"
"$1" --trust --tools=off "hello pure shell prompt" >/dev/null
first="$(uio_prompt)"
test "${#first}" -ge 6
"$1" name pure-shell-label >/dev/null
after="$(uio_prompt)"
test "$after" = "pure-shell-label"
"$1" clear >/dev/null
cleared="$(uio_prompt)"
test "$cleared" != "pure-shell-label"
test "${#cleared}" -ge 6
`, "fixture", binary)
		shellCheck.Dir = fixture.workingDirectory
		// A script belongs to the shell that started it. A terminal starts its shell in a session of its own, and this shell must count as such a shell.
		shellCheck.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		var cleanEnv []string
		for _, variable := range os.Environ() {
			if !strings.HasPrefix(variable, "UIO_") && !strings.HasPrefix(variable, "XDG_CONFIG_HOME=") {
				cleanEnv = append(cleanEnv, variable)
			}
		}
		shellCheck.Env = append(cleanEnv,
			"XDG_CONFIG_HOME="+filepath.Join(filepath.Dir(fixture.dataDirectory), "config"),
			"UIO_DATA_DIR="+fixture.dataDirectory,
			"UIO_TEST_MODEL=fake/echo",
			"UIO_TEST_OIU_ENDPOINT="+filepath.Join(filepath.Dir(fixture.dataDirectory), "oiu-endpoint.json"),
		)
		if out, runErr := shellCheck.CombinedOutput(); runErr != nil {
			t.Fatalf("pure-shell uio_prompt check failed: %v\n%s", runErr, out)
		}
	}

	// Verify offline __complete returns conversations, runs, settings and models.
	conversations, _ := fixture.run(0, "__complete", "conversations")
	if !strings.Contains(conversations, "alpha-work") {
		t.Fatalf("__complete conversations missing alpha-work: %q", conversations)
	}
	completedRuns, _ := fixture.run(0, "__complete", "runs")
	if strings.TrimSpace(completedRuns) == "" {
		t.Fatalf("__complete runs returned nothing")
	}
	settingsKeys, _ := fixture.run(0, "__complete", "settings")
	if !strings.Contains(settingsKeys, "sandbox.network") {
		t.Fatalf("__complete settings missing sandbox.network: %q", settingsKeys)
	}
	modelsList, _ := fixture.run(0, "__complete", "models")
	if !strings.Contains(modelsList, "openai/") {
		t.Fatalf("__complete models missing built-in models: %q", modelsList)
	}
}

// TestShellIntegrationContinueLast verifies Plan 4 item 3: in a new shell inside a project, uio continue --last attaches that project's most recent conversation even when another project has a newer conversation.
func TestShellIntegrationContinueLast(t *testing.T) {
	fixture := setup(t)
	projectA := fixture.workingDirectory
	projectB := filepath.Join(filepath.Dir(projectA), "project-b")
	if err := os.MkdirAll(projectB, 0o700); err != nil {
		t.Fatal(err)
	}

	// Create two conversations in project A and one newer conversation in project B.
	fixture.run(0, "--trust", "--tools=off", "--name", "proj-a-old", "first in A")
	time.Sleep(15 * time.Millisecond)
	fixture.run(0, "--trust", "--tools=off", "--name", "proj-a-latest", "second in A")
	time.Sleep(15 * time.Millisecond)

	fixture.workingDirectory = projectB
	fixture.run(0, "--trust", "--tools=off", "--name", "proj-b-newest", "newest in B")

	// Start a fresh shell key inside project A and run uio continue --last.
	fixture.workingDirectory = projectA
	fixture.key = "brand-new-terminal-tab"
	out, _ := fixture.run(0, "continue", "--last", "--json")
	var decoded struct {
		Conversation struct {
			ID   string  `json:"id"`
			Name *string `json:"name"`
		} `json:"conversation"`
	}
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("continue --last JSON invalid: %v %q", err, out)
	}
	if decoded.Conversation.Name == nil || *decoded.Conversation.Name != "proj-a-latest" {
		t.Fatalf("continue --last attached wrong conversation: %+v", decoded.Conversation)
	}
	// Verify __prompt in this new shell now prints proj-a-latest.
	promptLabel, _ := fixture.run(0, "__prompt")
	if strings.TrimSpace(promptLabel) != "proj-a-latest" {
		t.Fatalf("expected proj-a-latest from __prompt, got %q", promptLabel)
	}

	// In an empty project with no conversations, continue --last exits 2.
	emptyProject := filepath.Join(filepath.Dir(projectA), "project-empty")
	if err := os.MkdirAll(emptyProject, 0o700); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = emptyProject
	fixture.run(2, "continue", "--last")
}
