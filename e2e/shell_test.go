package e2e

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// shellQuote wraps the text in single quotes for a POSIX shell, escaping embedded single quotes, so test scripts can embed arbitrary paths safely.
func shellQuote(text string) string { return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'" }

// shellEnvironment returns the fixture environment without an explicit routing key, so uio has to find the owning shell through process ancestry as it does in a real terminal.
func shellEnvironment(fixture *testFixture) []string {
	var environment []string
	for _, variable := range fixture.command().Env {
		if !strings.HasPrefix(variable, "UIO_SHELL_KEY=") && !strings.HasPrefix(variable, "TMUX=") {
			environment = append(environment, variable)
		}
	}
	return append(environment, "UIO_BIN="+binary)
}

// shellExports spells the fixture environment as shell assignments. Shells started by a tmux server or sshd do not inherit the test process environment, so the command text itself has to carry the data directory and fake model.
func shellExports(fixture *testFixture) string {
	var parts []string
	for _, variable := range shellEnvironment(fixture) {
		name, value, _ := strings.Cut(variable, "=")
		if strings.HasPrefix(name, "UIO_") || name == "XDG_CONFIG_HOME" {
			parts = append(parts, name+"="+shellQuote(value))
		}
	}
	return "unset UIO_SHELL_KEY; export " + strings.Join(parts, " ") + "; "
}

// conversationIDs extracts the conversation of every `status --json` line in out. A PTY adds carriage returns and the shells may print diagnostics, so only the JSON object itself is decoded.
func conversationIDs(t *testing.T, output []byte) []string {
	t.Helper()
	var ids []string
	for _, line := range strings.Split(string(output), "\n") {
		start, end := strings.IndexByte(line, '{'), strings.LastIndexByte(line, '}')
		if start < 0 || end < start {
			continue
		}
		var conversation store.Conversation
		if err := member(line[start:end+1], "conversation", &conversation); err != nil {
			t.Fatalf("decode %q: %v", line, err)
		}
		if conversation.ID == "" {
			t.Fatalf("status without a conversation: %s", output)
		}
		ids = append(ids, conversation.ID)
	}
	return ids
}

// sameConversation requires count samples that all name one conversation and returns it.
func sameConversation(t *testing.T, output []byte, count int) string {
	t.Helper()
	ids := conversationIDs(t, output)
	if len(ids) != count {
		t.Fatalf("sample count %d want %d: %s", len(ids), count, output)
	}
	for _, id := range ids[1:] {
		if id != ids[0] {
			t.Fatalf("shell form rerouted: %s", output)
		}
	}
	return ids[0]
}

// TestShellIdentity protects automatic routing from several shells and ways of calling uio (plain, substitution, pipeline, subshell, nested Bash, exec). Each form must find the conversation its host shell started, and every session must get a conversation of its own. It is skipped when zsh is not installed.
func TestShellIdentity(t *testing.T) {
	if _, err := exec.LookPath("zsh"); err != nil {
		t.Skip("zsh unavailable")
	}
	fixture := setup(t)
	// Every case first starts a conversation from its host shell; each later form must still route to it, while every case runs in its own session and must get its own conversation.
	start := `"$UIO_BIN" --trust hello >/dev/null; "$UIO_BIN" status --json; `
	cases := []struct {
		name, shell, script string
		count               int
	}{
		{"plain", "zsh", `"$UIO_BIN" status --json; :`, 2},
		{"substitution", "zsh", `value=$("$UIO_BIN" status --json); printf '%s\n' "$value"; :`, 2},
		{"pipeline", "zsh", `"$UIO_BIN" status --json | cat; :`, 2},
		{"subshell", "zsh", `("$UIO_BIN" status --json); :`, 2},
		{"script", "zsh", `bash -c '"$UIO_BIN" status --json; :'; :`, 2},
		{"nested_bash", "zsh", `bash --noprofile --norc -ic '"$UIO_BIN" status --json; :'; :`, 2},
		{"exec", "zsh", `exec bash -c '"$UIO_BIN" status --json; exec zsh -f -c '\''"$UIO_BIN" status --json; :'\'`, 3},
		{"bash_substitution", "bash", `value=$("$UIO_BIN" status --json); printf '%s\n' "$value"; :`, 2},
	}
	seen := map[string]string{}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			arguments := []string{"-c", start + testCase.script}
			if testCase.shell == "zsh" {
				arguments = append([]string{"-f"}, arguments...)
			}
			command := exec.Command(testCase.shell, arguments...)
			command.Dir = fixture.workingDirectory
			command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			command.Env = shellEnvironment(fixture)
			var stderr bytes.Buffer
			command.Stderr = &stderr
			output, err := command.Output()
			if err != nil {
				t.Fatalf("%v: %s", err, stderr.String())
			}
			id := sameConversation(t, output, testCase.count)
			if previous, ok := seen[id]; ok {
				t.Fatalf("session shares a conversation with %s", previous)
			}
			seen[id] = testCase.name
		})
	}
}

// TestTmuxIdentity protects automatic routing inside tmux: two panes of one tmux server must not share a conversation.
func TestTmuxIdentity(t *testing.T) {
	for _, name := range []string{"tmux", "zsh"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skip(name + " unavailable")
		}
	}
	fixture := setup(t)
	socket := fmt.Sprintf("uio-e2e-%d", os.Getpid())
	tmux := func(arguments ...string) string {
		t.Helper()
		command := exec.Command("tmux", append([]string{"-L", socket, "-f", "/dev/null"}, arguments...)...)
		command.Env = shellEnvironment(fixture)
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("tmux: %v: %s", err, output)
		}
		return strings.TrimSpace(string(output))
	}
	first := tmux("new-session", "-d", "-s", "uio", "-c", fixture.workingDirectory, "-P", "-F", "#{pane_id}", "zsh -f")
	// The private server may already have exited with its last pane.
	t.Cleanup(func() { _ = exec.Command("tmux", "-L", socket, "kill-server").Run() })
	second := tmux("split-window", "-h", "-t", "uio:0", "-c", fixture.workingDirectory, "-P", "-F", "#{pane_id}", "zsh -f")
	var ids []string
	for _, pane := range []string{first, second} {
		directory := t.TempDir()
		output, done := shellQuote(filepath.Join(directory, "out")), filepath.Join(directory, "done")
		command := shellExports(fixture) + `"$UIO_BIN" --trust hello >/dev/null 2>&1; "$UIO_BIN" status --json > ` + output + `; value=$("$UIO_BIN" status --json); printf '%s\n' "$value" >> ` + output + `; "$UIO_BIN" status --json | cat >> ` + output + `; touch ` + shellQuote(done)
		tmux("send-keys", "-t", pane, command, "Enter")
		waitUntilFor(t, 20*time.Second, func() bool { _, err := os.Stat(done); return err == nil })
		content, err := os.ReadFile(filepath.Join(directory, "out"))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, sameConversation(t, content, 3))
	}
	if ids[0] == ids[1] {
		t.Fatal("panes share a conversation")
	}
}

// TestSSHIdentity protects automatic routing over SSH: separate SSH sessions to a private test server must not share a conversation.
func TestSSHIdentity(t *testing.T) {
	sshd, err := exec.LookPath("sshd")
	if err != nil {
		t.Skip("sshd unavailable")
	}
	for _, name := range []string{"ssh", "ssh-keygen", "bash"} {
		if _, err = exec.LookPath(name); err != nil {
			t.Skip(name + " unavailable")
		}
	}
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	fixture := setup(t)
	directory := t.TempDir()
	for _, name := range []string{"host", "client"} {
		if output, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", filepath.Join(directory, name)).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v: %s", err, output)
		}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	// The port was only reserved to pick a free number for sshd.
	_ = listener.Close()
	config := fmt.Sprintf("Port %d\nListenAddress 127.0.0.1\nHostKey %s\nPidFile %s\nAuthorizedKeysFile %s\nAllowUsers %s\nPasswordAuthentication no\nKbdInteractiveAuthentication no\nUsePAM no\nStrictModes no\nLogLevel ERROR\n", port, filepath.Join(directory, "host"), filepath.Join(directory, "pid"), filepath.Join(directory, "client.pub"), current.Username)
	configPath := filepath.Join(directory, "config")
	if err = os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	server := exec.CommandContext(ctx, sshd, "-D", "-e", "-f", configPath)
	if err = server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// The server is deliberately stopped; its exit status is expected to be an error.
		_ = server.Process.Kill()
		_ = server.Wait()
	})
	waitUntil(t, func() bool {
		connection, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 50*time.Millisecond)
		if err != nil {
			return false
		}
		// The connection only proved that sshd is listening.
		_ = connection.Close()
		return true
	})
	script := `"$UIO_BIN" --trust hello >/dev/null 2>&1; "$UIO_BIN" status --json; value=$("$UIO_BIN" status --json); printf '%s\n' "$value"; "$UIO_BIN" status --json | cat; :`
	remote := "cd " + shellQuote(fixture.workingDirectory) + " && " + shellExports(fixture) + "bash --noprofile --norc -ic " + shellQuote(script)
	var ids []string
	for session := 0; session < 2; session++ {
		command := exec.CommandContext(ctx, "ssh", "-tt", "-F", "/dev/null", "-o", "UserKnownHostsFile="+filepath.Join(directory, "known_hosts"), "-o", "StrictHostKeyChecking=accept-new", "-o", "ConnectTimeout=5", "-i", filepath.Join(directory, "client"), "-p", strconv.Itoa(port), current.Username+"@127.0.0.1", remote)
		var diagnostics bytes.Buffer
		command.Stderr = &diagnostics
		output, err := command.Output()
		if err != nil {
			t.Fatalf("ssh: %v: %s%s", err, output, diagnostics.String())
		}
		ids = append(ids, sameConversation(t, output, 3))
	}
	if ids[0] == ids[1] {
		t.Fatal("SSH sessions share a conversation")
	}
}
