package applypatch

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

// workspace is a temporary working directory with files, in which the command runs.
type workspace struct {
	t         *testing.T
	directory string
}

// newWorkspace creates the files and makes their directory the working directory.
func newWorkspace(t *testing.T, files map[string]string) workspace {
	t.Helper()
	directory := t.TempDir()
	for name, content := range files {
		path := filepath.Join(directory, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(directory)
	return workspace{t: t, directory: directory}
}

// run applies a patch given on stdin and returns the exit code and both outputs.
func (space workspace) run(patch string, arguments ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := Main(arguments, strings.NewReader(patch), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

// read returns a file's content, or "<missing>" when it does not exist.
func (space workspace) read(name string) string {
	content, err := os.ReadFile(filepath.Join(space.directory, name))
	if err != nil {
		return "<missing>"
	}
	return string(content)
}

// expect runs a patch and checks its exit code, a part of its output and the resulting files.
func (space workspace) expect(patch string, code int, output string, files map[string]string) {
	space.t.Helper()
	got, stdout, stderr := space.run(patch)
	if got != code || !strings.Contains(stdout+stderr, output) {
		space.t.Fatalf("exit %d, want %d; output does not contain %q:\n%s%s", got, code, output, stdout, stderr)
	}
	for name, want := range files {
		if content := space.read(name); content != want {
			space.t.Fatalf("%s is %q, want %q", name, content, want)
		}
	}
}

const calc = "multiply() {\n\techo $(( $1 + $2 ))\n}\n\nadd() {\n\techo $(( $1 + $2 ))\n}\n"

// TestApplyPatchFormat protects the Codex envelope: update with an @@ line, add, delete and move in one patch, with the success report.
func TestApplyPatchFormat(t *testing.T) {
	space := newWorkspace(t, map[string]string{"lib/calc.sh": calc, "old.txt": "x\n", "move.txt": "a\nb\n"})
	space.expect("*** Begin Patch\n*** Update File: lib/calc.sh\n@@ multiply() {\n-\techo $(( $1 + $2 ))\n+\techo $(( $1 * $2 ))\n*** Add File: docs/usage.md\n+one\n+two\n*** Delete File: old.txt\n*** Update File: move.txt\n*** Move to: moved.txt\n@@\n a\n-b\n+c\n*** End Patch", 0, "Updated lib/calc.sh: line 2\nAdded docs/usage.md: 2 lines\nDeleted old.txt\nMoved move.txt to moved.txt: line 2\n", map[string]string{
		"lib/calc.sh":   strings.Replace(calc, "+", "*", 1),
		"docs/usage.md": "one\ntwo\n",
		"old.txt":       "<missing>",
		"move.txt":      "<missing>",
		"moved.txt":     "a\nc\n",
	})
}

// TestHeredocWrapperAndEnvironmentLine protects Codex's leniency: a heredoc wrapper inside the patch and an Environment ID line are skipped, and markers may carry spaces.
func TestHeredocWrapperAndEnvironmentLine(t *testing.T) {
	space := newWorkspace(t, map[string]string{"a.txt": "one\n"})
	space.expect("apply_patch <<'EOF'\n  *** Begin Patch  \n*** Environment ID: x\n*** Update File: a.txt\n-one\n+two\n*** End Patch\nEOF\n", 0, "Updated a.txt", map[string]string{"a.txt": "two\n"})
}

// TestMalformedPatches protects exit 2 and a message that names the problem for patches that cannot be read.
func TestMalformedPatches(t *testing.T) {
	space := newWorkspace(t, map[string]string{"a.txt": "one\n"})
	for _, testCase := range []struct{ patch, message string }{
		{"", "no patch given"},
		{"hello\n", "unrecognized patch"},
		{"*** Begin Patch\n*** Update File: a.txt\n-one\n+two\n", "does not end with *** End Patch"},
		{"*** Begin Patch\n*** Update File: a.txt\n*one\n*** End Patch\n", "line 3: a hunk line starts with"},
		{"*** Begin Patch\n*** Add File: b.txt\nno plus\n*** End Patch\n", "every line of an added file starts with +"},
		{"*** Begin Patch\n*** Update File: a.txt\n*** End Patch\n", "has no hunks"},
		{"a.txt\n<<<<<<< SEARCH\none\n>>>>>>> REPLACE\n", "no ======= line"},
		{"<<<<<<< SEARCH\none\n=======\ntwo\n>>>>>>> REPLACE\n", "name the file"},
		{"a.txt\n<<<<<<< SEARCH\none\n=======\ntwo\n", "no >>>>>>> REPLACE"},
	} {
		code, _, stderr := space.run(testCase.patch)
		if code != ExitUsage || !strings.Contains(stderr, testCase.message) {
			t.Errorf("%q: exit %d, %q", testCase.patch, code, stderr)
		}
	}
	if space.read("a.txt") != "one\n" {
		t.Fatal("a malformed patch changed a file")
	}
}

// TestSearchReplaceFormat protects search_replace blocks: fenced and unfenced blocks, several blocks for one file applied in order, unchanged lines kept, and file creation from an empty SEARCH part.
func TestSearchReplaceFormat(t *testing.T) {
	space := newWorkspace(t, map[string]string{"calc.py": "def add(a, b):\n    return a + b\n\ndef mul(a, b):\n    return a + b  \n"})
	space.expect("calc.py\n```python\n<<<<<<< SEARCH\ndef mul(a, b):\n    return a + b\n=======\ndef mul(a, b):\n    return a * b\n>>>>>>> REPLACE\n```\ncalc.py\n<<<<<<< SEARCH\ndef add(a, b):\n=======\ndef add(a, b, c=0):\n>>>>>>> REPLACE\nnew.txt\n<<<<<<< SEARCH\n=======\nhello\n>>>>>>> REPLACE\n", 0, "Updated calc.py: line 1, line 5\ncalc.py block 1: matched ignoring trailing whitespace\nAdded new.txt: 1 line\n", map[string]string{
		"calc.py": "def add(a, b, c=0):\n    return a + b\n\ndef mul(a, b):\n    return a * b\n",
		"new.txt": "hello\n",
	})
	space.expect("new.txt\n<<<<<<< SEARCH\n=======\nagain\n>>>>>>> REPLACE\n", 1, "new.txt already exists", map[string]string{"new.txt": "hello\n"})
}

// TestSubstringSearch protects the part-of-a-line match of a search_replace block: a unique piece of a line is replaced alone, and an ambiguous piece fails with every line.
func TestSubstringSearch(t *testing.T) {
	space := newWorkspace(t, map[string]string{"calc.sh": calc, "one.txt": "value = compute(1 + 2) # sum\n"})
	space.expect("one.txt\n<<<<<<< SEARCH\n1 + 2\n=======\n1 * 2\n>>>>>>> REPLACE\n", 0, "one.txt block 1: matched part of a line", map[string]string{"one.txt": "value = compute(1 * 2) # sum\n"})
	space.expect("calc.sh\n<<<<<<< SEARCH\n$1 + $2\n=======\n$1 * $2\n>>>>>>> REPLACE\n", 1, "calc.sh block 1 fits at lines 2 and 6", map[string]string{"calc.sh": calc})
}

// TestSeparatorInContent protects blocks whose text contains a ======= line: the reading with the longest SEARCH part that fits applies, so an underline in the file stays an underline, and a block that no reading fits is malformed.
func TestSeparatorInContent(t *testing.T) {
	space := newWorkspace(t, map[string]string{"README.rst": "Title\n=======\n\ntext\n"})
	space.expect("README.rst\n<<<<<<< SEARCH\nTitle\n=======\n=======\nHeading\n=======\n>>>>>>> REPLACE\n", 0, "Updated README.rst", map[string]string{"README.rst": "Heading\n=======\n\ntext\n"})
	space.expect("README.rst\n<<<<<<< SEARCH\nmissing\n=======\n=======\nother\n>>>>>>> REPLACE\n", 2, "has several ======= lines (patch lines 4, 5), and no way to read them fits", map[string]string{"README.rst": "Heading\n=======\n\ntext\n"})
}

// TestToleranceLadder protects each tolerance step and its report: trailing whitespace, Unicode punctuation, and a uniform indentation change that the new lines receive too.
func TestToleranceLadder(t *testing.T) {
	space := newWorkspace(t, map[string]string{
		"trailing.txt": "keep  \nold\t\n",
		"quotes.txt":   "say \u201chi\u201d \u2013 now\nend\n",
		"indent.py":    "class A:\n    def f(self):\n        return 1\n",
		"mixed.py":     "a:\n    b\n      c\n",
	})
	space.expect("*** Begin Patch\n*** Update File: trailing.txt\n keep\n-old\n+new\n*** End Patch\n", 0, "trailing.txt hunk 1: matched ignoring trailing whitespace", map[string]string{"trailing.txt": "keep  \nnew\n"})
	space.expect("*** Begin Patch\n*** Update File: quotes.txt\n-say \"hi\" - now\n+say \"bye\"\n*** End Patch\n", 0, "Unicode punctuation", map[string]string{"quotes.txt": "say \"bye\"\nend\n"})
	space.expect("*** Begin Patch\n*** Update File: indent.py\n def f(self):\n-    return 1\n+    return 2\n*** End Patch\n", 0, "indented 4 spaces more than in the patch", map[string]string{"indent.py": "class A:\n    def f(self):\n        return 2\n"})
	space.expect("*** Begin Patch\n*** Update File: mixed.py\n b\n-c\n+d\n*** End Patch\n", 1, "mixed.py hunk 1 does not fit", map[string]string{"mixed.py": "a:\n    b\n      c\n"})
}

// TestAmbiguityOrderAndAnchors protects uniqueness: a hunk that fits twice fails with every line, an @@ line picks the first match after it, and hunks are searched in order.
func TestAmbiguityOrderAndAnchors(t *testing.T) {
	space := newWorkspace(t, map[string]string{"calc.sh": calc})
	space.expect("*** Begin Patch\n*** Update File: calc.sh\n-\techo $(( $1 + $2 ))\n+\techo 0\n*** End Patch\n", 1, "calc.sh hunk 1 fits at lines 2 and 6", map[string]string{"calc.sh": calc})
	after := "multiply() {\n\techo $(( $1 + $2 ))\n}\n\nadd() {\n\techo sum\n}\n"
	space.expect("*** Begin Patch\n*** Update File: calc.sh\n@@ add() {\n-\techo $(( $1 + $2 ))\n+\techo sum\n*** End Patch\n", 0, "Updated calc.sh: line 6", map[string]string{"calc.sh": after})
	space.expect("*** Begin Patch\n*** Update File: calc.sh\n@@ add() {\n-\techo sum\n+\techo plus\n@@ multiply() {\n-\techo $(( $1 + $2 ))\n+\techo times\n*** End Patch\n", 1, "the @@ line \"multiply() {\" was not found after the previous hunk", map[string]string{"calc.sh": after})
	space.expect("*** Begin Patch\n*** Update File: calc.sh\n add() {\n-\techo sum\n+\techo plus\n@@\n multiply() {\n-\techo $(( $1 + $2 ))\n+\techo times\n*** End Patch\n", 1, "fits only before the previous hunk", map[string]string{"calc.sh": after})
}

// TestLooseAnchors protects the @@ lines models write in practice: a bare name that only occurs inside the line it names, and a name followed by unified diff line numbers, both pick the function they name instead of failing.
func TestLooseAnchors(t *testing.T) {
	handlers := "func handleCreate() error {\n\treturn fmt.Errorf(\"decode: %w\", err)\n}\n\nfunc handleUpdate() error {\n\treturn fmt.Errorf(\"decode: %w\", err)\n}\n"
	updated := strings.Replace(handlers, "func handleUpdate() error {\n\treturn fmt.Errorf(\"decode: %w\"", "func handleUpdate() error {\n\treturn fmt.Errorf(\"decode update: %w\"", 1)
	for _, anchor := range []string{"handleUpdate", "handleUpdate -10,6 +10,6", "handleUpdate 13,12", "func handleUpdate() error { -5,3 +5,3 @@"} {
		space := newWorkspace(t, map[string]string{"handlers.go": handlers})
		space.expect("*** Begin Patch\n*** Update File: handlers.go\n@@ "+anchor+"\n-\treturn fmt.Errorf(\"decode: %w\", err)\n+\treturn fmt.Errorf(\"decode update: %w\", err)\n*** End Patch\n", 0, "Updated handlers.go: line 6", map[string]string{"handlers.go": updated})
	}
}

// TestAnchorRepeatedAsOldLine protects a hunk whose first old line is the line its @@ line names: it applies there, and a hunk whose old lines are still in the file is never reported as already applied.
func TestAnchorRepeatedAsOldLine(t *testing.T) {
	space := newWorkspace(t, map[string]string{"config.py": "def parse_config(path):\ndef load_config(path):\n    return path\n"})
	space.expect("*** Begin Patch\n*** Update File: config.py\n@@ def parse_config(path):\n-def parse_config(path):\n def load_config(path):\n     return path\n*** End Patch\n", 0, "Updated config.py: removed at line 1", map[string]string{"config.py": "def load_config(path):\n    return path\n"})
	space = newWorkspace(t, map[string]string{"order.txt": "alpha\nbeta\nmarker\ngamma\n"})
	space.expect("*** Begin Patch\n*** Update File: order.txt\n@@ marker\n-alpha\n+gamma\n*** End Patch\n", 1, "order.txt hunk 1 does not fit", map[string]string{"order.txt": "alpha\nbeta\nmarker\ngamma\n"})
}

// TestAlreadyApplied protects resending: hunks whose new lines are present once are skipped and reported, so a patch sent twice changes nothing the second time.
func TestAlreadyApplied(t *testing.T) {
	space := newWorkspace(t, map[string]string{"a.txt": "one\ntwo\nthree\n"})
	patch := "*** Begin Patch\n*** Update File: a.txt\n one\n-two\n+2\n three\n*** End Patch\n"
	space.expect(patch, 0, "Updated a.txt: line 2", map[string]string{"a.txt": "one\n2\nthree\n"})
	space.expect(patch, 0, "Unchanged a.txt: every hunk was already applied\na.txt hunk 1: already applied; skipped", map[string]string{"a.txt": "one\n2\nthree\n"})
}

// TestAllOrNothing protects atomicity across files: a hunk that does not fit in a later file leaves every file unchanged and names the closest lines.
func TestAllOrNothing(t *testing.T) {
	space := newWorkspace(t, map[string]string{"a.txt": "one\n", "b.txt": "alpha\nbeta\ngamma\n"})
	space.expect("*** Begin Patch\n*** Update File: a.txt\n-one\n+1\n*** Update File: b.txt\n alpha\n-betta\n gamma\n*** End Patch\n", 1, "b.txt hunk 1 does not fit.\nClosest lines 1-3 (2 of 3 equal):\n  patch: betta\n  file:  beta\nNothing was written", map[string]string{"a.txt": "one\n", "b.txt": "alpha\nbeta\ngamma\n"})
}

// TestRestoreAfterFailedWrite protects the restore: when a later file cannot be written, the files written before it get their old content back.
func TestRestoreAfterFailedWrite(t *testing.T) {
	// Root ignores directory permissions, so the write this test relies on failing would succeed.
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	space := newWorkspace(t, map[string]string{"a.txt": "one\n", "locked/b.txt": "two\n"})
	result, err := Plan(space.directory, "", "*** Begin Patch\n*** Update File: a.txt\n-one\n+1\n*** Update File: locked/b.txt\n-two\n+2\n*** End Patch\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(space.directory, "locked"), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(space.directory, "locked"), 0o755) })
	err = result.Write()
	if err == nil || !strings.Contains(err.Error(), "were restored, so nothing changed") || space.read("a.txt") != "one\n" || space.read("locked/b.txt") != "two\n" {
		t.Fatal(err, space.read("a.txt"))
	}
}

// TestLineEndingsAndFinalNewline protects a CRLF file keeping CRLF on new lines, a file without a final newline keeping that, and a unified diff marker that removes the final newline.
func TestLineEndingsAndFinalNewline(t *testing.T) {
	space := newWorkspace(t, map[string]string{"crlf.txt": "a\r\nb\r\n", "open.txt": "a\nb", "diff.txt": "x\ny\n"})
	space.expect("*** Begin Patch\n*** Update File: crlf.txt\n a\n-b\n+c\n+d\n*** End Patch\n", 0, "lines 2-3", map[string]string{"crlf.txt": "a\r\nc\r\nd\r\n"})
	space.expect("*** Begin Patch\n*** Update File: open.txt\n-b\n+c\n*** End of File\n*** End Patch\n", 0, "Updated open.txt", map[string]string{"open.txt": "a\nc"})
	space.expect("--- a/diff.txt\n+++ b/diff.txt\n@@ -1,2 +1,2 @@\n x\n-y\n+z\n\\ No newline at end of file\n", 0, "Updated diff.txt", map[string]string{"diff.txt": "x\nz"})
}

// TestUnifiedDiff protects git's format: wrong hunk numbers are ignored, extended headers are skipped, and /dev/null sides add and delete files.
func TestUnifiedDiff(t *testing.T) {
	space := newWorkspace(t, map[string]string{"a.txt": "one\ntwo\nthree\n", "gone.txt": "bye\n"})
	space.expect("diff --git a/a.txt b/a.txt\nindex 1..2 100644\n--- a/a.txt\n+++ b/a.txt\n@@ -9,9 +9,9 @@ heading\n one\n-two\n+2\n three\ndiff --git a/new.txt b/new.txt\nnew file mode 100644\n--- /dev/null\n+++ b/new.txt\n@@ -0,0 +1,2 @@\n+n1\n+n2\n--- a/gone.txt\n+++ /dev/null\n@@ -1 +0,0 @@\n-bye\n", 0, "Updated a.txt: line 2\nAdded new.txt: 2 lines\nDeleted gone.txt", map[string]string{"a.txt": "one\n2\nthree\n", "new.txt": "n1\nn2\n", "gone.txt": "<missing>"})
}

// names lists the files in the workspace as the disk spells them.
func (space workspace) names() string {
	entries, err := os.ReadDir(space.directory)
	if err != nil {
		space.t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return strings.Join(names, " ")
}

// skipCaseSensitive skips a test about spellings of one name on a disk where they are two names.
func (space workspace) skipCaseSensitive(name string) {
	if _, err := os.Stat(filepath.Join(space.directory, strings.ToUpper(name))); err != nil {
		space.t.Skip("the disk tells capitals apart")
	}
}

// TestGitDiffWithoutText protects the parts of a git diff that have no --- and +++ lines: a rename without edits, an empty new or deleted file and a program. The diff comes from git itself, with names that git quotes.
func TestGitDiffWithoutText(t *testing.T) {
	space := newWorkspace(t, map[string]string{"old name.txt": "same\n", "edit.txt": "one\ntwo\n", "empty-gone.txt": "", "both.txt": "a\nb\nc\nd\ne\n", "picture.bin": "a\x00b", "naïve.txt": "x\n"})
	git := func(arguments ...string) string {
		t.Helper()
		command := exec.Command("git", append([]string{"-c", "user.name=a", "-c", "user.email=a@example.com", "-c", "commit.gpgsign=false"}, arguments...)...)
		command.Dir, command.Env = space.directory, append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", arguments, err, output)
		}
		return string(output)
	}
	git("init", "-q")
	git("add", "-A")
	git("commit", "-qm", "start")
	git("mv", "old name.txt", "new name.txt")
	git("mv", "both.txt", "tab\tboth.txt")
	git("mv", "picture.bin", "moved.bin")
	git("rm", "-q", "empty-gone.txt")
	for name, content := range map[string]string{"edit.txt": "one\n2\n", "tab\tboth.txt": "a\nb\nc\nd\nE\n", "empty new.txt": "", "run.sh": "#!/bin/sh\n", "naïve.txt": "y\n", "café.txt": "new\n"} {
		if err := os.WriteFile(filepath.Join(space.directory, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(filepath.Join(space.directory, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	patch, want := git("diff", "--cached", "-M"), git("write-tree")
	git("reset", "-q", "--hard")
	space.expect(patch, 0, "Moved old name.txt to new name.txt\n", map[string]string{"new name.txt": "same\n", "old name.txt": "<missing>", "moved.bin": "a\x00b", "empty new.txt": "", "café.txt": "new\n"})
	git("add", "-A")
	if got := git("write-tree"); got != want {
		t.Fatalf("the patch gives another tree:\n%s", git("status", "--short"))
	}
}

// TestGitDiffRefusals protects that a diff with a part that a text patch cannot make is refused as a whole, instead of applying the rest and reporting success.
func TestGitDiffRefusals(t *testing.T) {
	text := "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-one\n+1\n"
	for part, message := range map[string]string{
		"diff --git a/p.png b/p.png\nindex 1..2 100644\nBinary files a/p.png and b/p.png differ\n": "binary file",
		"diff --git a/p.png b/p.png\nindex 1..2 100644\nGIT binary patch\nliteral 3\n":             "binary file",
		"diff --git a/run.sh b/run.sh\nold mode 100644\nnew mode 100755\n":                         "chmod",
		"diff --git a/link b/link\nnew file mode 120000\n--- /dev/null\n+++ b/link\n@@\n+a.txt\n":  "symbolic link",
		"diff --git a/a.txt b/c.txt\nsimilarity index 100%\ncopy from a.txt\ncopy to c.txt\n":      "copy the file with cp",
	} {
		space := newWorkspace(t, map[string]string{"a.txt": "one\n"})
		space.expect(text+part, 2, message, map[string]string{"a.txt": "one\n"})
	}
}

// TestSpellingsOfOneName protects files on a disk that ignores capitals: edits under two spellings all arrive, a patch can change the spelling, and two hard links stay two files.
func TestSpellingsOfOneName(t *testing.T) {
	space := newWorkspace(t, map[string]string{"Readme.md": "a\nb\nc\nd\n"})
	space.skipCaseSensitive("Readme.md")
	space.expect("*** Begin Patch\n*** Update File: Readme.md\n-a\n+A\n*** Update File: README.md\n-d\n+D\n*** End Patch\n", 0, "", map[string]string{"Readme.md": "A\nb\nc\nD\n"})
	space.expect("*** Begin Patch\n*** Update File: Readme.md\n*** Move to: README.md\n*** End Patch\n", 0, "Moved Readme.md to README.md\n", map[string]string{"README.md": "A\nb\nc\nD\n"})
	if names := space.names(); names != "README.md" {
		t.Fatal(names)
	}
	space.expect("*** Begin Patch\n*** Update File: README.md\n*** Move to: ReadMe.md\n-b\n+B\n*** End Patch\n", 0, "Moved README.md to ReadMe.md: line 2\n", map[string]string{"ReadMe.md": "A\nB\nc\nD\n"})
	if names := space.names(); names != "ReadMe.md" {
		t.Fatal(names)
	}
	space.expect("*** Begin Patch\n*** Delete File: ReadMe.md\n*** Add File: readme.md\n+new\n*** End Patch\n", 0, "Added readme.md", map[string]string{"readme.md": "new\n"})
	if names := space.names(); names != "readme.md" {
		t.Fatal(names)
	}
	// A failure later in the patch brings the old spelling back.
	if err := os.Mkdir(filepath.Join(space.directory, "locked"), 0o755); err != nil {
		t.Fatal(err)
	}
	result, err := Plan(space.directory, "", "*** Begin Patch\n*** Update File: readme.md\n*** Move to: README.md\n-new\n+newer\n*** Add File: locked/b.txt\n+b\n*** End Patch\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(space.directory, "locked"), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(space.directory, "locked"), 0o755) })
	if os.Geteuid() != 0 {
		if err := result.Write(); err == nil || space.names() != "locked readme.md" || space.read("readme.md") != "new\n" {
			t.Fatal(err, space.names(), space.read("readme.md"))
		}
	}
	links := newWorkspace(t, map[string]string{"one.txt": "a\nb\n"})
	if err := os.Link("one.txt", "two.txt"); err != nil {
		t.Fatal(err)
	}
	links.expect("*** Begin Patch\n*** Update File: one.txt\n-a\n+A\n*** Update File: two.txt\n-b\n+B\n*** End Patch\n", 0, "", map[string]string{"one.txt": "A\nb\n", "two.txt": "a\nB\n"})
}

// TestMoveOfSymlink protects a symbolic link against a move that would take its target away.
func TestMoveOfSymlink(t *testing.T) {
	space := newWorkspace(t, map[string]string{"real.txt": "one\n"})
	if err := os.Symlink("real.txt", "link.txt"); err != nil {
		t.Fatal(err)
	}
	space.expect("*** Begin Patch\n*** Update File: link.txt\n*** Move to: moved.txt\n-one\n+1\n*** End Patch\n", 1, "cannot move link.txt: it is a symbolic link to real.txt", map[string]string{"real.txt": "one\n", "link.txt": "one\n", "moved.txt": "<missing>"})
}

// TestByteOrderMark protects a file that starts with an invisible byte order mark: a hunk fits its first line with and without the mark, and the mark stays unless the hunk removes it.
func TestByteOrderMark(t *testing.T) {
	source := byteOrderMark + "using System;\nclass A {}\n"
	for patch, want := range map[string]string{
		"*** Begin Patch\n*** Update File: a.cs\n-using System;\n+using Other;\n class A {}\n*** End Patch\n":                                                                                             byteOrderMark + "using Other;\nclass A {}\n",
		"--- a/a.cs\n+++ b/a.cs\n@@ -1,2 +1,2 @@\n " + byteOrderMark + "using System;\n-class A {}\n+class B {}\n":                                                                                        byteOrderMark + "using System;\nclass B {}\n",
		"--- a/a.cs\n+++ b/a.cs\n@@ -1,2 +1,2 @@\n-" + byteOrderMark + "using System;\n+using System;\n class A {}\n":                                                                                     "using System;\nclass A {}\n",
		"a.cs\n<<<<<<< SEARCH\nusing System;\n=======\nusing Other;\n>>>>>>> REPLACE\n":                                                                                                                   byteOrderMark + "using Other;\nclass A {}\n",
		"a.cs\n<<<<<<< SEARCH\n" + byteOrderMark + "using System;\n=======\nusing Other;\n>>>>>>> REPLACE\n":                                                                                              "using Other;\nclass A {}\n",
		"*** Begin Patch\n*** Update File: a.cs\n*** Move to: b.cs\n-class A {}\n+class B {}\n*** Update File: b.cs\n-class B {}\n+class C {}\n*** Update File: b.cs\n*** Move to: a.cs\n*** End Patch\n": byteOrderMark + "using System;\nclass C {}\n",
	} {
		newWorkspace(t, map[string]string{"a.cs": source}).expect(patch, 0, "", map[string]string{"a.cs": want})
	}
}

// TestFileChecks protects the refusals: a missing file, adding over an existing path, a binary file and a directory, each with exit 1 and nothing written.
func TestFileChecks(t *testing.T) {
	space := newWorkspace(t, map[string]string{"a.txt": "one\n", "binary.dat": "a\x00b\n"})
	if err := os.Mkdir(filepath.Join(space.directory, "folder"), 0o755); err != nil {
		t.Fatal(err)
	}
	space.expect("*** Begin Patch\n*** Update File: missing.txt\n-a\n+b\n*** End Patch\n", 1, "missing.txt does not exist; add it with *** Add File:", nil)
	space.expect("*** Begin Patch\n*** Add File: a.txt\n+x\n*** End Patch\n", 1, "a.txt already exists; update it, or delete it first", map[string]string{"a.txt": "one\n"})
	space.expect("*** Begin Patch\n*** Update File: binary.dat\n-a\n+b\n*** End Patch\n", 1, "binary.dat is a binary file", nil)
	space.expect("*** Begin Patch\n*** Update File: folder\n-a\n+b\n*** End Patch\n", 1, "folder is a directory", nil)
	space.expect("*** Begin Patch\n*** Delete File: missing.txt\n*** End Patch\n", 1, "missing.txt does not exist, so it cannot be deleted", nil)
}

// TestPermissionsAndSymlinks protects that an update keeps the file's mode, edits the target of a symlink and leaves the link in place.
func TestPermissionsAndSymlinks(t *testing.T) {
	space := newWorkspace(t, map[string]string{"run.sh": "echo a\n"})
	if err := os.Chmod(filepath.Join(space.directory, "run.sh"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("run.sh", filepath.Join(space.directory, "link.sh")); err != nil {
		t.Fatal(err)
	}
	space.expect("*** Begin Patch\n*** Update File: link.sh\n-echo a\n+echo b\n*** End Patch\n", 0, "Updated link.sh", map[string]string{"run.sh": "echo b\n"})
	info, err := os.Lstat(filepath.Join(space.directory, "link.sh"))
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the symlink was replaced", err)
	}
	if info, err = os.Stat(filepath.Join(space.directory, "run.sh")); err != nil || info.Mode().Perm() != 0o750 {
		t.Fatal("the mode changed", err)
	}
}

// TestCheckAndArgument protects --check, which reports without writing, and a patch given as the argument instead of stdin.
func TestCheckAndArgument(t *testing.T) {
	space := newWorkspace(t, map[string]string{"a.txt": "one\n"})
	patch := "*** Begin Patch\n*** Update File: a.txt\n-one\n+two\n*** End Patch\n"
	var stdout, stderr bytes.Buffer
	if code := Main([]string{"--check", patch}, strings.NewReader(""), &stdout, &stderr); code != 0 || !strings.HasPrefix(stdout.String(), "Check only; nothing was written.\nUpdated a.txt") || space.read("a.txt") != "one\n" {
		t.Fatal(code, stdout.String(), stderr.String())
	}
	if code := Main([]string{patch}, strings.NewReader(""), &stdout, &stderr); code != 0 || space.read("a.txt") != "two\n" {
		t.Fatal(code, stderr.String())
	}
	if code := Main([]string{"--force"}, strings.NewReader(""), &stdout, &stderr); code != ExitUsage {
		t.Fatal(code)
	}
}

// TestHelpOrder protects that the run's edit format is explained first.
func TestHelpOrder(t *testing.T) {
	for format, first := range map[string]string{"search_replace": "Format search_replace", "apply_patch": "Format apply_patch", "": "Format apply_patch"} {
		help := Help(format)
		if !strings.HasPrefix(help[strings.Index(help, "Format "):], first) {
			t.Errorf("%q: %s", format, help)
		}
	}
}

// FuzzParse protects the parser and the placing rules against panics on any input.
func FuzzParse(f *testing.F) {
	f.Add("*** Begin Patch\n*** Update File: a.txt\n@@ x\n-one\n+two\n*** End of File\n*** End Patch\n")
	f.Add("a.txt\n<<<<<<< SEARCH\none\n=======\n=======\n>>>>>>> REPLACE\n")
	f.Add("--- a/a.txt\n+++ b/a.txt\n@@ -1 +1 @@\n-one\n+two\n\\ No newline at end of file\n")
	f.Fuzz(func(t *testing.T, patch string) {
		changes, _, err := Parse(patch)
		if err != nil {
			return
		}
		for _, change := range changes {
			if change.Kind != Update {
				continue
			}
			current := &state{file: parseDocument("one\ntwo\none\n")}
			for _, hunk := range change.Hunks {
				if hunk.block() {
					_, _ = current.placeBlock(change.Path, hunk, 1)
				} else {
					_, _ = current.placeHunk(change.Path, hunk)
				}
			}
		}
	})
}

// TestBlankLineCounts protects the last tolerance step: old lines that differ from the file only in how many blank lines separate them still fit, the file keeps its own blank lines, and a removed blank line must match the file's count. When a hunk does not fit, the message names the blank-line difference instead of pairing every later line wrongly.
func TestBlankLineCounts(t *testing.T) {
	shapes := "def area():\n    return 1\n\n\ndef perimeter():\n    return 2\n"
	space := newWorkspace(t, map[string]string{"shapes.py": shapes, "list.txt": "x\n\ny\nz\n", "gap.txt": "a\n\n\nb\n"})
	space.expect("shapes.py\n<<<<<<< SEARCH\n    return 1\n\ndef perimeter():\n    return 2\n=======\n    return 1\n\ndef perimeter():\n    return 3\n>>>>>>> REPLACE\n", 0, "shapes.py block 1: matched ignoring the number of blank lines between lines", map[string]string{"shapes.py": strings.Replace(shapes, "return 2", "return 3", 1)})
	space.expect("*** Begin Patch\n*** Update File: list.txt\n x\n-y\n+Y\n*** End Patch\n", 0, "list.txt hunk 1: matched ignoring the number of blank lines between lines", map[string]string{"list.txt": "x\n\nY\nz\n"})
	// An added line keeps its side of the blank lines.
	space.expect("*** Begin Patch\n*** Update File: gap.txt\n a\n+a2\n \n+b0\n b\n*** End Patch\n", 0, "ignoring the number of blank lines", map[string]string{"gap.txt": "a\na2\n\n\nb0\nb\n"})
	space.expect("*** Begin Patch\n*** Update File: gap.txt\n-a2\n+a3\n b0\n*** End Patch\n", 0, "ignoring the number of blank lines", map[string]string{"gap.txt": "a\na3\n\n\nb0\nb\n"})
	space.expect("*** Begin Patch\n*** Update File: gap.txt\n a\n-a3\n*** Update File: gap.txt\n-b0\n b\n*** End Patch\n", 0, "", map[string]string{"gap.txt": "a\n\n\nb\n"})
	space.expect("*** Begin Patch\n*** Update File: gap.txt\n a\n-\n b\n*** End Patch\n", 1, "blank lines before \"b\": 1 in the patch, 2 in the file", map[string]string{"gap.txt": "a\n\n\nb\n"})
}

// TestParallelCommandsKeepEveryEdit protects edits that a model sends as parallel commands in one step: two commands that change different parts of one file must both survive, which needs the second to read the file only after the first has written it.
func TestParallelCommandsKeepEveryEdit(t *testing.T) {
	lines := make([]string, 40)
	for index := range lines {
		lines[index] = "line " + strings.Repeat("x", index)
	}
	original := strings.Join(lines, "\n") + "\n"
	space := newWorkspace(t, map[string]string{"a.txt": original})
	t.Chdir(space.directory)
	for round := range 20 {
		if err := os.WriteFile(filepath.Join(space.directory, "a.txt"), []byte(original), 0o644); err != nil {
			t.Fatal(err)
		}
		var group sync.WaitGroup
		for _, index := range []int{2, 37} {
			group.Go(func() {
				patch := "a.txt\n<<<<<<< SEARCH\n" + lines[index] + "\n=======\nchanged\n>>>>>>> REPLACE\n"
				var stdout, stderr bytes.Buffer
				if code := Main([]string{patch}, strings.NewReader(""), &stdout, &stderr); code != ExitApplied {
					t.Error(round, code, stderr.String())
				}
			})
		}
		group.Wait()
		if content := space.read("a.txt"); strings.Count(content, "changed\n") != 2 {
			t.Fatal("round", round, "lost an edit:", content)
		}
	}
}

// TestLockCoversProject protects the order of apply_patch commands started from different folders of one project: they can edit the same file, so a command started in a subfolder must hold the lock a command at the project root waits for.
func TestLockCoversProject(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	subfolder := filepath.Join(root, "src")
	for _, folder := range []string{filepath.Join(root, ".git"), subfolder} {
		if err := os.Mkdir(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	release := lockProject(subfolder)
	if release == nil {
		t.Skip("this file system has no locks")
	}
	defer release()
	descriptor, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(descriptor) }()
	if err := unix.Flock(descriptor, unix.LOCK_EX|unix.LOCK_NB); err == nil {
		t.Fatal("a command at the project root could edit while a command in a subfolder holds the lock")
	}
}

// TestPathsStayInsideTheProject protects the project boundary: a ../ path, an absolute path and a path through a symlinked folder that leads out are refused without writing, and --allow-outside lifts the rule.
func TestPathsStayInsideTheProject(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "x"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	space := newWorkspace(t, map[string]string{"inside/a.txt": "one\n"})
	if err := os.Mkdir(filepath.Join(space.directory, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(space.directory, "linked")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(space.directory, "inside"))
	relative, err := filepath.Rel(filepath.Join(space.directory, "inside"), filepath.Join(outside, "x"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{relative, filepath.Join(outside, "x"), "../linked/x"} {
		patch := "*** Begin Patch\n*** Update File: " + path + "\n-one\n+two\n*** End Patch\n"
		if code, _, stderr := space.run(patch); code != ExitUsage || !strings.Contains(stderr, "is outside the project") {
			t.Fatalf("%s: exit %d: %s", path, code, stderr)
		}
	}
	if code, _, _ := space.run("*** Begin Patch\n*** Update File: ../inside/a.txt\n-one\n+two\n*** End Patch\n"); code != ExitApplied || space.read("inside/a.txt") != "two\n" {
		t.Fatal("a ../ path that stays inside the project must apply")
	}
	if code, _, stderr := space.run("*** Begin Patch\n*** Update File: ../linked/x\n-one\n+two\n*** End Patch\n", "--allow-outside"); code != ExitApplied {
		t.Fatalf("--allow-outside must allow the edit: %s", stderr)
	}
	if content, _ := os.ReadFile(filepath.Join(outside, "x")); string(content) != "two\n" {
		t.Fatalf("%q", content)
	}
}

// TestPastedLineNumberGutterStripping verifies that apply_patch strips pasted cat -n / nl -ba line-number gutters when every old line has consecutive numbers matching the file at those lines (in both SEARCH/REPLACE blocks and envelope hunks) and prints a note, while leaving files whose lines genuinely start with numbers untouched.
func TestPastedLineNumberGutterStripping(t *testing.T) {
	source := "alpha\nbeta\ngamma\ndelta\n"

	// SEARCH/REPLACE block with cat -n gutter on both SEARCH and REPLACE.
	space := newWorkspace(t, map[string]string{"demo.txt": source})
	searchPatch := "demo.txt\n<<<<<<< SEARCH\n     2\tbeta\n     3\tgamma\n=======\n     2\tBETA\n     3\tgamma\n>>>>>>> REPLACE\n"
	code, stdout, stderr := space.run(searchPatch)
	if code != ExitApplied || space.read("demo.txt") != "alpha\nBETA\ngamma\ndelta\n" || !strings.Contains(stdout, "stripped pasted line-number gutter") {
		t.Fatalf("SEARCH gutter failed: code=%d stdout=%q stderr=%q content=%q", code, stdout, stderr, space.read("demo.txt"))
	}

	// Envelope hunk with cat -n gutter on context/removed lines and clean added line.
	space = newWorkspace(t, map[string]string{"demo.txt": source})
	envelopePatch := "*** Begin Patch\n*** Update File: demo.txt\n@@\n      2\tbeta\n-     3\tgamma\n+GAMMA\n      4\tdelta\n*** End Patch\n"
	code, stdout, stderr = space.run(envelopePatch)
	if code != ExitApplied || space.read("demo.txt") != "alpha\nbeta\nGAMMA\ndelta\n" || !strings.Contains(stdout, "stripped pasted line-number gutter") {
		t.Fatalf("envelope gutter failed: code=%d stdout=%q stderr=%q content=%q", code, stdout, stderr, space.read("demo.txt"))
	}

	// Wrong line numbers must NOT trigger gutter stripping.
	space = newWorkspace(t, map[string]string{"demo.txt": source})
	wrongNumbers := "demo.txt\n<<<<<<< SEARCH\n     1\tbeta\n     2\tgamma\n=======\nBETA\ngamma\n>>>>>>> REPLACE\n"
	if code, _, _ = space.run(wrongNumbers); code != ExitNotFit || space.read("demo.txt") != source {
		t.Fatalf("wrong line numbers must not apply: code=%d content=%q", code, space.read("demo.txt"))
	}

	// A file whose lines genuinely start with numbers is matched verbatim without stripping.
	numbered := "     1\tfirst\n     2\tsecond\n     3\tthird\n"
	space = newWorkspace(t, map[string]string{"numbered.txt": numbered})
	numberedPatch := "numbered.txt\n<<<<<<< SEARCH\n     2\tsecond\n=======\n     2\tSECOND\n>>>>>>> REPLACE\n"
	code, stdout, stderr = space.run(numberedPatch)
	if code != ExitApplied || space.read("numbered.txt") != "     1\tfirst\n     2\tSECOND\n     3\tthird\n" || strings.Contains(stdout, "gutter") {
		t.Fatalf("genuinely numbered file altered by gutter rule: code=%d stdout=%q stderr=%q content=%q", code, stdout, stderr, space.read("numbered.txt"))
	}
}
