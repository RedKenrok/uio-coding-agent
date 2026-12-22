package e2e

import (
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

// runInTerminal runs uio as in a real terminal, without the explicit shell key of the other tests, and returns what the terminal showed and the exit error.
func runInTerminal(t *testing.T, fixture *testFixture, arguments ...string) (string, error) {
	t.Helper()
	command := exec.Command("/bin/sh", append([]string{"-c", "\"$@\"; exit $?", "sh", binary}, arguments...)...)
	prepared := fixture.real()
	command.Dir = prepared.Dir
	command.Env = slices.DeleteFunc(prepared.Env, func(entry string) bool {
		return strings.HasPrefix(entry, "UIO_SHELL_KEY=") || strings.HasPrefix(entry, "UIO_TEST_MODEL=")
	})
	terminal, err := pty.StartWithAttrs(command, nil, &syscall.SysProcAttr{Setsid: true, Setctty: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = terminal.Close() }()
	screen := make(chan string, 1)
	go func() {
		// The read ends with an error once the last process closes the terminal.
		content, _ := io.ReadAll(terminal)
		screen <- string(content)
	}()
	finished := make(chan error, 1)
	go func() { finished <- command.Wait() }()
	select {
	case err = <-finished:
	case <-time.After(30 * time.Second):
		_ = command.Process.Kill()
		t.Fatal("uio did not finish in the terminal")
	}
	_ = terminal.Close()
	return <-screen, err
}

// TestCommandsHaveNoTerminal protects the user's terminal from sandboxed commands: they cannot open it to show a false question or read an answer, because they run in a session of their own. A program that opens a terminal of its own still works, and a subagent started from such a command still belongs to the run.
func TestCommandsHaveNoTerminal(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, fmt.Sprintf("echo planted > /dev/tty; script -q /dev/null echo own-terminal; %q --name helper 'investigate'; echo \"child $?\"; %q status --json | cut -c1-40", binary, binary))
	fakeProvider.configure(fixture, "[sandbox]\nenabled = true\n")
	screen, err := runInTerminal(t, fixture, "--trust", "work")
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	result := toolOutput(fixture)
	if !strings.Contains(result, "/dev/tty: ") || strings.Contains(strings.ReplaceAll(screen, "echo planted", ""), "planted") {
		t.Errorf("a command reached the user's terminal:\n%s\n%s", screen, result)
	}
	for _, want := range []string{"own-terminal", "child 0", "schema_version"} {
		if !strings.Contains(result, want) {
			t.Errorf("the tool output lacks %q:\n%s", want, result)
		}
	}
}
