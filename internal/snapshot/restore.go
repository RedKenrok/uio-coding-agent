package snapshot

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// blockingParent stops before a file or link, even when the link points back inside the project.
func (store *Store) blockingParent(name string) (string, error) {
	if !fs.ValidPath(name) || name == "." {
		return "", fmt.Errorf("invalid snapshot path %q", name)
	}
	parent := ""
	for component := range strings.SplitSeq(filepath.Dir(name), "/") {
		parent = filepath.Join(parent, component)
		info, err := os.Lstat(filepath.Join(store.root, parent))
		if errors.Is(err, fs.ErrNotExist) {
			break
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return parent, nil
		}
	}
	return "", nil
}

// CheckLayout refuses a blocked parent unless the same operation removes it first. A directory can become a file only if no unselected contents would be lost.
func (store *Store) CheckLayout(remove, write []string) error {
	removing := map[string]bool{}
	parents := map[string]bool{}
	for _, name := range remove {
		if !fs.ValidPath(name) || name == "." {
			return fmt.Errorf("invalid snapshot path %q", name)
		}
		removing[name] = true
		for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
			parents[parent] = true
		}
	}
	for _, name := range slices.Concat(remove, write) {
		parent, err := store.blockingParent(name)
		if err != nil {
			return err
		}
		if parent != "" {
			if !removing[parent] {
				return fmt.Errorf("%w: cannot restore %q through %q", ErrChanged, name, parent)
			}
			continue
		}
		if removing[name] {
			continue
		}
		full := filepath.Join(store.root, name)
		info, err := os.Lstat(full)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			continue
		}
		err = filepath.WalkDir(full, func(current string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if current == full {
				return nil
			}
			relative, err := filepath.Rel(store.root, current)
			if err != nil {
				return err
			}
			if entry.IsDir() && parents[relative] || !entry.IsDir() && removing[relative] {
				return nil
			}
			return fmt.Errorf("%w: %q would replace unselected %q", ErrChanged, name, relative)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// openParent anchors each write in a directory descriptor. A link swapped in after preflight must not redirect a rename or removal, even within the project. With created set, missing folders are made and their names appended to it.
func openParent(root int, name string, created *[]string) (int, error) {
	return openDirectory(root, filepath.Dir(name), created)
}

// openDirectory opens a folder below root one component at a time without following links. A folder it makes starts as 0700, so a restore that stops halfway never leaves a private folder open to others; widenDirectories gives it its recorded permissions at the end.
func openDirectory(root int, directory string, created *[]string) (int, error) {
	parent := root
	walked := ""
	for component := range strings.SplitSeq(directory, "/") {
		walked = filepath.Join(walked, component)
		flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		next, err := unix.Openat(parent, component, flags, 0)
		if created != nil && errors.Is(err, unix.ENOENT) {
			err = unix.Mkdirat(parent, component, 0o700)
			if err == nil {
				*created = append(*created, walked)
			}
			if err == nil || errors.Is(err, unix.EEXIST) {
				next, err = unix.Openat(parent, component, flags, 0)
			}
		}
		if parent != root {
			_ = unix.Close(parent)
		}
		if err != nil {
			return -1, err
		}
		parent = next
	}
	return parent, nil
}

// removePath only removes empty parent directories. The project root and sibling files must survive.
func removePath(root int, name string) error {
	flags := 0
	for name != "." {
		parent, err := openParent(root, name, nil)
		if err != nil {
			return err
		}
		err = unix.Unlinkat(parent, filepath.Base(name), flags)
		_ = unix.Close(parent)
		if err != nil {
			if flags != 0 || errors.Is(err, unix.ENOENT) {
				return nil
			}
			return err
		}
		name = filepath.Dir(name)
		flags = unix.AT_REMOVEDIR
	}
	return nil
}

// installPath can replace an empty directory left by a file-to-directory change but never recursively removes a directory.
func installPath(root int, staged, name string, created *[]string) error {
	parent, err := openParent(root, name, created)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(parent) }()
	base := filepath.Base(name)
	err = unix.Renameat(root, filepath.Join(staged, name), parent, base)
	if errors.Is(err, unix.EISDIR) || errors.Is(err, unix.ENOTDIR) {
		if err = unix.Unlinkat(parent, base, unix.AT_REMOVEDIR); err == nil {
			err = unix.Renameat(root, filepath.Join(staged, name), parent, base)
		}
	}
	return err
}

// widenDirectories gives the folders a restore made the permissions the goal snapshot recorded. The deepest folders go first, so a parent without search permission for the user cannot block a change below it.
func widenDirectories(root int, created []string, goal *SnapshotMetadata) error {
	slices.SortFunc(created, func(left, right string) int {
		return strings.Count(right, "/") - strings.Count(left, "/")
	})
	for _, name := range created {
		directory, err := openDirectory(root, name, nil)
		if err != nil {
			return fmt.Errorf("restore %q: %w", name, err)
		}
		err = unix.Fchmod(directory, uint32(goal.DirectoryPermission(filepath.ToSlash(name))))
		_ = unix.Close(directory)
		if err != nil {
			return fmt.Errorf("restore %q: %w", name, err)
		}
	}
	return nil
}

// CheckParents also checks files that look absent because a link or file hides their parent directory.
func (store *Store) CheckParents(paths []string) error {
	for _, name := range paths {
		parent, err := store.blockingParent(name)
		if err != nil {
			return err
		}
		if parent != "" && !slices.Contains(paths, parent) {
			return fmt.Errorf("%w: cannot restore %q through %q", ErrChanged, name, parent)
		}
	}
	return nil
}
