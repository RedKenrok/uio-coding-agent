package snapshot

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
)

// openProject opens the store of a project, in a data folder of its own.
func openProject(t *testing.T, project string) *Store {
	t.Helper()
	store, err := Open(context.Background(), t.TempDir(), project, sandbox.Hidden{})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// committed makes a Git project whose files are committed.
func committed(t *testing.T, files map[string]string) string {
	t.Helper()
	project := t.TempDir()
	writeFiles(t, project, files)
	gitIn(t, project, "init", "-q")
	gitIn(t, project, "add", "-A")
	gitIn(t, project, "commit", "-qm", "start")
	return project
}

// runChanges takes a snapshot, lets edit change the project and takes the second one, as a run does, and returns the first snapshot and the changes that undo restores.
func runChanges(t *testing.T, store *Store, run string, edit func()) (Snapshot, []Change) {
	t.Helper()
	ctx := context.Background()
	before, err := store.Take(ctx, run, "before")
	if err != nil {
		t.Fatal(err)
	}
	edit()
	after, err := store.Take(ctx, run, "after")
	if err != nil {
		t.Fatal(err)
	}
	changes, _, err := store.PlanChanges(ctx, run, before.Tree, after.Tree)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Keep(ctx, run, before.Tree, after.Tree, changes); err != nil {
		t.Fatal(err)
	}
	return before, changes
}

// names lists the paths of changes.
func names(changes []Change) []string {
	var listed []string
	for _, change := range changes {
		listed = append(listed, change.Path)
	}
	return listed
}

// expectContent checks the content of one project file.
func expectContent(t *testing.T, project, name, want string) {
	t.Helper()
	if content, err := os.ReadFile(filepath.Join(project, name)); err != nil || string(content) != want {
		t.Fatalf("%s holds %q, want %q (%v)", name, content, want, err)
	}
}

// TestRepackWithoutTheProject protects the store of a project that ran many times: a folder that no run changed exists as a tree in the project only, and the store must still be repacked and undone when the project's objects are gone.
func TestRepackWithoutTheProject(t *testing.T) {
	ctx := context.Background()
	project := committed(t, map[string]string{"a.txt": "one\n", "d/b.txt": "two\n"})
	store := openProject(t, project)
	before, changes := runChanges(t, store, "run1", func() { writeFiles(t, project, map[string]string{"a.txt": "changed\n"}) })
	maintenance := &Store{directory: store.directory}
	if err := maintenance.repack(ctx); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(project, ".git")); err != nil {
		t.Fatal(err)
	}
	gitIn(t, project, "init", "-q")
	if _, _, err := store.PlanChanges(ctx, "run1", before.Tree, before.Tree); err != nil {
		t.Fatal(err)
	}
	undo(t, store, before, changes)
	expectContent(t, project, "a.txt", "one\n")
}

// TestOlderStoreIsCompletedOnce protects a store whose snapshots name trees that only the project holds: maintenance reads them from the project once, and after that no longer needs it. Without the project, it reports the problem.
func TestOlderStoreIsCompletedOnce(t *testing.T) {
	ctx := context.Background()
	project := committed(t, map[string]string{"a.txt": "one\n", "d/b.txt": "two\n"})
	data := t.TempDir()
	store, err := Open(ctx, data, project, sandbox.Hidden{})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.Take(ctx, "run1", "before")
	if err != nil {
		t.Fatal(err)
	}
	// Only the references of a clean work tree are left, whose objects the project holds.
	for _, reference := range []string{"refs/uio/latest-meta", "refs/uio/runs/run1/before-meta"} {
		if _, err = store.run(ctx, nil, "update-ref", "-d", reference); err != nil {
			t.Fatal(err)
		}
	}
	objects := filepath.Join(store.directory, "objects")
	if err = os.RemoveAll(objects); err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Join(objects, "pack"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(store.directory, completeMarker)); err != nil {
		t.Fatal(err)
	}
	if err = Stores(data)[0].repack(ctx); err == nil {
		t.Fatal("a repack without the project must fail")
	}
	stores := ProjectStores(ctx, data, []string{store.root})
	if len(stores) != 1 {
		t.Fatal(stores)
	}
	if err = stores[0].repack(ctx); err != nil {
		t.Fatal(err)
	}
	if output, err := store.command(ctx, false, nil, "ls-tree", "-r", snapshot.Tree).Output(); err != nil || !strings.Contains(string(output), "d/b.txt") {
		t.Fatal("the store still needs the project", err)
	}
}

// TestUserEditIsNotLost protects edits that Git's index hides: a change of the same size right after git add, and a change to a file with the skip-worktree or assume-unchanged flag. Undo must bring back the user's version, not the staged one.
func TestUserEditIsNotLost(t *testing.T) {
	for name, hide := range map[string]func(string){
		"same second":      func(string) {},
		"skip-worktree":    func(project string) { gitIn(t, project, "update-index", "--skip-worktree", "v.txt") },
		"assume-unchanged": func(project string) { gitIn(t, project, "update-index", "--assume-unchanged", "v.txt") },
	} {
		t.Run(name, func(t *testing.T) {
			project := committed(t, map[string]string{"v.txt": "0000\n"})
			writeFiles(t, project, map[string]string{"v.txt": "1111\n"})
			gitIn(t, project, "add", "v.txt")
			hide(project)
			writeFiles(t, project, map[string]string{"v.txt": "2222\n"})
			// The file and the index get the same time, as when both were written within one clock tick, and the size stays the same.
			moment := time.Now().Add(-time.Hour)
			for _, path := range []string{"v.txt", ".git/index"} {
				if err := os.Chtimes(filepath.Join(project, path), moment, moment); err != nil {
					t.Fatal(err)
				}
			}
			store := openProject(t, project)
			before, changes := runChanges(t, store, "run1", func() { writeFiles(t, project, map[string]string{"v.txt": "3333\n"}) })
			undo(t, store, before, changes)
			expectContent(t, project, "v.txt", "2222\n")
		})
	}
}

// TestNestedRepositories protects the snapshots of a project that holds other repositories: one without a commit does not stop the snapshot, and each is named as not covered, in a Git project and in a plain folder.
func TestNestedRepositories(t *testing.T) {
	for _, git := range []bool{true, false} {
		t.Run(fmt.Sprintf("git %v", git), func(t *testing.T) {
			project := t.TempDir()
			if git {
				project = committed(t, map[string]string{"a.txt": "one\n"})
			}
			writeFiles(t, project, map[string]string{"a.txt": "one\n", "app/main.go": "package main\n"})
			gitIn(t, filepath.Join(project, "app"), "init", "-q")
			gitIn(t, filepath.Join(project, "app"), "add", "-A")
			gitIn(t, filepath.Join(project, "app"), "commit", "-qm", "start")
			store := openProject(t, project)
			before, changes := runChanges(t, store, "run1", func() {
				writeFiles(t, project, map[string]string{"a.txt": "two\n", "app/main.go": "package other\n", "demo/new.txt": "new\n"})
				gitIn(t, filepath.Join(project, "demo"), "init", "-q")
			})
			if !slices.Equal(names(changes), []string{"a.txt"}) || !slices.Equal(before.Uncovered, []string{"app/"}) {
				t.Fatal(names(changes), before.Uncovered)
			}
			after, err := store.LoadMetadata(context.Background(), "run1", "after")
			if err != nil || !after.IsExcluded("demo/new.txt") || !after.IsExcluded("app/main.go") {
				t.Fatal("the nested repositories are not recorded", err)
			}
			undo(t, store, before, changes)
			expectContent(t, project, "a.txt", "one\n")
		})
	}
}

// TestSubmoduleIsNamed protects the note about a submodule, which the index holds as a link to a commit.
func TestSubmoduleIsNamed(t *testing.T) {
	library := committed(t, map[string]string{"lib.txt": "one\n"})
	project := committed(t, map[string]string{"a.txt": "one\n"})
	gitIn(t, project, "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", library, "lib")
	gitIn(t, project, "commit", "-qm", "submodule")
	store := openProject(t, project)
	for range 2 {
		snapshot, err := store.Take(context.Background(), "", "")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(snapshot.Uncovered, []string{"lib/"}) {
			t.Fatal(snapshot.Uncovered)
		}
	}
}

// TestManyPrivateFiles protects a project whose files all have unusual permissions: names that did not change are not passed to Git, and a change of many modes or a diff of many files does not exceed the length of a command line.
func TestManyPrivateFiles(t *testing.T) {
	ctx := context.Background()
	project := t.TempDir()
	files := map[string]string{"a.txt": "one\n"}
	folder := strings.Repeat("long-folder-name-", 10)
	for index := range 7000 {
		files[fmt.Sprintf("%s/file-%05d.txt", folder, index)] = "x\n"
	}
	writeFiles(t, project, files)
	chmod := func(permission fs.FileMode) {
		for name := range files {
			if err := os.Chmod(filepath.Join(project, name), permission); err != nil {
				t.Fatal(err)
			}
		}
	}
	chmod(0o600)
	gitIn(t, project, "init", "-q")
	store := openProject(t, project)
	if _, changes := runChanges(t, store, "run1", func() { writeFiles(t, project, map[string]string{"a.txt": "two\n"}) }); !slices.Equal(names(changes), []string{"a.txt"}) {
		t.Fatal(len(changes))
	}
	if _, changes := runChanges(t, store, "run2", func() { chmod(0o640) }); len(changes) != len(files) {
		t.Fatal(len(changes))
	}
	before, err := store.Take(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for name := range files {
		files[name] = "y\n"
	}
	writeFiles(t, project, files)
	after, err := store.Take(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 0, len(files))
	for name := range files {
		if name != "a.txt" {
			paths = append(paths, name)
		}
	}
	text, err := store.Render(ctx, before.Tree, after.Tree, paths, FormatNames)
	if err != nil || strings.Count(text, "\n") != len(paths) || strings.Contains(text, "a.txt") {
		t.Fatal(strings.Count(text, "\n"), err)
	}
	if added, removed, err := store.Totals(ctx, before.Tree, after.Tree, paths); err != nil || added != len(paths) || removed != len(paths) {
		t.Fatal(added, removed, err)
	}
}

// TestTrackedFileThatIsIgnored protects a file that Git tracks although a rule ignores it, with attributes that keep the snapshot from starting with a copy of the project's index.
func TestTrackedFileThatIsIgnored(t *testing.T) {
	project := committed(t, map[string]string{".gitignore": "*.gen\n", ".gitattributes": "* -text\n", "a.txt": "one\n"})
	writeFiles(t, project, map[string]string{"x.gen": "one\n", "y.gen": "ignored\n"})
	gitIn(t, project, "add", "-f", "x.gen")
	store := openProject(t, project)
	before, changes := runChanges(t, store, "run1", func() {
		writeFiles(t, project, map[string]string{"a.txt": "two\n", "x.gen": "two\n", "y.gen": "changed\n"})
	})
	if !slices.Equal(names(changes), []string{"a.txt", "x.gen"}) {
		t.Fatal(names(changes))
	}
	undo(t, store, before, changes)
	expectContent(t, project, "x.gen", "one\n")
}

// TestNewFileBesideIgnoredFiles protects a new file in a folder that held only ignored files, while a folder that a rule ignores as a whole stays out.
func TestNewFileBesideIgnoredFiles(t *testing.T) {
	project := committed(t, map[string]string{".gitignore": "*.log\ncache/\n"})
	writeFiles(t, project, map[string]string{"logs/a.log": "log\n", "cache/a.txt": "cache\n"})
	store := openProject(t, project)
	before, changes := runChanges(t, store, "run1", func() {
		writeFiles(t, project, map[string]string{"logs/readme.txt": "new\n", "cache/b.txt": "new\n"})
	})
	if !slices.Equal(names(changes), []string{"logs/readme.txt"}) || !before.Metadata.IsExcluded("cache/b.txt") {
		t.Fatal(names(changes), before.Metadata.Excluded)
	}
}

// TestSplitIndex protects a project with a split index, whose copy Git cannot read, also in a store that already holds such a copy.
func TestSplitIndex(t *testing.T) {
	ctx := context.Background()
	project := committed(t, map[string]string{"a.txt": "one\n"})
	gitIn(t, project, "update-index", "--split-index")
	store := openProject(t, project)
	if _, err := store.Take(ctx, "", ""); err != nil {
		t.Fatal(err)
	}
	broken, err := os.ReadFile(filepath.Join(project, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(store.privateIndex(), broken, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = store.Take(ctx, "", ""); err != nil {
		t.Fatal("an unusable index in the store must be replaced", err)
	}
}

// TestUnreadableFile protects the undo of a project that holds a file the user may not read: the file is left out and recorded, and the other files are covered.
func TestUnreadableFile(t *testing.T) {
	for _, git := range []bool{true, false} {
		t.Run(fmt.Sprintf("git %v", git), func(t *testing.T) {
			project := t.TempDir()
			writeFiles(t, project, map[string]string{"a.txt": "one\n", "secret.bin": "x"})
			if git {
				gitIn(t, project, "init", "-q")
			}
			if err := os.Chmod(filepath.Join(project, "secret.bin"), 0); err != nil {
				t.Fatal(err)
			}
			store := openProject(t, project)
			before, changes := runChanges(t, store, "run1", func() { writeFiles(t, project, map[string]string{"a.txt": "two\n"}) })
			if !slices.Equal(names(changes), []string{"a.txt"}) || !before.Metadata.IsExcluded("secret.bin") {
				t.Fatal(names(changes), before.Metadata.Excluded)
			}
		})
	}
}

// TestDecomposedNameKeepsItsPermission protects a private file whose name stores an accent as a separate character: Git stores the composed name, and undo must still find the recorded permission.
func TestDecomposedNameKeepsItsPermission(t *testing.T) {
	project := t.TempDir()
	path := filepath.Join(project, "cafe\xcc\x81.txt")
	if err := os.WriteFile(path, []byte("private\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := openProject(t, project)
	before, changes := runChanges(t, store, "run1", func() {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	})
	undo(t, store, before, changes)
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal(info, err)
	}
}
