package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// ErrChanged means a file changed while the restore was being prepared.
var ErrChanged = errors.New("file changed during restore")

// Restore prepares all replacements before removing any files. Staging on the project filesystem lets rename replace a file without first truncating it, even when a write runs out of space. modes supplies target POSIX permissions for regular files; entries omitted or zero use safe legacy permission preservation. goal is the metadata of the snapshot being restored, which gives recreated folders their permissions.
func (store *Store) Restore(ctx context.Context, tree string, remove, write []string, modes map[string]fs.FileMode, goal *SnapshotMetadata, expected []Change, after bool, afterFirst func() error) error {
	return store.locked(func() error {
		root, err := unix.Open(store.root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		defer func() { _ = unix.Close(root) }()
		var directory string
		if len(write) > 0 {
			if err = store.ensureAttributes(); err != nil {
				return err
			}
			directory, err = os.MkdirTemp(store.root, ".uio-restore-")
			if err != nil {
				return err
			}
			defer func() { _ = os.RemoveAll(directory) }()
			if err = store.stage(ctx, tree, directory, write); err != nil {
				return err
			}
			if err = store.applyStagedPermissions(directory, write, modes); err != nil {
				return err
			}
		}
		// The initial plan predates both the project lock and Git checkout. An editor or another conversation may have saved work since then.
		matches, err := store.Matches(ctx, expected, after)
		if err != nil {
			return err
		}
		for index, match := range matches {
			if !match {
				return fmt.Errorf("%w: %s", ErrChanged, expected[index].Path)
			}
		}
		if err = store.CheckLayout(remove, write); err != nil {
			return err
		}
		var created []string
		for index, name := range slices.Concat(remove, write) {
			if index < len(remove) {
				err = removePath(root, name)
			} else {
				err = installPath(root, filepath.Base(directory), name, &created)
			}
			if err != nil {
				return fmt.Errorf("restore %q: %w", name, err)
			}
			if index == 0 && afterFirst != nil {
				if err = afterFirst(); err != nil {
					return err
				}
			}
		}
		return widenDirectories(root, created, goal)
	})
}

// applyStagedPermissions sets exact POSIX permission bits on staged regular files inside the private staging directory before renameat moves them into place.
func (store *Store) applyStagedPermissions(directory string, write []string, modes map[string]fs.FileMode) error {
	for _, name := range write {
		stagedPath := filepath.Join(directory, filepath.FromSlash(name))
		info, err := os.Lstat(stagedPath)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		targetPerm := modes[name]
		if targetPerm == 0 {
			targetPerm = store.legacyRestorePermission(name, info.Mode()&0o111 != 0)
		}
		if err := os.Chmod(stagedPath, targetPerm); err != nil {
			return err
		}
	}
	return nil
}

// legacyRestorePermission preserves stricter current permissions when overwriting an existing file from an older record without stored permissions, and uses 0600 (or 0700 for executables) when recreating a missing file.
func (store *Store) legacyRestorePermission(name string, executable bool) fs.FileMode {
	currentInfo, err := os.Lstat(filepath.Join(store.root, filepath.FromSlash(name)))
	if err == nil && currentInfo.Mode().IsRegular() {
		currentPerm := currentInfo.Mode().Perm()
		if executable {
			return currentPerm | ((currentPerm & 0o444) >> 2)
		}
		return currentPerm &^ 0o111
	}
	if executable {
		return 0o700
	}
	return 0o600
}

// stage uses a separate index so preparing a restore cannot disturb the next snapshot.
func (store *Store) stage(ctx context.Context, tree, directory string, write []string) error {
	index, err := os.MkdirTemp(store.directory, "restore-index-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(index) }()
	environment := []string{"GIT_INDEX_FILE=" + filepath.Join(index, "index")}
	if _, err = store.runWith(ctx, environment, nil, "read-tree", tree); err != nil {
		return err
	}
	paths := strings.Join(write, "\x00") + "\x00"
	_, err = store.runWith(ctx, environment, strings.NewReader(paths), "checkout-index", "--prefix="+directory+"/", "-z", "--stdin")
	return err
}
