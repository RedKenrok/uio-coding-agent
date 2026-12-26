package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// gitProject makes the fixture's working directory a Git repository with the given files committed.
func gitProject(t *testing.T, fixture *testFixture, files map[string]string) {
	t.Helper()
	writeProject(t, fixture, files)
	for _, arguments := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-qm", "start"}} {
		gitCommand(t, fixture, arguments...)
	}
}

// gitCommand runs Git in the fixture's project with a fixed identity, and returns its output.
func gitCommand(t *testing.T, fixture *testFixture, arguments ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, arguments...)...)
	command.Dir = fixture.workingDirectory
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", arguments, err, output)
	}
	return strings.TrimSpace(string(output))
}

// writeProject writes files below the fixture's working directory.
func writeProject(t *testing.T, fixture *testFixture, files map[string]string) {
	t.Helper()
	for path, content := range files {
		full := filepath.Join(fixture.workingDirectory, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// expectFiles fails the test unless each path holds its content, or is missing when the content is empty.
func expectFiles(t *testing.T, fixture *testFixture, files map[string]string) {
	t.Helper()
	for path, want := range files {
		content, err := os.ReadFile(filepath.Join(fixture.workingDirectory, path))
		if want == "" {
			if !os.IsNotExist(err) {
				t.Errorf("%s must be missing: %q %v", path, content, err)
			}
			continue
		}
		if err != nil || string(content) != want {
			t.Errorf("%s = %q, %v; want %q", path, content, err, want)
		}
	}
}

// editingCommand changes the project in every way undo must handle: an apply_patch edit, a file created and one deleted by the shell, and a rename.
const editingCommand = "apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: a.txt\n-one\n+two\n*** End Patch\nEOF\necho new > created.txt && rm deleted.txt && mkdir -p moved && mv old.txt moved/new.txt"

// TestRunKilledBeforeItsSecondSnapshot protects files saved after a crash from a snapshot taken during recovery.
func TestRunKilledBeforeItsSecondSnapshot(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n", "deleted.txt": "deleted\n", "old.txt": "old\n"})
	fakeProvider := delegateRecorder(t, editingCommand)
	fakeProvider.configure(fixture, "[tools]\napply_patch = true\n")
	ready := filepath.Join(filepath.Dir(fixture.dataDirectory), "ready-snapshot")
	command := fixture.real("--trust", "edit the files")
	command.Env = append(command.Env, "UIO_TEST_PAUSE=before_after_snapshot", "UIO_TEST_READY="+ready)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, ready)
	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	// The process was killed on purpose, so its exit error is expected.
	_ = command.Wait()
	expectFiles(t, fixture, map[string]string{"a.txt": "two\n", "created.txt": "new\n"})
	writeProject(t, fixture, map[string]string{"personal.txt": "my work\n"})
	for _, arguments := range [][]string{{"undo"}, {"undo", "--force"}} {
		output, _ := fixture.run(11, arguments...)
		if !strings.Contains(output, "snapshot may include other work") {
			t.Fatal(output)
		}
		expectFiles(t, fixture, map[string]string{"personal.txt": "my work\n", "a.txt": "two\n", "created.txt": "new\n"})
	}
}

// TestUndoKilledHalfway ensures previews never finish an interrupted restore or advance the undo stack.
func TestUndoKilledHalfway(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n", "deleted.txt": "deleted\n", "old.txt": "old\n"})
	fakeProvider := delegateRecorder(t, editingCommand)
	fakeProvider.configure(fixture, "[tools]\napply_patch = true\n")
	fixture.runReal(0, "--trust", "edit the files")
	changed := map[string]string{"a.txt": "two\n", "created.txt": "new\n", "deleted.txt": "", "old.txt": "", "moved/new.txt": "old\n"}
	expectFiles(t, fixture, changed)
	ready := filepath.Join(filepath.Dir(fixture.dataDirectory), "ready-restore")
	command := fixture.command("undo")
	command.Env = append(command.Env, "UIO_TEST_PAUSE=before_restore_files", "UIO_TEST_READY="+ready)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, ready)
	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	// The process was killed on purpose, so its exit error is expected.
	_ = command.Wait()
	_, message := fixture.run(11, "redo", "--dry-run")
	if !strings.Contains(message, "interrupted undo") {
		t.Fatal(message)
	}
	fixture.run(0, "undo", "--dry-run")
	expectFiles(t, fixture, changed)
	fixture.run(0, "undo")
	expectFiles(t, fixture, map[string]string{"a.txt": "one\n", "created.txt": ""})
	fixture.run(0, "redo")
	expectFiles(t, fixture, changed)
}

// TestUndoAndRedo runs a prompt that edits, creates, deletes and renames files in a Git project, undoes it, redoes it and undoes it again, and checks that the next prompt tells the model.
func TestUndoAndRedo(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n", "deleted.txt": "deleted\n", "old.txt": "old\n"})
	fakeProvider := delegateRecorder(t, editingCommand)
	fakeProvider.configure(fixture, "[tools]\napply_patch = true\n")
	fixture.runReal(0, "--trust", "edit the files")
	changed := map[string]string{"a.txt": "two\n", "created.txt": "new\n", "deleted.txt": "", "old.txt": "", "moved/new.txt": "old\n"}
	original := map[string]string{"a.txt": "one\n", "created.txt": "", "deleted.txt": "deleted\n", "old.txt": "old\n", "moved/new.txt": ""}
	expectFiles(t, fixture, changed)
	status, _ := fixture.run(0, "status")
	if !strings.Contains(status, "Undo: run ") || !strings.Contains(status, ", 5 files\n") {
		t.Error("status must name the run undo restores:", status)
	}
	history, _ := fixture.run(0, "history")
	if !strings.Contains(history, "[files: a.txt modified, created.txt added, deleted.txt deleted, moved/new.txt added, old.txt deleted]") {
		t.Error("history must list the changed files:", history)
	}
	dry, _ := fixture.run(0, "undo", "--dry-run")
	if !strings.Contains(dry, "would be restored a.txt") || !strings.Contains(dry, "would be removed created.txt") || !strings.Contains(dry, "would be recreated deleted.txt") {
		t.Error(dry)
	}
	expectFiles(t, fixture, changed)
	output, _ := fixture.run(0, "undo", "--json")
	var result struct {
		Files []struct{ Path, Action string } `json:"files"`
		Kept  int                             `json:"kept"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil || len(result.Files) != 5 || result.Kept != 0 {
		t.Fatal(output, err)
	}
	expectFiles(t, fixture, original)
	if _, err := os.Stat(filepath.Join(fixture.workingDirectory, "moved")); !os.IsNotExist(err) {
		t.Error("the folder the run created must go with its file", err)
	}
	fixture.run(2, "undo")
	redo, _ := fixture.run(0, "redo")
	if !strings.Contains(redo, "Redid the file changes of run") {
		t.Error(redo)
	}
	expectFiles(t, fixture, changed)
	fixture.run(0, "undo")
	expectFiles(t, fixture, original)
	if gitCommand(t, fixture, "status", "--porcelain") != "" {
		t.Error("after undo the project must match its last commit")
	}
	fakeProvider.mutex.Lock()
	fakeProvider.command = ""
	fakeProvider.mutex.Unlock()
	fixture.runReal(0, "what changed?")
	fakeProvider.mutex.Lock()
	last := string(fakeProvider.requests[len(fakeProvider.requests)-1])
	fakeProvider.mutex.Unlock()
	for _, want := range []string{"The user undid the file changes of an earlier run: a.txt restored", "The user redid the file changes"} {
		if !strings.Contains(last, want) {
			t.Error("the next prompt must tell the model:", want)
		}
	}
	fixture.runReal(0, "and now?")
	fakeProvider.mutex.Lock()
	last = string(fakeProvider.requests[len(fakeProvider.requests)-1])
	fakeProvider.mutex.Unlock()
	if strings.Count(last, "The user undid the file changes") != 2 {
		t.Error("the note must be told once, in the message after the undo, so the history holds each note once")
	}
}

// TestDiff checks that uio diff prints the run's changes as a patch that git can apply, and shows an undone run only when --run names it.
func TestDiff(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n", "deleted.txt": "deleted\n", "old.txt": "old\n"})
	fakeProvider := delegateRecorder(t, editingCommand)
	fakeProvider.configure(fixture, "[tools]\napply_patch = true\n")
	fixture.runReal(0, "--trust", "edit the files")
	patch, _ := fixture.run(0, "diff")
	for _, want := range []string{"diff --git a/a.txt b/a.txt", "-one\n+two\n", "new file mode 100644", "+++ b/moved/new.txt", "deleted file mode 100644"} {
		if !strings.Contains(patch, want) {
			t.Errorf("the patch must contain %q:\n%s", want, patch)
		}
	}
	// Applying the patch in reverse must give back the files before the run, which shows it is complete and well formed.
	reverse := exec.Command("git", "apply", "-R", "-")
	reverse.Dir = fixture.workingDirectory
	reverse.Stdin = strings.NewReader(patch)
	if output, err := reverse.CombinedOutput(); err != nil {
		t.Fatalf("git apply -R: %v: %s", err, output)
	}
	expectFiles(t, fixture, map[string]string{"a.txt": "one\n", "created.txt": "", "deleted.txt": "deleted\n", "old.txt": "old\n", "moved/new.txt": ""})
	output, _ := fixture.run(0, "diff", "--json")
	var result struct {
		RunID  string                          `json:"run_id"`
		Undone bool                            `json:"undone"`
		Files  []struct{ Path, Status string } `json:"files"`
		Patch  string                          `json:"patch"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil || result.Undone || len(result.Files) != 5 || result.Patch != patch {
		t.Fatal(output, err)
	}
	fixture.run(0, "undo", "--force")
	fixture.run(2, "diff")
	undone, stderr := fixture.run(0, "diff", "--run", result.RunID[:8])
	if undone != patch || !strings.Contains(stderr, "is undone") {
		t.Errorf("an undone run named by --run must show its patch with a note on stderr: %q", stderr)
	}
}

// TestUndoKeepsLaterChanges protects work that undo did not make: a file changed after the run is kept unless --force is given.
func TestUndoKeepsLaterChanges(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n"})
	fakeProvider := delegateRecorder(t, "echo two > a.txt")
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "edit")
	writeProject(t, fixture, map[string]string{"a.txt": "mine\n"})
	output, stderr := fixture.run(11, "undo")
	if !strings.Contains(output, "kept a.txt: changed after the run") || !strings.Contains(stderr, "--force") {
		t.Fatal(output, stderr)
	}
	expectFiles(t, fixture, map[string]string{"a.txt": "mine\n"})
	fixture.run(0, "undo", "--force")
	expectFiles(t, fixture, map[string]string{"a.txt": "one\n"})
}

// TestUndoListsCommits checks that undo restores the files of a run that committed, lists its commit and prints the reset command, but leaves the branch where it is.
func TestUndoListsCommits(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n"})
	before := gitCommand(t, fixture, "rev-parse", "HEAD")
	fakeProvider := delegateRecorder(t, "echo two > a.txt && git add a.txt && git -c user.name=agent -c user.email=agent@example.com -c commit.gpgsign=false commit -qm 'agent commit'")
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "edit and commit")
	after := gitCommand(t, fixture, "rev-parse", "HEAD")
	if after == before {
		t.Fatal("the run must have committed", toolOutput(fixture))
	}
	output, _ := fixture.run(0, "undo")
	if !strings.Contains(output, "agent commit") || !strings.Contains(output, "git reset --soft "+before[:12]) {
		t.Error(output)
	}
	expectFiles(t, fixture, map[string]string{"a.txt": "one\n"})
	if gitCommand(t, fixture, "rev-parse", "HEAD") != after {
		t.Error("undo must not move the branch")
	}
}

// TestUndoAfterCrash checks that a run whose process was killed still gets its second snapshot, from the recovery that the next command on the conversation runs, so its changes can be undone.
func TestUndoAfterCrash(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n"})
	fakeProvider := delegateRecorder(t, "echo two > a.txt && sleep 60")
	fakeProvider.configure(fixture, "")
	command := fixture.real("--trust", "edit and wait")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waitUntilFor(t, 20*time.Second, func() bool {
		content, _ := os.ReadFile(filepath.Join(fixture.workingDirectory, "a.txt"))
		return string(content) == "two\n"
	})
	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	// The process was killed on purpose, so its exit error is expected.
	_ = command.Wait()
	_, message := fixture.run(11, "undo")
	var run string
	if err := fixture.database().QueryRow(`SELECT run_id FROM file_changes`).Scan(&run); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(message, "--run "+run+" --force") {
		t.Fatal(message)
	}
	output, _ := fixture.run(0, "undo", "--run", run, "--force")
	if !strings.Contains(output, "restored a.txt") {
		t.Error(output)
	}
	expectFiles(t, fixture, map[string]string{"a.txt": "one\n"})
}

// TestPurgePrunesSnapshots checks that a purge removes the content only the purged conversation's snapshots held, so it does not stay on disk until a cleanup, and keeps the snapshots of a conversation that remains in the same project.
func TestPurgePrunesSnapshots(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n"})
	fakeProvider := delegateRecorder(t, "echo two >> a.txt")
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "--name", "purged", "first")
	fixture.runReal(0, "--name", "kept", "second")
	stores, err := filepath.Glob(filepath.Join(fixture.dataDirectory, "sandbox", "*", "snapshots"))
	if err != nil || len(stores) != 1 {
		t.Fatal(stores, err)
	}
	git := func(input string, arguments ...string) (string, error) {
		command := exec.Command("git", append([]string{"--git-dir=" + stores[0]}, arguments...)...)
		command.Stdin = strings.NewReader(input)
		output, err := command.Output()
		return string(output), err
	}
	references := func() int {
		output, err := git("", "for-each-ref", "--format=%(refname)", "refs/uio/runs/")
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(output, "\n")
	}
	// Only the purged run's first snapshot holds the committed content, which the store copied from the project.
	original, err := git("one\n", "hash-object", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	original = strings.TrimSpace(original)
	if _, err = git("", "cat-file", "-e", original); err != nil || references() != 8 {
		t.Fatalf("two runs must hold two snapshots and two metadata refs each and the committed content: %d references, %v", references(), err)
	}
	fixture.run(0, "delete", "--purge", "purged")
	if count := references(); count != 4 {
		t.Errorf("the purge must keep only the remaining run's snapshots and metadata refs, got %d references", count)
	}
	if _, err = git("", "cat-file", "-e", original); err == nil {
		t.Error("the purged run's content must leave the snapshot store")
	}
	dry, _ := fixture.run(0, "cleanup", "--dry-run")
	if !strings.Contains(dry, "File snapshots for undo: ") {
		t.Error(dry)
	}
	fixture.run(0, "undo", "-c", "kept")
	expectFiles(t, fixture, map[string]string{"a.txt": "one\ntwo\n"})
}

// TestUndoWithoutGitProject covers a folder that is not a Git repository: the snapshots cover it all the same.
func TestUndoWithoutGitProject(t *testing.T) {
	fixture := setup(t)
	writeProject(t, fixture, map[string]string{"a.txt": "one\n", "deleted.txt": "deleted\n", "old.txt": "old\n"})
	fakeProvider := delegateRecorder(t, editingCommand)
	fakeProvider.configure(fixture, "[tools]\napply_patch = true\n")
	fixture.runReal(0, "--trust", "edit the files")
	fixture.run(0, "undo")
	expectFiles(t, fixture, map[string]string{"a.txt": "one\n", "created.txt": "", "deleted.txt": "deleted\n", "old.txt": "old\n", "moved/new.txt": ""})
}

// TestUndoWithoutGitBinary checks that runs work without Git, the first prompt says undo needs it, and undo says so too.
func TestUndoWithoutGitBinary(t *testing.T) {
	fixture := setup(t)
	writeProject(t, fixture, map[string]string{"a.txt": "one\n"})
	tools := filepath.Join(filepath.Dir(fixture.dataDirectory), "bin")
	if err := os.Mkdir(tools, 0o755); err != nil {
		t.Fatal(err)
	}
	// A PATH with every usual command except git, so the run's shell and the sandbox still work.
	for _, folder := range strings.Split(systemPath(), string(os.PathListSeparator)) {
		entries, _ := os.ReadDir(folder)
		for _, entry := range entries {
			if entry.Name() != "git" {
				_ = os.Symlink(filepath.Join(folder, entry.Name()), filepath.Join(tools, entry.Name()))
			}
		}
	}
	fakeProvider := delegateRecorder(t, "echo two > a.txt")
	fakeProvider.configure(fixture, fmt.Sprintf("[sandbox]\nread_paths = [%q]\n", tools))
	path := []string{"PATH=" + tools}
	_, stderr := fixture.runRealEnvironment(0, path, "--trust", "edit")
	if !strings.Contains(stderr, "git is not installed") {
		t.Error(stderr)
	}
	expectFiles(t, fixture, map[string]string{"a.txt": "two\n"})
	command := fixture.command("undo")
	command.Env = append(command.Env, path...)
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "undo needs Git") {
		t.Errorf("%s %v", output, err)
	}
}

// TestSelectiveUndoGroups reopens the database after every transition and checks both the next patch and each direction's next group.
func TestSelectiveUndoGroups(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"docs/a": "first\n", "docs/b": "old\n", "docs-extra": "unchanged\n"})
	delegateRecorder(t, "echo second > docs/a; rm docs/b; echo edited > docs-extra; echo new > './-new'").configure(fixture, "")
	fixture.runReal(0, "--trust", "edit")
	var run string
	if err := fixture.database().QueryRow(`SELECT run_id FROM file_changes`).Scan(&run); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]string{{"--"}, {"--", ""}, {"docs"}, {"--", "/docs"}, {"--", "../docs"}, {"--", "docs/*"}, {"--", "docs/a", "missing"}} {
		fixture.run(2, append([]string{"undo"}, bad...)...)
	}
	check := func(state, applied, redo string) {
		t.Helper()
		for _, command := range []string{"diff", "undo", "redo"} {
			want := applied
			arguments := []string{command, "--json"}
			if command != "diff" {
				arguments = append(arguments, "--dry-run")
			}
			if command == "redo" {
				want = redo
			}
			if want == "" {
				fixture.run(2, arguments...)
				continue
			}
			output, _ := fixture.run(0, arguments...)
			var result struct {
				State, Patch string
				Run          string `json:"run_id"`
				Files        []struct{ Path string }
			}
			if err := json.Unmarshal([]byte(output), &result); err != nil || result.Run != run || result.State != state {
				t.Fatal(output, err)
			}
			var paths []string
			for _, file := range result.Files {
				paths = append(paths, file.Path)
			}
			if strings.Join(paths, ",") != want {
				t.Fatalf("%s: wanted %s, got %s", command, want, output)
			}
			if command == "diff" && strings.Count(result.Patch, "diff --git ") != len(paths) {
				t.Fatal(output)
			}
		}
	}
	check("applied", "-new,docs-extra,docs/a,docs/b", "")
	fixture.run(0, "undo", "--", "docs/", "docs/a", "docs")
	expectFiles(t, fixture, map[string]string{"docs/a": "first\n", "docs/b": "old\n", "docs-extra": "edited\n"})
	check("partial", "-new,docs-extra", "docs/a,docs/b")
	full, _ := fixture.run(0, "diff", "--json", "--run", run)
	if !strings.Contains(full, `"undone":false`) || strings.Count(full, `"state":"undone"`) != 2 || strings.Count(full, "diff --git ") != 4 {
		t.Fatal(full)
	}
	fixture.run(0, "redo", "--", "docs/b")
	expectFiles(t, fixture, map[string]string{"docs/b": ""})
	check("partial", "-new,docs-extra,docs/b", "docs/a")
	fixture.run(0, "undo", "--", "-new")
	check("partial", "docs-extra,docs/b", "-new")
	fixture.run(0, "undo")
	check("undone", "", "docs-extra,docs/b")
	fixture.run(0, "redo")
	check("partial", "docs-extra,docs/b", "-new")
	fixture.run(0, "redo")
	check("partial", "-new,docs-extra,docs/b", "docs/a")
	fixture.run(0, "redo")
	check("applied", "-new,docs-extra,docs/a,docs/b", "")
}

// TestSelectiveDependencies separates later changes to the same file from changes to its siblings.
func TestSelectiveDependencies(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a": "old\n", "b": "before\n"})
	provider := delegateRecorder(t, "echo one > a; echo first > b")
	provider.configure(fixture, "")
	fixture.runReal(0, "--trust", "first")
	var first string
	if err := fixture.database().QueryRow(`SELECT run_id FROM file_changes`).Scan(&first); err != nil {
		t.Fatal(err)
	}
	provider.mutex.Lock()
	provider.command = "echo two > a; echo next > c"
	provider.mutex.Unlock()
	fixture.runReal(0, "second")
	fixture.run(2, "undo", "--", "b")
	fixture.run(11, "undo", "--run", first, "--force", "--", "a")
	fixture.run(0, "undo", "--run", first, "--", "b")
	expectFiles(t, fixture, map[string]string{"a": "two\n", "b": "before\n"})
	fixture.run(0, "undo", "--", "a")
	fixture.run(0, "undo", "--run", first, "--", "a")
	fixture.run(0, "redo", "--run", first, "--", "b")
	expectFiles(t, fixture, map[string]string{"a": "old\n", "b": "first\n", "c": "next\n"})
	fixture.run(0, "redo")
	fixture.run(0, "redo")
	expectFiles(t, fixture, map[string]string{"a": "two\n"})
}
