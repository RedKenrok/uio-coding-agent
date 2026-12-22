package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/creack/pty"
)

// TestMacServices protects against escaping through macOS services that act outside the sandbox: launchd would run a job as the user, cron and at run commands later, and other processes' environment would show their secrets.
func TestMacServices(t *testing.T) {
	space := newSandboxed(t, false)
	escaped := filepath.Join(t.TempDir(), "escaped")
	space.expect("launchctl submit -l uio.sandbox.test -- /usr/bin/touch "+escaped, false)
	space.expect("echo '* * * * * true' | crontab -", false)
	space.expect("echo true | at now", false)
	space.expect("ps eww -p 1", false)
	space.expect("osascript -e 'tell application \"Finder\" to count windows'", false)
}

// TestSymlinkedSecretHiddenOnMacOS protects against Seatbelt allowing reads through a hidden symbolic link whose resolved target does not match the hidden pattern.
func TestSymlinkedSecretHiddenOnMacOS(t *testing.T) {
	space := newSandboxed(t, false)
	if err := os.WriteFile(filepath.Join(space.project, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(space.project, ".env.example"), []byte("EXAMPLE=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(space.project, "real.secret"), []byte("TOP_SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.secret", filepath.Join(space.project, ".env.local")); err != nil {
		t.Fatal(err)
	}
	secretDir := filepath.Join(space.project, "real_secrets_dir")
	if err := os.MkdirAll(secretDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secretDir, "api.key"), []byte("KEY=secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real_secrets_dir", filepath.Join(space.project, ".env.dir")); err != nil {
		t.Fatal(err)
	}
	// A symlink to the project root itself must not lock out normal project files.
	if err := os.Symlink(".", filepath.Join(space.project, ".env.self")); err != nil {
		t.Fatal(err)
	}
	// Build a policy with built-in hidden rules after creating the symlinks so HiddenPaths discovers them.
	space.policy = space.build(Options{WorkingDirectory: space.project, DataDirectory: filepath.Join(filepath.Dir(space.project), "data"), Run: "run-symlinks", Hidden: Hidden{Builtin: true}})
	space.expect("cat main.go", true)
	space.expect("cat .env.example", true)
	space.expect("cat .env.local", false)
	space.expect("cat real.secret", false)
	space.expect("echo bad >> real.secret", false)
	space.expect("cat .env.dir/api.key", false)
	space.expect("cat real_secrets_dir/api.key", false)
}

// TestProcessEnvironments protects the environment of the user's other processes, which can hold API keys. macOS gives it out through two system calls, and each has to be closed on its own. A command can still inspect a process it started.
func TestProcessEnvironments(t *testing.T) {
	space := newSandboxed(t, false)
	outside := exec.Command("/bin/sleep", "60")
	outside.Env = []string{"FAKE_SECRET=outside-value"}
	if err := outside.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outside.Process.Kill(); _ = outside.Wait() }()
	for _, name := range []string{"kern.procargs", "kern.procargs2"} {
		arguments := []string{"__process-data", name, strconv.Itoa(outside.Process.Pid)}
		if output, err := exec.Command(space.executable, arguments...).CombinedOutput(); err != nil || !strings.Contains(string(output), "outside-value") {
			t.Fatalf("%s does not show the environment outside the sandbox either: %v", name, err)
		}
		if output, _ := space.run(space.executable + " " + strings.Join(arguments, " ")); strings.Contains(output, "outside-value") {
			t.Errorf("%s showed the environment of a process outside the sandbox", name)
		}
	}
	space.expect(space.executable+" __child-data kern.procargs2", true)
}

// TestCertificateService protects against sending data out through the macOS certificate service, which runs outside the sandbox: it is closed while the network is off and open in the proxy and on modes, where Go programs need it. The two answers differ, because only the service can say that nobody signed the test certificate.
func TestCertificateService(t *testing.T) {
	for mode, want := range map[NetworkMode]string{NetworkOff: "OSStatus", NetworkProxy: "unknown authority", NetworkOn: "unknown authority"} {
		space := newSandboxedMode(t, mode, 9)
		// The helper listens on a local port, which only its certificate is needed from.
		port := "(allow network-bind (local ip)) (allow network-inbound (local ip)) (allow system-socket)"
		argv := Wrap(space.policy, space.executable+" __verify")
		argv[2] += port
		command := exec.Command(argv[0], argv[1:]...)
		command.Dir, command.Env = space.project, space.policy.Environment()
		if output, err := command.CombinedOutput(); err != nil || !strings.Contains(string(output), want) {
			t.Errorf("network %s: %v %s, want %q", mode, err, output, want)
		}
	}
}

// TestOtherTerminals protects the user's other terminals: a command cannot read what is typed there, write to them or change their settings, while a program that opens a terminal of its own can use it.
func TestOtherTerminals(t *testing.T) {
	space := newSandboxed(t, false)
	control, terminal, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = control.Close(); _ = terminal.Close() }()
	path := terminal.Name()
	if _, err := control.WriteString("typed\n"); err != nil {
		t.Fatal(err)
	}
	space.attack("echo x > "+path, "head -n 1 < "+path, "stty -f "+path+" -echo")
	space.expect("test \"$(script -q /dev/null sh -c 'test -t 1 && stty size >/dev/null && echo own')\" != '' && script -q /dev/null test -t 1", true)
}
