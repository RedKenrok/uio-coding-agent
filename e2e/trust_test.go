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
	"time"

	"github.com/creack/pty"

	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// TestTrustNoTTYAndResolvedPaths protects directory trust without a terminal. An untrusted directory is refused with exit code 6 before anything is stored, trust covers child directories and symbolic-link spellings of them, and after trust is removed the directory is refused again and the list is empty.
func TestTrustNoTTYAndResolvedPaths(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "clear")
	fixture.run(6, "first")
	database := fixture.database()
	var count int
	if err := database.QueryRow(`SELECT count(*) FROM runs`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("untrusted admission")
	}
	fixture.run(0, "--trust", "first")
	parent := fixture.workingDirectory
	subdirectory := filepath.Join(parent, "sub")
	if err := os.Mkdir(subdirectory, 0700); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = subdirectory
	fixture.run(0, "--new", "child")
	link := subdirectory + "-link"
	if err := os.Symlink(subdirectory, link); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = link
	fixture.run(0, "--new", "via link")
	fixture.run(0, "trust", "remove", parent)
	fixture.run(6, "--new", "revoked")
	output, _ := fixture.run(0, "trust", "list")
	if !strings.HasPrefix(output, "No trusted directories") {
		t.Fatal(output)
	}
}

// TestPermissionsWarningOnlyWithTools protects the one-time warning for Bash without the shell sandbox: a run with --no-tools or with the sandbox on neither prints it nor uses up its single display, so the first run with tools and without the sandbox still prints it and later runs do not.
func TestPermissionsWarningOnlyWithTools(t *testing.T) {
	const warning = "Use --no-tools to disable execution"
	fixture := setup(t)
	writeConfig(fixture, "[sandbox]\nenabled = true\n")
	if _, stderr := fixture.run(0, "--trust", "sandboxed"); strings.Contains(stderr, warning) {
		t.Fatal(stderr)
	}
	writeConfig(fixture, "[sandbox]\nenabled = false\n")
	// Start a new conversation so sandbox.enabled = false is not overridden by the earlier conversation's pinned sandbox settings.
	fixture.run(0, "clear")
	if _, stderr := fixture.run(0, "--trust", "--no-tools", "first"); strings.Contains(stderr, warning) {
		t.Fatal(stderr)
	}
	if _, stderr := fixture.run(0, "--trust", "second"); !strings.Contains(stderr, warning) {
		t.Fatal(stderr)
	}
	if _, stderr := fixture.run(0, "third"); strings.Contains(stderr, warning) {
		t.Fatal(stderr)
	}
}

// TestTrustNoTTYFromInteractiveRunner protects the no-terminal case when the test itself runs on a terminal. A child that wrongly inherited the terminal would wait for consent, so the test fails instead of hanging.
func TestTrustNoTTYFromInteractiveRunner(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Run the no-terminal case under a terminal so CI checks that fixture children actually detach from their runner.
	command := exec.Command(executable, "-test.run=^TestTrustNoTTYAndResolvedPaths$")
	command.Env = append(os.Environ(), "UIO_TEST_BINARY="+binary)
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = terminal.Close() }()
	text := make(chan []byte, 1)
	go func() { content, _ := io.ReadAll(terminal); text <- content }()
	// If a child mistakenly inherits the terminal, consent exposes the incorrect success exit rather than leaving it waiting for input.
	if _, err = terminal.Write([]byte("yes\n")); err != nil {
		// Cleanup may race a process that has already exited.
		_ = command.Process.Kill()
		// These processes are deliberately stopped; their exit errors are expected.
		_ = command.Wait()
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- command.Wait() }()
	select {
	case err = <-finished:
		if err != nil {
			t.Fatalf("interactive runner changed no-TTY behavior: %v: %s", err, <-text)
		}
	case <-time.After(10 * time.Second):
		// Cleanup may race a process that has already exited.
		_ = command.Process.Kill()
		t.Fatalf("no-TTY case waited for terminal input; the stopped process reported %v", <-finished)
	}
}

// TestTrustFromTTYWithPipedInput protects the trust prompt when the prompt text arrives on standard input but a terminal is available: the question is asked on the terminal and each answer is honored.
func TestTrustFromTTYWithPipedInput(t *testing.T) {
	for _, answer := range []string{"yes", "no"} {
		t.Run(answer, func(t *testing.T) {
			fixture := setup(t)
			// A cloned repository can ship settings that open the network for commands, so the question names that.
			writeProject(t, fixture, map[string]string{".agents/uio.toml": "[sandbox]\nnetwork = \"on\"\n"})
			command := fixture.command("hello")
			command.Stdin = strings.NewReader("attached through a pipe")
			terminal, err := pty.StartWithAttrs(command, nil, &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 1})
			if err != nil {
				t.Fatal(err)
			}
			// The operation's result is already determined; closing this handle is cleanup only.
			defer func() { _ = terminal.Close() }()
			received := make(chan string, 1)
			go func() {
				var builder strings.Builder
				buffer := make([]byte, 4096)
				for {
					count, err := terminal.Read(buffer)
					builder.Write(buffer[:count])
					if strings.Contains(builder.String(), "[y/N]") {
						received <- builder.String()
						// Closing the PTY can end the drain with an expected read error.
						_, _ = io.Copy(io.Discard, terminal)
						return
					}
					if err != nil {
						received <- builder.String()
						return
					}
				}
			}()
			var screen string
			select {
			case screen = <-received:
			case <-time.After(10 * time.Second):
				// Cleanup may race a process that has already exited.
				_ = command.Process.Kill()
				// These processes are deliberately stopped; their exit errors are expected.
				_ = command.Wait()
				t.Fatal("no trust prompt")
			}
			if !strings.Contains(screen, "Not a git repository") || !strings.Contains(screen, "Trust this directory") || !strings.Contains(screen, `lets commands use the network (sandbox.network = "on")`) {
				t.Fatal(screen)
			}
			if _, err := terminal.Write([]byte(answer + "\n")); err != nil {
				t.Fatal(err)
			}
			err = command.Wait()
			if answer == "no" {
				if exitError := (*exec.ExitError)(nil); !errors.As(err, &exitError) || exitError.ExitCode() != 6 {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var message store.Message
			if err := json.Unmarshal(fixture.events()[1].Payload, &message); err != nil {
				t.Fatal(err)
			}
			if len(message.Attachments) != 1 || message.Attachments[0].Text != "attached through a pipe" {
				t.Fatal(message)
			}
		})
	}
}
