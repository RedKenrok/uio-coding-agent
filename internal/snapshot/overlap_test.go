package snapshot

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
)

// TestRepackKeepsARunningRunsSnapshot protects the first snapshot of a run that has not finished: another run in the same project takes its snapshots and the store repacks before the first run ends. The first run's before tree, and the uncommitted content only it holds, must survive the repack, so the run can still be undone when it finishes.
func TestRepackKeepsARunningRunsSnapshot(t *testing.T) {
	if !Available() {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	project := t.TempDir()
	writeFiles(t, project, map[string]string{"committed.txt": "committed\n"})
	gitIn(t, project, "init", "-q")
	gitIn(t, project, "add", "-A")
	gitIn(t, project, "commit", "-qm", "start")
	// Uncommitted content exists only in the private store once a snapshot holds it.
	writeFiles(t, project, map[string]string{"draft.txt": "only in the snapshot\n"})
	store, err := Open(ctx, t.TempDir(), project, sandbox.Hidden{})
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.Take(ctx, "first", "before")
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, project, map[string]string{"draft.txt": "changed by the second run\n"})
	second, err := store.Take(ctx, "second", "before")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.locked(func() error { return store.repack(ctx) }); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Take(ctx, "second", "after"); err != nil {
		t.Fatal(err)
	}
	if second.Tree == first.Tree {
		t.Fatal("the second run must see other content")
	}
	writeFiles(t, project, map[string]string{"draft.txt": "written by the first run\n"})
	after, err := store.Take(ctx, "first", "after")
	if err != nil {
		t.Fatal(err)
	}
	changes, err := store.Changes(ctx, first.Tree, after.Tree)
	if err != nil {
		t.Fatal("the first run's snapshot is gone:", err)
	}
	if err := store.Keep(ctx, "first", first.Tree, after.Tree, changes); err != nil {
		t.Fatal(err)
	}
	undo(t, store, first, changes)
	if content, err := os.ReadFile(filepath.Join(project, "draft.txt")); err != nil || string(content) != "only in the snapshot\n" {
		t.Fatalf("undo restored %q, %v", content, err)
	}
}
