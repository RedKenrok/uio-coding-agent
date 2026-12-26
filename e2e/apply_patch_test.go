package e2e

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/prompt"
)

// patchCommand runs the uio binary under another program name or with arguments in the fixture's project, with the patch on stdin, and returns the exit code and both outputs.
func patchCommand(t *testing.T, fixture *testFixture, program string, stdin string, environment []string, arguments ...string) (int, string, string) {
	t.Helper()
	command := exec.Command(program, arguments...)
	command.Dir = fixture.workingDirectory
	command.Env = append(os.Environ(), environment...)
	command.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err := command.Run()
	code := 0
	if exitError := (*exec.ExitError)(nil); errors.As(err, &exitError) {
		code = exitError.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return code, stdout.String(), stderr.String()
}

// TestApplyPatchCommandForms protects every way to start the command: the apply_patch and applypatch program names through links to the binary and uio apply_patch, with the patch on stdin or as the argument, --check, each exit code, and help that follows UIO_EDIT_FORMAT.
func TestApplyPatchCommandForms(t *testing.T) {
	fixture := setup(t)
	links := t.TempDir()
	for _, name := range []string{"apply_patch", "applypatch"} {
		if err := os.Symlink(binary, filepath.Join(links, name)); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(fixture.workingDirectory, "a.txt")
	if err := os.WriteFile(path, []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(content)
	}
	patch := func(from, to string) string {
		return fmt.Sprintf("*** Begin Patch\n*** Update File: a.txt\n-%s\n+%s\n*** End Patch\n", from, to)
	}
	if code, stdout, stderr := patchCommand(t, fixture, filepath.Join(links, "apply_patch"), patch("one", "two"), nil); code != 0 || stdout != "Updated a.txt: line 1\n" || read() != "two\n" {
		t.Fatal(code, stdout, stderr)
	}
	if code, stdout, stderr := patchCommand(t, fixture, filepath.Join(links, "applypatch"), "", nil, "--check", patch("two", "three")); code != 0 || !strings.HasPrefix(stdout, "Check only") || read() != "two\n" {
		t.Fatal(code, stdout, stderr)
	}
	if code, stdout, stderr := patchCommand(t, fixture, binary, "", nil, "apply_patch", "a.txt\n<<<<<<< SEARCH\ntwo\n=======\nthree\n>>>>>>> REPLACE\n"); code != 0 || read() != "three\n" {
		t.Fatal(code, stdout, stderr)
	}
	if code, _, stderr := patchCommand(t, fixture, binary, patch("missing", "x"), nil, "applypatch"); code != 1 || !strings.Contains(stderr, "a.txt hunk 1 does not fit") {
		t.Fatal(code, stderr)
	}
	if code, _, stderr := patchCommand(t, fixture, filepath.Join(links, "apply_patch"), "not a patch\n", nil); code != 2 || !strings.Contains(stderr, "unrecognized patch") {
		t.Fatal(code, stderr)
	}
	if code, stdout, _ := patchCommand(t, fixture, filepath.Join(links, "apply_patch"), "", []string{"UIO_EDIT_FORMAT=search_replace"}, "--help"); code != 0 || strings.Index(stdout, "Format search_replace") > strings.Index(stdout, "Format apply_patch") {
		t.Fatal(code, stdout)
	}
	if stdout, _ := fixture.run(0, "help", "apply_patch"); !strings.HasPrefix(stdout, "uio apply_patch [--check] [--allow-outside] [PATCH]") {
		t.Fatal(stdout)
	}
}

// TestApplyPatchFromBash protects the commands uio links into runs: a primary agent finds uio and apply_patch on PATH through the run's links and starts its subagent as plain uio, the subagent finds apply_patch the same way, each sees its model's edit format in UIO_EDIT_FORMAT, and each first request explains that format. The parent has no record value and gets the default for a model that is not Claude; the child's record names its format.
func TestApplyPatchFromBash(t *testing.T) {
	fixture := setup(t)
	for name, content := range map[string]string{"a.txt": "one\n", "b.txt": "alpha\n"} {
		if err := os.WriteFile(filepath.Join(fixture.workingDirectory, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	parent := "echo \"format=$UIO_EDIT_FORMAT\"; command -v apply_patch uio; apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: a.txt\n-one\n+two\n*** End Patch\nEOF\nuio --name worker 'edit b'"
	fakeProvider := delegateRecorder(t, parent)
	fakeProvider.childCommand = "echo \"format=$UIO_EDIT_FORMAT\"; apply_patch <<'EOF'\nb.txt\n<<<<<<< SEARCH\nalpha\n=======\nbeta\n>>>>>>> REPLACE\nEOF"
	fakeProvider.configure(fixture, "[tools]\napply_patch = true\n")
	path := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio", "config.toml")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte(strings.Replace(string(content), "[models.\"recorder/child\"]\n", "[models.\"recorder/child\"]\nedit_format = \"search_replace\"\n", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.runReal(0, "--trust", "edit the files")
	for name, want := range map[string]string{"a.txt": "two\n", "b.txt": "beta\n"} {
		if content, err := os.ReadFile(filepath.Join(fixture.workingDirectory, name)); err != nil || string(content) != want {
			t.Fatal(name, string(content), err)
		}
	}
	output := toolOutput(fixture)
	for _, name := range []string{"apply_patch", "uio"} {
		if !regexp.MustCompile(regexp.QuoteMeta(filepath.Join(fixture.dataDirectory, "bin")) + `/[0-9a-f]+-session/` + name + `\\n`).MatchString(output) {
			t.Fatal(name+" must come from the run's links:", output)
		}
	}
	for _, want := range []string{"format=apply_patch", "format=search_replace", "Updated a.txt: line 1", "Updated b.txt: line 1"} {
		if !strings.Contains(output, want) {
			t.Fatal(want, output)
		}
	}
	fakeProvider.mutex.Lock()
	defer fakeProvider.mutex.Unlock()
	guidance := map[string]string{"parent": prompt.EditGuidance("apply_patch"), "child": prompt.EditGuidance("search_replace")}
	for _, body := range fakeProvider.requests {
		for role, text := range guidance {
			// uio encodes requests without HTML escaping, so the guidance appears in the body as written.
			if bytes.Contains(body, []byte("\"model\":\""+role)) && bytes.Contains(body, []byte(text)) {
				delete(guidance, role)
			}
		}
	}
	if len(guidance) != 0 {
		t.Fatal("first requests lack the edit guidance of", guidance)
	}
}

// TestApplyPatchOffByDefault protects the default settings: the parent and its subagent find uio but not apply_patch on PATH, the first request does not name the command, and git apply works in the sandbox in the form the guidance explains.
func TestApplyPatchOffByDefault(t *testing.T) {
	fixture := setup(t)
	path := filepath.Join(fixture.workingDirectory, "a.txt")
	if err := os.WriteFile(path, []byte("one\ntwo\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeProvider := delegateRecorder(t, "command -v uio; command -v apply_patch applypatch || echo parent-without; git apply --recount <<'EOF'\n--- a/a.txt\n+++ b/a.txt\n@@ -1,9 +1,9 @@\n one\n-two\n+TWO\n three\nEOF\nuio --name worker 'look'")
	fakeProvider.childCommand = "command -v apply_patch applypatch || echo child-without"
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "look around")
	if content, err := os.ReadFile(path); err != nil || string(content) != "one\nTWO\nthree\n" {
		t.Fatal(string(content), err)
	}
	output := toolOutput(fixture)
	if !regexp.MustCompile(regexp.QuoteMeta(filepath.Join(fixture.dataDirectory, "bin")) + `/[0-9a-f]+-uio-session/uio\\n`).MatchString(output) {
		t.Fatal("uio must come from the run's links:", output)
	}
	for _, want := range []string{"parent-without", "child-without"} {
		if !strings.Contains(output, want) {
			t.Fatal(want, output)
		}
	}
	fakeProvider.mutex.Lock()
	defer fakeProvider.mutex.Unlock()
	if len(fakeProvider.requests) == 0 || bytes.Contains(fakeProvider.requests[0], []byte("apply_patch")) {
		t.Fatal("the first request names apply_patch")
	}
}
