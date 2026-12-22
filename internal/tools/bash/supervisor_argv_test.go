package bash

import (
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
)

// TestSupervisorOmitsEnvironmentFromArgv verifies that neither sandboxed nor unsandboxed supervisor argv contains environment variables or secret markers, even with a large environment.
func TestSupervisorOmitsEnvironmentFromArgv(t *testing.T) {
	const secretMarker = "SYNTHETIC_SECRET_MARKER_987654321"
	t.Setenv("UIO_TEST_SECRET_MARKER", secretMarker)
	t.Setenv("UIO_TEST_LARGE_ENV", strings.Repeat("X", 128*1024))
	t.Setenv("UIO_TEST_PROVIDER_KEY", "PROVIDER_KEY_SHOULD_BE_STRIPPED")

	workDir := t.TempDir()
	run := core.Run{ID: "run1", Conversation: "conv1", WorkDir: workDir, Tools: true}
	command := core.Command{Call: core.Call{ID: "call1"}, Text: "echo ok"}

	// Unsandboxed mode.
	unsandboxed := Tool{Enabled: true, KeyVariables: []string{"UIO_TEST_PROVIDER_KEY"}}
	cmd, payload, err := unsandboxed.supervisor(run, command, "/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(cmd.Args, " ")
	if strings.Contains(joined, secretMarker) || strings.Contains(joined, "UIO_TEST_LARGE_ENV") || strings.Contains(joined, "PROVIDER_KEY_SHOULD_BE_STRIPPED") {
		t.Fatalf("unsandboxed supervisor argv leaked environment data: %q", joined)
	}
	if !strings.Contains(string(payload), secretMarker) {
		t.Fatal("unsandboxed delegation payload should carry allowed environment variables over the private pipe")
	}
	if strings.Contains(string(payload), "PROVIDER_KEY_SHOULD_BE_STRIPPED") {
		t.Fatal("unsandboxed delegation payload must strip KeyVariables")
	}

	// Sandboxed mode.
	policy, err := sandbox.Build(sandbox.Options{WorkingDirectory: workDir, DataDirectory: t.TempDir(), Run: "run1", Executable: "/bin/true"})
	if err != nil {
		t.Fatal(err)
	}
	sandboxed := Tool{
		Enabled:      true,
		KeyVariables: []string{"UIO_TEST_PROVIDER_KEY"},
		Sandbox:      &Sandbox{Policy: policy},
	}
	cmd, payload, err = sandboxed.supervisor(run, command, "/bin/true")
	if err != nil {
		t.Fatal(err)
	}
	joined = strings.Join(cmd.Args, " ")
	if strings.Contains(joined, secretMarker) || strings.Contains(joined, "UIO_TEST_LARGE_ENV") || strings.Contains(joined, "PROVIDER_KEY_SHOULD_BE_STRIPPED") {
		t.Fatalf("sandboxed supervisor argv leaked environment data: %q", joined)
	}
	if strings.Contains(string(payload), secretMarker) || strings.Contains(string(payload), "PROVIDER_KEY_SHOULD_BE_STRIPPED") {
		t.Fatal("sandboxed delegation payload must not contain host secrets")
	}
}
