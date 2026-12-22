package snapshot

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
)

// gitIn runs a Git command in the project with a fixed identity, so the test does not depend on the user's Git settings.
func gitIn(t *testing.T, folder string, arguments ...string) {
	t.Helper()
	command := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, arguments...)...)
	command.Dir = folder
	command.Env = cleanEnvironment()
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", arguments, err, output)
	}
}

// writeFiles writes each path with its content below folder.
func writeFiles(t *testing.T, folder string, files map[string]string) {
	t.Helper()
	for path, content := range files {
		full := filepath.Join(folder, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// undo restores the before side of every change, the way uio undo does when nothing changed since the run.
func undo(t *testing.T, store *Store, before Snapshot, changes []Change) {
	t.Helper()
	var remove, write []string
	modes := map[string]fs.FileMode{}
	for _, change := range changes {
		if change.BeforeMode == "" {
			remove = append(remove, change.Path)
		} else {
			write = append(write, change.Path)
			if change.BeforePerm != 0 {
				modes[change.Path] = change.BeforePerm
			}
		}
	}
	if err := store.Restore(context.Background(), before.Tree, remove, write, modes, &before.Metadata, changes, true, nil); err != nil {
		t.Fatal(err)
	}
}

// TestSnapshotRoundTrip covers what undo relies on in a seeded Git project: the changes between two snapshots, the check that files still hold what the run left, and putting the earlier files back, including an executable bit, a symbolic link and a new folder.
func TestSnapshotRoundTrip(t *testing.T) {
	if !Available() {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	project := t.TempDir()
	writeFiles(t, project, map[string]string{"keep.txt": "keep\n", "edit.txt": "one\n", "gone.txt": "gone\n", "old/name.txt": "moved\n", ".gitignore": "ignored/\n"})
	gitIn(t, project, "init", "-q")
	gitIn(t, project, "add", "-A")
	gitIn(t, project, "commit", "-qm", "start")
	store, err := Open(ctx, t.TempDir(), project, sandbox.Hidden{})
	if err != nil {
		t.Fatal(err)
	}
	if !store.Git() || store.objects == "" {
		t.Fatal("a SHA-1 Git project must be seeded from its objects", store.objects)
	}
	before, err := store.Take(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if before.Head == "" {
		t.Fatal("the snapshot must record HEAD")
	}
	writeFiles(t, project, map[string]string{"edit.txt": "two\n", "new/deep/file.txt": "new\n", "ignored/cache.bin": "cache"})
	if err := os.Remove(filepath.Join(project, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(project, "old"), filepath.Join(project, "renamed")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(project, "keep.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("edit.txt", filepath.Join(project, "link")); err != nil {
		t.Fatal(err)
	}
	after, err := store.Take(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	changes, err := store.Changes(ctx, before.Tree, after.Tree)
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, change := range changes {
		listed = append(listed, change.Status+" "+change.Path)
	}
	want := []string{"modified edit.txt", "deleted gone.txt", "modified keep.txt", "added link", "added new/deep/file.txt", "deleted old/name.txt", "added renamed/name.txt"}
	if !slices.Equal(listed, want) {
		t.Fatalf("changes = %v, want %v", listed, want)
	}
	if err := store.Keep(ctx, "run1", before.Tree, after.Tree, changes); err != nil {
		t.Fatal(err)
	}
	matches, err := store.Matches(ctx, changes, true)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(matches, false) {
		t.Fatalf("every file must still hold what the run left: %v", matches)
	}
	undo(t, store, before, changes)
	for path, content := range map[string]string{"edit.txt": "one\n", "gone.txt": "gone\n", "old/name.txt": "moved\n"} {
		if got, err := os.ReadFile(filepath.Join(project, path)); err != nil || string(got) != content {
			t.Errorf("%s = %q, %v", path, got, err)
		}
	}
	for _, path := range []string{"new", "renamed", "link"} {
		if _, err := os.Lstat(filepath.Join(project, path)); !os.IsNotExist(err) {
			t.Errorf("%s must be gone: %v", path, err)
		}
	}
	if info, err := os.Stat(filepath.Join(project, "keep.txt")); err != nil || info.Mode()&0o111 != 0 {
		t.Errorf("keep.txt must lose its executable bit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(project, "ignored", "cache.bin")); err != nil {
		t.Error("ignored files are not part of a snapshot, so undo must leave them", err)
	}
	if matches, err = store.Matches(ctx, changes, false); err != nil || slices.Contains(matches, false) {
		t.Fatalf("after undo every file must hold the earlier content: %v %v", matches, err)
	}
	if matches, err = store.Matches(ctx, changes, true); err != nil || slices.Contains(matches, true) {
		t.Fatalf("after undo no file may hold the later content: %v %v", matches, err)
	}
}

// TestKeepCopiesChangedContent makes sure undo does not depend on the project's objects once a run ended: the earlier content of a changed file must be in the store itself, because the project's gc may prune it.
func TestKeepCopiesChangedContent(t *testing.T) {
	if !Available() {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	project := t.TempDir()
	writeFiles(t, project, map[string]string{"file.txt": "committed\n"})
	gitIn(t, project, "init", "-q")
	gitIn(t, project, "add", "-A")
	gitIn(t, project, "commit", "-qm", "start")
	store, err := Open(ctx, t.TempDir(), project, sandbox.Hidden{})
	if err != nil {
		t.Fatal(err)
	}
	before, err := store.Take(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, project, map[string]string{"file.txt": "changed\n"})
	after, err := store.Take(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	changes, err := store.Changes(ctx, before.Tree, after.Tree)
	if err != nil || len(changes) != 1 {
		t.Fatal(changes, err)
	}
	if err = store.Keep(ctx, "run1", before.Tree, after.Tree, changes); err != nil {
		t.Fatal(err)
	}
	if output, err := store.command(ctx, false, nil, "cat-file", "-p", changes[0].BeforeBlob).Output(); err != nil || string(output) != "committed\n" {
		t.Fatalf("the store must hold the committed content itself: %q %v", output, err)
	}
}

// TestFolderWithoutGit covers a plain folder: the default folders and large files stay out of the snapshot, and the large files are reported.
func TestFolderWithoutGit(t *testing.T) {
	if !Available() {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	project := t.TempDir()
	writeFiles(t, project, map[string]string{"main.go": "package main\n", "node_modules/pkg/index.js": "x", "dist/app.js": "x", ".env": "TOKEN=secret", ".env.example": "TOKEN=\n", "config/server.key": "key", "sub/secrets.json": "{}", "big data.bin": strings.Repeat("x", LargeFile+1)})
	store, err := Open(ctx, t.TempDir(), project, sandbox.Hidden{Builtin: true, Patterns: []string{"config/*.key", "secrets.json"}})
	if err != nil {
		t.Fatal(err)
	}
	if store.Git() {
		t.Fatal("a folder without .git is not a Git project")
	}
	snapshot, err := store.Take(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(snapshot.Uncovered, []string{"big data.bin"}) {
		t.Errorf("uncovered = %v", snapshot.Uncovered)
	}
	files, err := store.run(ctx, nil, "ls-tree", "-r", "--name-only", snapshot.Tree)
	if err != nil || files != ".env.example\nmain.go" {
		t.Errorf("snapshot holds %q, %v", files, err)
	}
}

// TestPrune checks that pruning lets go of a dropped run's snapshots and keeps what a kept run needs to be undone.
func TestPrune(t *testing.T) {
	if !Available() {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	project, data := t.TempDir(), t.TempDir()
	store, err := Open(ctx, data, project, sandbox.Hidden{})
	if err != nil {
		t.Fatal(err)
	}
	trees := []string{}
	for _, content := range []string{"one", "two", "three"} {
		writeFiles(t, project, map[string]string{"file.txt": content})
		snapshot, err := store.Take(ctx, "", "")
		if err != nil {
			t.Fatal(err)
		}
		trees = append(trees, snapshot.Tree)
	}
	for index, run := range []string{"dropped", "kept"} {
		changes, err := store.Changes(ctx, trees[index], trees[index+1])
		if err != nil {
			t.Fatal(err)
		}
		if err = store.Keep(ctx, run, trees[index], trees[index+1], changes); err != nil {
			t.Fatal(err)
		}
	}
	stores := Stores(data)
	if len(stores) != 1 {
		t.Fatalf("stores = %d", len(stores))
	}
	repacked, err := stores[0].Prune(ctx, func(context.Context) (map[string]bool, error) { return map[string]bool{"kept": true}, nil }, true)
	if err != nil || !repacked {
		t.Fatal(repacked, err)
	}
	if _, err := store.run(ctx, nil, "cat-file", "-e", trees[0]); err == nil {
		t.Error("the dropped run's first tree must be pruned")
	}
	for _, tree := range trees[1:] {
		if _, err := store.run(ctx, nil, "ls-tree", "-r", tree); err != nil {
			t.Errorf("tree %s of the kept run must stay: %v", tree, err)
		}
	}
}

// TestPruneWithoutRepackKeepsTheStoreBounded covers the automatic cleanup, which only drops the references of runs that are gone: over many runs the store stays below the size at which Keep repacks at the end of a prompt, and the repack of uio cleanup then removes the content of every dropped run.
func TestPruneWithoutRepackKeepsTheStoreBounded(t *testing.T) {
	if !Available() {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	project, data := t.TempDir(), t.TempDir()
	store, err := Open(ctx, data, project, sandbox.Hidden{})
	if err != nil {
		t.Fatal(err)
	}
	var first string
	for index := range 60 {
		run := fmt.Sprintf("run%d", index)
		writeFiles(t, project, map[string]string{"file.txt": fmt.Sprintf("content %d\n", index)})
		before, err := store.Take(ctx, run, "before")
		if err != nil {
			t.Fatal(err)
		}
		writeFiles(t, project, map[string]string{"file.txt": fmt.Sprintf("changed %d\n", index)})
		after, err := store.Take(ctx, run, "after")
		if err != nil {
			t.Fatal(err)
		}
		changes, err := store.Changes(ctx, before.Tree, after.Tree)
		if err != nil || len(changes) != 1 {
			t.Fatal(changes, err)
		}
		if index == 0 {
			first = changes[0].BeforeBlob
		}
		if err = store.Keep(ctx, run, before.Tree, after.Tree, changes); err != nil {
			t.Fatal(err)
		}
		if _, err = store.Prune(ctx, func(context.Context) (map[string]bool, error) { return map[string]bool{run: true}, nil }, false); err != nil {
			t.Fatal(err)
		}
	}
	if store.overcrowded() {
		t.Error("the store must stay below the size at which Keep repacks it")
	}
	// The repack that uio cleanup asks for removes what no kept run needs.
	if _, err := store.Prune(ctx, func(context.Context) (map[string]bool, error) { return map[string]bool{"run59": true}, nil }, true); err != nil {
		t.Fatal(err)
	}
	if store.Crowded() {
		t.Error("uio cleanup must leave the store repacked")
	}
	if _, err := store.run(ctx, nil, "cat-file", "-e", first); err == nil {
		t.Error("the content of the first run must be gone")
	}
}

// TestStoreRefusesOtherObjectFormat protects the SHA-1 pin of the private store: a new store is created with SHA-1 even when Git defaults to another format, and an existing store with another format is refused rather than mixed with stored SHA-1 IDs.
func TestStoreRefusesOtherObjectFormat(t *testing.T) {
	if !Available() {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	project := t.TempDir()
	writeFiles(t, project, map[string]string{"file.txt": "content\n"})
	// The store's Git commands drop GIT_ variables, so the default comes from the user's own Git config.
	home := t.TempDir()
	writeFiles(t, home, map[string]string{".gitconfig": "[init]\n\tdefaultObjectFormat = sha256\n"})
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	store, err := Open(ctx, t.TempDir(), project, sandbox.Hidden{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Take(ctx, "", ""); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(store.Directory(), "config")
	content, err := os.ReadFile(config)
	if err != nil || strings.Contains(string(content), "sha256") {
		t.Fatalf("the store must use SHA-1: %s %v", content, err)
	}
	if err = os.WriteFile(config, append(content, []byte("[extensions]\n\tobjectformat = sha256\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = store.Take(ctx, "", ""); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatal("a store with another object format must be refused", err)
	}
}

// TestCurrentInspection checks the live patch against dirty starting files, tracked secrets and both indexes. No temporary objects or references should survive in the retained store.
func TestCurrentInspection(t *testing.T) {
	if !Available() {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	project := t.TempDir()
	writeFiles(t, project, map[string]string{"a": "committed\n", ".ENV": "old-secret\n", "private/key": "before-secret\n", ".gitignore": "ignored\n"})
	gitIn(t, project, "init", "-q")
	gitIn(t, project, "add", "-A")
	gitIn(t, project, "commit", "-qm", "base")
	writeFiles(t, project, map[string]string{"a": "before\n"})
	store, err := Open(ctx, t.TempDir(), project, sandbox.Hidden{Builtin: true, Patterns: []string{"private"}})
	if err != nil {
		t.Fatal(err)
	}
	before, err := store.Take(ctx, "root", "before")
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, project, map[string]string{"a": "now\n", ".ENV": "new-secret\n", "private/key": "hidden\n", "private/extra": "extra\n", "with space": "added\n", "ignored": "ignored\n"})
	// Compare bytes instead of timestamps because a filesystem can round two writes to the same tick.
	state := func() string {
		t.Helper()
		var state strings.Builder
		for _, index := range []string{store.privateIndex(), filepath.Join(project, ".git", "index")} {
			data, err := os.ReadFile(index)
			if err != nil {
				t.Fatal(err)
			}
			state.Write(data)
		}
		for _, command := range []string{"for-each-ref", "count-objects"} {
			data, err := store.run(ctx, nil, command)
			if err != nil {
				t.Fatal(err)
			}
			state.WriteString(data)
		}
		return state.String()
	}
	original := state()
	changes, patch, err := store.Current(ctx, before.Tree, FormatPatch, nil)
	if err != nil || len(changes) != 2 || !strings.Contains(patch, "-before\n+now") || !strings.Contains(patch, "+added") || strings.Contains(patch, "secret") || strings.Contains(patch, "private") {
		t.Fatal(err, changes, patch)
	}
	if state() != original {
		t.Fatal("inspection changed an index, snapshot reference or retained object store")
	}
}

// TestComposeMatchesTheRunPatch checks that trees composed from a run's own changes render the same patch as the run's snapshots, count its lines, leave the snapshot store untouched and refuse a name that is also a folder.
func TestComposeMatchesTheRunPatch(t *testing.T) {
	if !Available() {
		t.Skip("needs git")
	}
	ctx := context.Background()
	project := t.TempDir()
	writeFiles(t, project, map[string]string{"a": "one\ntwo\n", "gone": "gone\n"})
	gitIn(t, project, "init", "-q")
	gitIn(t, project, "add", "-A")
	gitIn(t, project, "commit", "-qm", "base")
	store, err := Open(ctx, t.TempDir(), project, sandbox.Hidden{})
	if err != nil {
		t.Fatal(err)
	}
	before, err := store.Take(ctx, "run", "before")
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, project, map[string]string{"a": "one\nthree\n", "with space": "added\n"})
	if err = os.Remove(filepath.Join(project, "gone")); err != nil {
		t.Fatal(err)
	}
	after, err := store.Take(ctx, "run", "after")
	if err != nil {
		t.Fatal(err)
	}
	changes, err := store.Changes(ctx, before.Tree, after.Tree)
	if err != nil {
		t.Fatal(err)
	}
	var first, last []Entry
	for _, change := range changes {
		if change.BeforeMode != "" {
			first = append(first, Entry{Path: change.Path, Mode: change.BeforeMode, Blob: change.BeforeBlob})
		}
		if change.AfterMode != "" {
			last = append(last, Entry{Path: change.Path, Mode: change.AfterMode, Blob: change.AfterBlob})
		}
	}
	references, err := store.run(ctx, nil, "for-each-ref")
	if err != nil {
		t.Fatal(err)
	}
	view, err := store.Compose(ctx, first, last)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	composed, err := view.Render(ctx, FormatPatch)
	if err != nil {
		t.Fatal(err)
	}
	original, err := store.Patch(ctx, before.Tree, after.Tree, nil)
	if err != nil || composed != original {
		t.Fatalf("composed patch differs: %v\n%s\n---\n%s", err, composed, original)
	}
	added, removed, err := view.Totals(ctx)
	if err != nil || added != 2 || removed != 2 {
		t.Fatal(added, removed, err)
	}
	names, err := view.Render(ctx, FormatNames)
	if err != nil || names != "a\ngone\nwith space\n" {
		t.Fatalf("%q %v", names, err)
	}
	if now, _ := store.run(ctx, nil, "for-each-ref"); now != references {
		t.Fatal("compose changed the snapshot store's references")
	}
	blob := last[0].Blob
	if _, err = store.Compose(ctx, nil, []Entry{{Path: "x", Mode: "100644", Blob: blob}, {Path: "x/y", Mode: "100644", Blob: blob}}); err == nil {
		t.Fatal("a name that is also a folder must be refused, because Git would keep only one of them")
	}
}
