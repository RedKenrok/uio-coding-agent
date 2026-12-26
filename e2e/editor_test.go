package e2e

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/creack/pty"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// editorScript writes a shell script that stands in for the user's editor and returns its path. The script receives the prompt file as its argument, as a real editor does.
func editorScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "editor")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// inTerminal runs uio on a pseudo-terminal, which --edit needs for the editor, with editor as EDITOR. It returns the exit code and everything uio and the editor wrote to the terminal.
func inTerminal(t *testing.T, fixture *testFixture, editor string, arguments ...string) (int, string) {
	t.Helper()
	return inTerminalWithEnvironment(t, fixture, []string{"VISUAL=", "EDITOR=" + editor}, arguments...)
}

// savedPrompts lists the prompt files uio keeps in its data directory.
func savedPrompts(t *testing.T, fixture *testFixture) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(fixture.dataDirectory, "prompts", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

// TestEditPromptSendsTextAsWritten protects uio --edit: text with characters a shell would change, and several paragraphs, reaches the conversation exactly as written apart from the trimmed ends, a prompt given on the command line starts the file, and the file is removed once the prompt is stored.
func TestEditPromptSendsTextAsWritten(t *testing.T) {
	fixture := setup(t)
	want := "# Plan\n\nUse $HOME, `pwd`, 'single' and \"double\" quotes!\n\nSecond paragraph."
	editor := editorScript(t, "grep -q 'start text' \"$1\" || exit 1\ncat > \"$1\" <<'EOF'\n\n"+want+"\n\nEOF\n")
	if code, output := inTerminal(t, fixture, editor, "--trust", "--edit", "start text"); code != 0 {
		t.Fatal(code, output)
	}
	var message struct{ Instruction string }
	for _, event := range fixture.events() {
		if event.Kind == core.EventUserMessage {
			if err := json.Unmarshal(event.Payload, &message); err != nil {
				t.Fatal(err)
			}
		}
	}
	if message.Instruction != want {
		t.Fatalf("got %q, want %q", message.Instruction, want)
	}
	if saved := savedPrompts(t, fixture); len(saved) != 0 {
		t.Fatal("sent prompt kept", saved)
	}
}

// TestEditPromptEmptyOrWithoutTerminal protects the ways --edit sends nothing: an empty file exits 2 without a conversation turn or a kept file, and a process without a terminal exits 2 before any editor runs.
func TestEditPromptEmptyOrWithoutTerminal(t *testing.T) {
	fixture := setup(t)
	code, output := inTerminal(t, fixture, editorScript(t, "printf '  \\n' > \"$1\"\n"), "--trust", "--edit")
	if code != core.ExitUsage || !strings.Contains(output, "empty prompt, nothing sent") {
		t.Fatal(code, output)
	}
	if saved := savedPrompts(t, fixture); len(saved) != 0 {
		t.Fatal("empty prompt kept", saved)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	command := fixture.command("--trust", "--edit")
	command.Env = append(command.Env, "VISUAL=", "EDITOR="+editorScript(t, "touch "+marker+"\n"))
	// A new session has no controlling terminal, so /dev/tty cannot be opened, as in a cron job or a CI step.
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	content, err := command.CombinedOutput()
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) || exitError.ExitCode() != core.ExitUsage || !strings.Contains(string(content), "terminal") {
		t.Fatal(err, string(content))
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("editor ran without a terminal")
	}
}

// TestEditPromptKeptWhenBusy protects that text written in the editor is never lost: a busy conversation exits 3 and names the kept file, and --edit-file sends that file once the conversation is free and then removes it.
func TestEditPromptKeptWhenBusy(t *testing.T) {
	fixture := setup(t)
	command, path := paused(fixture, "after_admission", "first")
	code, output := inTerminal(t, fixture, editorScript(t, "printf 'kept prompt\\n' > \"$1\"\n"), "--trust", "--edit")
	saved := savedPrompts(t, fixture)
	if code != core.ExitBusy || len(saved) != 1 || !strings.Contains(output, "--edit-file") {
		t.Fatal(code, output, saved)
	}
	if err := os.WriteFile(path+".release", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err != nil {
		t.Fatal(err)
	}
	if code, output = inTerminal(t, fixture, "true", "--trust", "--edit-file", saved[0]); code != 0 {
		t.Fatal(code, output)
	}
	history, _ := fixture.run(0, "history")
	if !strings.Contains(history, "kept prompt") {
		t.Fatal(history)
	}
	if remaining := savedPrompts(t, fixture); len(remaining) != 0 {
		t.Fatal("sent prompt kept", remaining)
	}
}

// inTerminalWithEnvironment runs uio on a pseudo-terminal with extra environment variables and returns the exit code and terminal output.
func inTerminalWithEnvironment(test *testing.T, fixture *testFixture, extraEnvironment []string, arguments ...string) (int, string) {
	test.Helper()
	command := fixture.command(arguments...)
	command.Env = append(command.Env, extraEnvironment...)
	terminal, startError := pty.Start(command)
	if startError != nil {
		test.Fatal(startError)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = terminal.Close() }()
	text := make(chan []byte, 1)
	go func() { content, _ := io.ReadAll(terminal); text <- content }()
	waitError := command.Wait()
	var exitError *exec.ExitError
	code := 0
	if errors.As(waitError, &exitError) {
		code = exitError.ExitCode()
	} else if waitError != nil {
		test.Fatal(waitError)
	}
	return code, string(<-text)
}

// TestEditPromptFallbackOrder protects the editor fallback list end-to-end: when VISUAL and EDITOR are unset, uio runs the first available editor from nano, pico, vim and vi on PATH, and fails cleanly without saving an empty prompt when none exist.
func TestEditPromptFallbackOrder(test *testing.T) {
	fixture := setup(test)
	shellPath, lookupError := exec.LookPath("sh")
	if lookupError != nil {
		test.Fatal(lookupError)
	}
	binDirectory := test.TempDir()
	// Symlink sh into an isolated PATH so system editors outside this test directory cannot be picked up.
	if linkError := os.Symlink(shellPath, filepath.Join(binDirectory, "sh")); linkError != nil {
		test.Fatal(linkError)
	}
	environment := []string{"VISUAL=", "EDITOR=", "PATH=" + binDirectory}
	exitCode, terminalOutput := inTerminalWithEnvironment(test, fixture, environment, "--trust", "--tools=off", "--edit")
	if exitCode != core.ExitFailure || !strings.Contains(terminalOutput, "no editor found") {
		test.Fatal(exitCode, terminalOutput)
	}
	if saved := savedPrompts(test, fixture); len(saved) != 0 {
		test.Fatal("prompt file created without an editor", saved)
	}
	for _, name := range []string{"pico", "vim"} {
		scriptPath := filepath.Join(binDirectory, name)
		scriptBody := "#!/bin/sh\nprintf 'written by " + name + "\\n' > \"$1\"\n"
		if writeError := os.WriteFile(scriptPath, []byte(scriptBody), 0o700); writeError != nil {
			test.Fatal(writeError)
		}
	}
	exitCode, terminalOutput = inTerminalWithEnvironment(test, fixture, environment, "--trust", "--tools=off", "--edit")
	if exitCode != 0 {
		test.Fatal(exitCode, terminalOutput)
	}
	history, _ := fixture.run(0, "history")
	if !strings.Contains(history, "written by pico") {
		test.Fatal(history)
	}
}

// TestPersonInsideUioIsNotAnAgent protects nested agent detection by evidence: uio status from an editor that uio --edit started, and from a script whose name starts with uio-, belongs to a person and must not be refused as an agent.
func TestPersonInsideUioIsNotAnAgent(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "first")
	marker := filepath.Join(t.TempDir(), "status-exit")
	editor := editorScript(t, "'"+binary+"' status > "+marker+".log 2>&1; echo $? > "+marker+"\necho second > \"$1\"\n")
	if code, output := inTerminal(t, fixture, editor, "--edit"); code != 0 {
		t.Fatal(code, output)
	}
	if exit, err := os.ReadFile(marker); err != nil || strings.TrimSpace(string(exit)) != "0" {
		log, _ := os.ReadFile(marker + ".log")
		t.Fatalf("uio status from the editor exited %q: %v %s", exit, err, log)
	}
	wrapper := filepath.Join(t.TempDir(), "uio-wrapper")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec '"+binary+"' status\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	command := fixture.command()
	command.Path, command.Args = wrapper, []string{wrapper}
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatal("uio status from a script named uio-wrapper was refused:", string(output), err)
	}
}
