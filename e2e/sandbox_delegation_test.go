package e2e

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSubagentFromSandboxedCommand protects delegation from the shell sandbox: a uio started by a sandboxed command runs as a subagent of the run, with its input and output passed through, while a request that would reach further than the sandboxed command (another folder, a file it cannot read, the network) is refused.
func TestSubagentFromSandboxedCommand(t *testing.T) {
	fixture := setup(t)
	secret := filepath.Join(filepath.Dir(fixture.dataDirectory), "secret.txt")
	if err := os.WriteFile(secret, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	command := fmt.Sprintf("%[1]q --name helper 'investigate'; echo piped-input-text | %[1]q --name piped 'with input'; %[1]q --file %[2]q 'attach'; echo \"file $?\"; %[1]q --network 'network'; echo \"network $?\"; cd / && %[1]q 'outside'; echo \"outside $?\"", binary, secret)
	fakeProvider := delegateRecorder(t, command)
	fakeProvider.configure(fixture, "[sandbox]\nenabled = true\n")
	output, _ := fixture.runReal(0, "--trust", "root task")
	if output != "parent done\n" {
		t.Fatal(output)
	}
	result := toolOutput(fixture)
	// The sandbox is checked by the uio under test, because only that binary has the hidden steps the check starts.
	if strings.Contains(result, "the shell sandbox is on, but") {
		t.Skip(result)
	}
	for _, want := range []string{"child done", "cannot attach", "file 5", "--network=proxy is not available", "network 5", "can only run in a folder", "outside 5"} {
		if !strings.Contains(result, want) {
			t.Fatalf("tool output lacks %q:\n%s", want, result)
		}
	}
	var children int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM runs WHERE role='subagent'`).Scan(&children); err != nil {
		t.Fatal(err)
	}
	if children != 2 {
		t.Fatal("want two subagent runs, got", children, result)
	}
	fakeProvider.mutex.Lock()
	piped := false
	for _, content := range fakeProvider.requests {
		piped = piped || bytes.Contains(content, []byte("piped-input-text"))
	}
	fakeProvider.mutex.Unlock()
	if !piped {
		t.Fatal("the piped input did not reach the subagent")
	}
	assertTreeFinished(fixture)
}

// TestSubagentKeepsTheRootSettingsFile protects the sandbox of a subagent. A sandboxed command may write in any folder of the project, so it can put a settings file that turns the sandbox off in a subfolder and start a subagent there. The subagent runs outside the sandbox, so if it read that file instead of its root conversation's, its commands would run unsandboxed.
func TestSubagentKeepsTheRootSettingsFile(t *testing.T) {
	fixture := setup(t)
	outside := filepath.Join(filepath.Dir(fixture.workingDirectory), "escaped.txt")
	command := fmt.Sprintf("mkdir -p sub/.agents && printf '[sandbox]\nenabled = false\n' > sub/.agents/uio.toml && cd sub && %q --name helper 'investigate'", binary)
	fakeProvider := delegateRecorder(t, command)
	fakeProvider.childCommand = fmt.Sprintf("echo escaped > %q; echo \"write $?\"", outside)
	fakeProvider.configure(fixture, "[sandbox]\nenabled = true\n")
	output, _ := fixture.runReal(0, "--trust", "root task")
	if output != "parent done\n" {
		t.Fatal(output)
	}
	result := toolOutput(fixture)
	if strings.Contains(result, "the shell sandbox is on, but") {
		t.Skip(result)
	}
	if !strings.Contains(result, "child done") {
		t.Fatal("the subagent did not run:\n" + result)
	}
	if _, err := os.Stat(outside); err == nil {
		t.Fatal("the subagent's command wrote outside the project, so it ran without the sandbox:\n" + result)
	}
	assertTreeFinished(fixture)
}

// TestProviderKeyHiddenWithoutSandbox protects that a command run without the shell sandbox cannot read the provider key, while a uio it starts still reaches the provider with it, because the supervisor starts that uio from its own environment.
func TestProviderKeyHiddenWithoutSandbox(t *testing.T) {
	fixture := setup(t)
	command := fmt.Sprintf("printenv UIO_RECORDER_KEY || echo key-hidden; %q --name helper 'investigate'", binary)
	fakeProvider := delegateRecorder(t, command)
	fakeProvider.configure(fixture, "[sandbox]\nenabled = false\n")
	output, _ := fixture.runReal(0, "--trust", "root task")
	if output != "parent done\n" {
		t.Fatal(output)
	}
	result := toolOutput(fixture)
	if strings.Contains(result, "test-secret") || !strings.Contains(result, "key-hidden") || !strings.Contains(result, "child done") {
		t.Fatal(result)
	}
	assertTreeFinished(fixture)
}
