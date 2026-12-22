package snapshot

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
)

// TestRestoreDirectoryPermissions checks that folders a restore recreates get the permissions they had when the snapshot was taken, whatever the umask, in a Git project and in a plain folder. The umask is process-wide, so this test must not run in parallel with others.
func TestRestoreDirectoryPermissions(t *testing.T) {
	if !Available() {
		t.Skip("git is not installed")
	}
	for _, umask := range []int{0o022, 0o077} {
		for _, git := range []bool{true, false} {
			previous := unix.Umask(umask)
			checkDirectoryRestore(t, git)
			unix.Umask(previous)
		}
	}
}

// checkDirectoryRestore removes private and nested folders in a run, undoes the run, and compares every recreated folder's permissions with the ones recorded before the run.
func checkDirectoryRestore(t *testing.T, git bool) {
	t.Helper()
	ctx := context.Background()
	project := t.TempDir()
	writeFiles(t, project, map[string]string{"private/secret.txt": "s\n", "outer/middle/inner/file.txt": "f\n", "shared/one.txt": "1\n", "shared/two.txt": "2\n"})
	if err := os.Chmod(filepath.Join(project, "private/secret.txt"), 0o644); err != nil {
		t.Fatal(err)
	}
	wanted := map[string]fs.FileMode{"private": 0o700, "outer": 0o750, "outer/middle": 0o700, "outer/middle/inner": 0o755, "shared": 0o711}
	for name, mode := range wanted {
		if err := os.Chmod(filepath.Join(project, name), mode); err != nil {
			t.Fatal(err)
		}
	}
	if git {
		gitIn(t, project, "init", "-q")
		gitIn(t, project, "add", "-A")
		gitIn(t, project, "commit", "-qm", "start")
	}
	store, err := Open(ctx, t.TempDir(), project, sandbox.Hidden{})
	if err != nil {
		t.Fatal(err)
	}
	before, err := store.Take(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"private", "outer", "shared"} {
		if err := os.RemoveAll(filepath.Join(project, name)); err != nil {
			t.Fatal(err)
		}
	}
	after, err := store.Take(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	changes, _, err := store.PlanChangesWithMetadata(ctx, before.Tree, after.Tree, &before.Metadata, &after.Metadata)
	if err != nil {
		t.Fatal(err)
	}
	undo(t, store, before, changes)
	for name, mode := range wanted {
		info, err := os.Stat(filepath.Join(project, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode {
			t.Errorf("git %v, umask %#o: %s is %v, want %v", git, unix.Umask(0), name, info.Mode().Perm(), mode)
		}
	}
	if info, err := os.Stat(filepath.Join(project, "private/secret.txt")); err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("git %v: the file in a private folder must keep 0644, got %v (%v)", git, info.Mode().Perm(), err)
	}

	// A restore that stops after its first file leaves the folders it made private.
	for _, name := range []string{"private", "outer", "shared"} {
		if err := os.RemoveAll(filepath.Join(project, name)); err != nil {
			t.Fatal(err)
		}
	}
	stop := errors.New("stopped")
	var write []string
	for _, change := range changes {
		write = append(write, change.Path)
	}
	err = store.Restore(ctx, before.Tree, nil, write, nil, &before.Metadata, nil, true, func() error { return stop })
	if !errors.Is(err, stop) {
		t.Fatalf("the restore must stop at the first file: %v", err)
	}
	err = filepath.WalkDir(project, func(current string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() || current == project || entry.Name() == ".git" {
			if entry != nil && entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return err
		}
		if info, err := entry.Info(); err == nil && info.Mode().Perm()&0o077 != 0 {
			t.Errorf("an interrupted restore left %s as %v", current, info.Mode().Perm())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
