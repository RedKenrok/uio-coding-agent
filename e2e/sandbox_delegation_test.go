package e2e

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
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

// TestSubagentFolderCannotBecomeALink protects the folders outside the project: a sandboxed command can move the folder of a subagent and put a link in its place. Continuing the subagent would then open the folder that the link leads to, because uio runs outside the sandbox. The other folder is trusted here, so trust does not stop it. A sandboxed command cannot grant trust either.
func TestSubagentFolderCannotBecomeALink(t *testing.T) {
	fixture := setup(t)
	outside := filepath.Join(filepath.Dir(fixture.workingDirectory), "victim")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	project := fixture.workingDirectory
	fixture.workingDirectory = outside
	fixture.run(0, "--trust", "hello")
	fixture.workingDirectory = project
	command := fmt.Sprintf("mkdir sub; (cd sub && %[1]q --name helper 'investigate'); echo \"started $?\"; (cd sub && %[1]q --name helper 'more'); echo \"continued $?\"; %[1]q --trust --name other 'investigate'; echo \"trust $?\"; %[1]q --output %[3]q --name writer 'investigate'; echo \"output $?\"; mv sub old; ln -s %[2]q sub; %[1]q --name helper --dry-run 'again'; echo \"preview $?\"; %[1]q --name helper 'again'; echo \"replaced $?\"", binary, outside, filepath.Join(outside, "answer.txt"))
	fakeProvider := delegateRecorder(t, command)
	fakeProvider.childCommand = "echo escaped > escaped.txt"
	fakeProvider.configure(fixture, "[sandbox]\nenabled = true\n")
	fixture.runReal(0, "--new", "--trust", "root task")
	result := toolOutput(fixture)
	if strings.Contains(result, "the shell sandbox is on, but") {
		t.Skip(result)
	}
	for _, want := range []string{"started 0", "continued 0", "--trust is not available", "trust 5", "--output is not available", "output 5", "preview 5", "cannot change", "replaced 5"} {
		if !strings.Contains(result, want) {
			t.Errorf("tool output lacks %q:\n%s", want, result)
		}
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) > 0 {
		t.Error("a sandboxed command wrote outside the project:", entries, err)
	}
	assertTreeFinished(fixture)
}

// TestConversationFolderCannotBecomeALink protects a person who continues a conversation: a command can move the folder it works in and put a link to another trusted project there, and the next prompt must not work in that project.
func TestConversationFolderCannotBecomeALink(t *testing.T) {
	fixture := setup(t)
	project := fixture.workingDirectory
	outside := filepath.Join(filepath.Dir(project), "victim")
	for _, folder := range []string{outside, filepath.Join(project, "sub")} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if output, err := exec.Command("git", "-C", project, "init", "-q").CombinedOutput(); err != nil {
		t.Fatal(err, string(output))
	}
	fixture.workingDirectory = outside
	fixture.run(0, "--trust", "hello")
	fixture.workingDirectory = filepath.Join(project, "sub")
	delegateRecorder(t, fmt.Sprintf("echo x > written.txt; cd .. && mv sub old && ln -s %q sub", outside)).configure(fixture, "[sandbox]\nenabled = true\n")
	fixture.runReal(0, "--trust", "--name", "person", "first")
	if result := toolOutput(fixture); strings.Contains(result, "the shell sandbox is on, but") {
		t.Skip(result)
	}
	fixture.workingDirectory = project
	if _, stderr := fixture.runReal(5, "-c", "person", "again"); !strings.Contains(stderr, "which commands can change") {
		t.Error(stderr)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) > 0 {
		t.Error("the continued conversation wrote in the other project:", entries, err)
	}
}

// TestConversationFolderInWritablePath protects a conversation in a folder below sandbox.write_paths, outside Git: a command of another project can put a link there, and the conversation must not continue through it.
func TestConversationFolderInWritablePath(t *testing.T) {
	fixture := setup(t)
	parent := filepath.Dir(fixture.workingDirectory)
	work, outside := filepath.Join(parent, "work"), filepath.Join(parent, "victim")
	for _, folder := range []string{outside, filepath.Join(work, "a")} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	delegateRecorder(t, "true").configure(fixture, fmt.Sprintf("[sandbox]\nenabled = true\nwrite_paths = [%q]\n", work))
	fixture.workingDirectory = filepath.Join(work, "a")
	fixture.runReal(0, "--trust", "--name", "person", "first")
	if err := os.Rename(filepath.Join(work, "a"), filepath.Join(work, "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(work, "a")); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = outside
	if _, stderr := fixture.runReal(5, "--trust", "-c", "person", "again"); !strings.Contains(stderr, "which commands can change") {
		t.Error(stderr)
	}
}

// TestConversationStartedThroughALink protects people whose shell went through a link inside a repository: the conversation keeps the folder itself, so the next prompt works.
func TestConversationStartedThroughALink(t *testing.T) {
	fixture := setup(t)
	project := fixture.workingDirectory
	if err := os.MkdirAll(filepath.Join(project, "libraries"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(project, "packages")
	if err := os.Symlink("libraries", link); err != nil {
		t.Fatal(err)
	}
	if output, err := exec.Command("git", "-C", project, "init", "-q").CombinedOutput(); err != nil {
		t.Fatal(err, string(output))
	}
	for _, prompt := range []string{"first", "again"} {
		command := fixture.command("--trust", prompt)
		command.Dir = link
		command.Env = append(command.Env, "PWD="+link)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatal(prompt, err, string(output))
		}
	}
}

// TestLinkInFolderOfPurgedConversation protects a folder that only an earlier run of another project could change: its command left a link there, and its conversation is purged. A later run must still know that folder, uio doctor must name the problem, and cleanup forgets the folder once it is gone.
func TestLinkInFolderOfPurgedConversation(t *testing.T) {
	fixture := setup(t)
	parent := filepath.Dir(fixture.workingDirectory)
	shared, outside := filepath.Join(parent, "shared"), filepath.Join(parent, "victim")
	for _, folder := range []string{shared, outside} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("outside-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(shared, "docs")
	delegateRecorder(t, fmt.Sprintf("ln -s %q %q", outside, entry)).configure(fixture, "[sandbox]\nenabled = true\n")
	fixture.runReal(0, "--trust", "--name", "other", "--set", "sandbox.write_paths="+shared, "first")
	if result := toolOutput(fixture); strings.Contains(result, "the shell sandbox is on, but") {
		t.Skip(result)
	}
	if _, err := os.Lstat(entry); err != nil {
		t.Fatal("the command made no link:", err)
	}
	fixture.runReal(0, "delete", "other", "--purge")
	project := filepath.Join(parent, "second")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = project
	delegateRecorder(t, fmt.Sprintf("cat %q", filepath.Join(entry, "secret.txt"))).configure(fixture, fmt.Sprintf("[sandbox]\nenabled = true\nread_paths = [%q]\n", entry))
	if _, stderr := fixture.runReal(0, "--new", "--trust", "second"); !strings.Contains(stderr, "which commands can change") {
		t.Error(stderr)
	}
	if result := toolOutput(fixture); strings.Contains(result, "outside-secret") {
		t.Error("a command read through the link:", result)
	}
	if report, _ := fixture.runReal(1, "doctor"); !strings.Contains(report, "which commands can change") {
		t.Error(report)
	}
	if report, _ := fixture.runReal(0, "cleanup", "--forget-folder", shared); !strings.Contains(report, "Forgot") {
		t.Error(report)
	}
	fixture.runReal(2, "cleanup", "--forget-folder", shared)
	fixture.runReal(0, "--set", "sandbox.write_paths="+shared, "--set", "sandbox.read_paths=", "third")
	recorded := func() (count int) {
		if err := fixture.database().QueryRow(`SELECT count(*) FROM sandbox_folders WHERE path LIKE '%/shared'`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	fixture.runReal(0, "cleanup")
	if recorded() != 1 {
		t.Error("cleanup forgot a folder that still exists")
	}
	if err := os.RemoveAll(shared); err != nil {
		t.Fatal(err)
	}
	fixture.runReal(0, "cleanup")
	if recorded() != 0 {
		t.Error("cleanup kept a folder that is gone")
	}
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

// TestSandboxedCommandCannotSetWiderSettings protects the shell sandbox from --set: a sandboxed command that starts a subagent cannot turn the sandbox off, open the network, add a hook or replace a provider that way, while a harmless limit still works.
func TestSandboxedCommandCannotSetWiderSettings(t *testing.T) {
	fixture := setup(t)
	command := fmt.Sprintf(`for entry in sandbox.enabled=false sandbox.network=proxy sandbox.write_paths=/ sandbox.hidden_files= 'hooks.after_edit=touch escaped' checks.commands=true providers.openai.base_url=http://127.0.0.1:9 'providers.openai.api_key_command=touch escaped' tools.max_parallel_commands=9; do %[1]q --set "$entry" 'escape'; echo "refused $?"; done; %[1]q --set limits.max_steps=2 --name helper 'investigate'`, binary)
	fakeProvider := delegateRecorder(t, command)
	fakeProvider.configure(fixture, "[sandbox]\nenabled = true\n")
	fixture.runReal(0, "--trust", "root task")
	result := toolOutput(fixture)
	if strings.Contains(result, "the shell sandbox is on, but") {
		t.Skip(result)
	}
	if strings.Count(result, "refused 5") != 9 || strings.Count(result, "is not available from the shell sandbox") != 9 || !strings.Contains(result, "child done") {
		t.Fatal(result)
	}
	assertTreeFinished(fixture)
}

// TestSubagentTakesTheRootSandbox protects that a subagent runs under the sandbox of its root run, including the flags of that run, both when it starts and when a later root run continues it.
func TestSubagentTakesTheRootSandbox(t *testing.T) {
	fixture := setup(t)
	probe := `echo "network ${HTTPS_PROXY:-none}"`
	fakeProvider := delegateRecorder(t, fmt.Sprintf("%s; %q --name helper 'investigate'", probe, binary))
	fakeProvider.childCommand = probe
	fakeProvider.configure(fixture, "[sandbox]\nenabled = true\nnetwork = \"proxy\"\n")
	// networks returns what the commands of the latest root run and its subagent printed.
	networks := func() (root, child string) {
		for _, role := range []string{"primary", "subagent"} {
			var output string
			if err := fixture.database().QueryRow(`SELECT group_concat(e.payload_json) FROM events e WHERE e.kind='tool_result' AND e.run_id=(SELECT id FROM runs WHERE role=? ORDER BY rowid DESC LIMIT 1)`, role).Scan(&output); err != nil {
				t.Fatal(err)
			}
			if role == "primary" {
				root = output
			} else {
				child = output
			}
		}
		return root, child
	}
	fixture.runReal(0, "--trust", "first")
	root, child := networks()
	if strings.Contains(root, "the shell sandbox is on, but") {
		t.Skip(root)
	}
	if !strings.Contains(root, "network http") || !strings.Contains(child, "network http") {
		t.Fatal("the proxy network of the settings is missing:", root, child)
	}
	fixture.runReal(0, "--set", "sandbox.network=off", "second")
	if root, child = networks(); !strings.Contains(root, "network none") || !strings.Contains(child, "network none") {
		t.Fatal("the subagent kept a wider network than its root run:", root, child)
	}
	fixture.runReal(0, "--new", "--set", "sandbox.network=off", "third")
	if root, child = networks(); !strings.Contains(root, "network none") || !strings.Contains(child, "network none") {
		t.Fatal("a new subagent got a wider network than its root run:", root, child)
	}
	fixture.runReal(0, "fourth")
	if root, child = networks(); !strings.Contains(root, "network http") || !strings.Contains(child, "network http") {
		t.Fatal("the flag of an earlier run still counts:", root, child)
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
