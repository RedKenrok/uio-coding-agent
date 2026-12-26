package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestUndoAfterABranchSwitch protects the advice after a run that switched branches: undo names the branch the run left, does not list older commits of the other branch, and suggests no reset, which would move the wrong branch.
func TestUndoAfterABranchSwitch(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n"})
	branch := strings.TrimSpace(gitCommand(t, fixture, "symbolic-ref", "--short", "HEAD"))
	gitCommand(t, fixture, "checkout", "-q", "-b", "feature")
	gitCommand(t, fixture, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "--date=2020-01-01T00:00:00Z", "-m", "older commit")
	gitCommand(t, fixture, "checkout", "-q", branch)
	// The run starts at least one second after the older commit, because Git records whole seconds.
	fakeProvider := delegateRecorder(t, "sleep 1.1; git checkout -q feature && echo two > a.txt")
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "switch and edit")
	output, _ := fixture.run(0, "undo")
	if strings.Contains(output, "git reset") || !strings.Contains(output, "switched away from "+branch) {
		t.Fatal(output)
	}
	expectFiles(t, fixture, map[string]string{"a.txt": "one\n"})
}

// TestUndoAfterTheRunMovedItsBranchBack protects the output for a run that made no commits but moved the branch: the reset command stands alone, without an empty list of commits.
func TestUndoAfterTheRunMovedItsBranchBack(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n"})
	gitCommand(t, fixture, "-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "second")
	before := gitCommand(t, fixture, "rev-parse", "HEAD")
	fakeProvider := delegateRecorder(t, "git reset -q --hard HEAD~1 && echo two > a.txt")
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "move back")
	output, _ := fixture.run(0, "undo")
	if strings.Contains(output, "The run made commits") || !strings.Contains(output, "git reset --soft "+before[:12]) {
		t.Fatal(output)
	}
}

// TestNamedUndoDespiteABrokenRun protects the way back when the snapshot of the latest run cannot be completed: undo refuses to pick an older run by itself, and restores one that the user names.
func TestNamedUndoDespiteABrokenRun(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n", "b.txt": "one\n"})
	fakeProvider := delegateRecorder(t, "echo two > a.txt")
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "first")
	fakeProvider.mutex.Lock()
	fakeProvider.command = "echo two > b.txt"
	fakeProvider.mutex.Unlock()
	fixture.runReal(0, "second")
	database := fixture.database()
	var first string
	if err := database.QueryRow(`SELECT run_id FROM file_changes ORDER BY rowid LIMIT 1`).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE file_changes SET after_tree=NULL,finished_at_ms=NULL,changes_json=NULL,before_tree=? WHERE run_id<>?`, strings.Repeat("1", 40), first); err != nil {
		t.Fatal(err)
	}
	if _, message := fixture.run(1, "undo"); !strings.Contains(message, "--run RUN_ID") {
		t.Fatal(message)
	}
	expectFiles(t, fixture, map[string]string{"a.txt": "two\n"})
	fixture.run(0, "undo", "--run", first)
	expectFiles(t, fixture, map[string]string{"a.txt": "one\n", "b.txt": "two\n"})
}

// TestCleanupReportsABrokenSnapshotStore protects the report of a store that cannot be cleaned up: the other work is done, and the command names the store and exits 1.
func TestCleanupReportsABrokenSnapshotStore(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n"})
	fakeProvider := delegateRecorder(t, "echo two > a.txt")
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "edit")
	stores, err := filepath.Glob(filepath.Join(fixture.dataDirectory, "sandbox", "*", "snapshots"))
	if err != nil || len(stores) != 1 {
		t.Fatal(stores, err)
	}
	if err = os.WriteFile(filepath.Join(stores[0], "packed-refs"), []byte("broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	output, message := fixture.run(1, "cleanup")
	if output == "" || !strings.Contains(message, "could not be cleaned up") {
		t.Fatal(output, message)
	}
}

// TestNestedRepositoryIsNamed protects the notes about a repository inside the project: undo and diff say that they do not cover it, also when the run changed nothing else.
func TestNestedRepositoryIsNamed(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n"})
	fakeProvider := delegateRecorder(t, fmt.Sprintf("mkdir -p app && git -C app init -q && echo new > app/main.go && echo two > %s", "a.txt"))
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "edit")
	if _, message := fixture.run(0, "diff"); !strings.Contains(message, "repositories of their own: app/") {
		t.Fatal(message)
	}
	if output, _ := fixture.run(0, "undo"); !strings.Contains(output, "repositories of their own: app/") {
		t.Fatal(output)
	}
	if _, message := fixture.run(2, "undo"); !strings.Contains(message, "repositories inside the project: app/") {
		t.Fatal(message)
	}
}
