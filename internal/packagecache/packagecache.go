// Package packagecache copies the packages that the user already downloaded to the private home of a project, for package managers that cannot read a second cache. Without the copy, a command without network cannot install a package that is on the disk already.
//
// The copy runs as a helper inside the shell sandbox. Commands can write in the private home, so a command could leave a link there that leads elsewhere. Inside the sandbox, following such a link reaches nothing that the command could not change itself.
package packagecache

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

// Command is the hidden uio command that runs the helper, followed by the user's folder, the private folder and the parts of the folder to copy, in that order.
const Command = "__packagecache"

// Main runs the helper and returns the exit code.
func Main(arguments []string, diagnostics io.Writer) int {
	if len(arguments) < 3 {
		_, _ = fmt.Fprintln(diagnostics, "uio "+Command+" is started by uio")
		return 2
	}
	code := 0
	for _, part := range arguments[2:] {
		if err := copyNew(filepath.Join(arguments[0], part), filepath.Join(arguments[1], part)); err != nil {
			_, _ = fmt.Fprintln(diagnostics, "uio "+Command+":", err)
			code = 1
		}
	}
	return code
}

// copyNew copies each file below source that destination does not have, or has in an older version. A newer file in destination is the work of a command and stays. Links are left out, because their target would decide what is copied. A file that cannot be copied does not stop the others, and the first such error is returned.
func copyNew(source, destination string) error {
	var failed error
	skip := func(err error) {
		// The user's package manager can remove a file during the walk.
		if failed == nil && !errors.Is(err, fs.ErrNotExist) {
			failed = err
		}
	}
	err := filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			skip(err)
			return nil
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		if existing, err := os.Lstat(target); err == nil {
			information, err := entry.Info()
			if err != nil || !information.ModTime().After(existing.ModTime()) {
				return nil //nolint:nilerr // a file that is gone again needs no copy
			}
		}
		if err := clone(path, target); err != nil {
			skip(err)
		}
		return nil
	})
	return errors.Join(err, failed)
}

// clone puts a copy of a file in place at once, because a command of another run can read the cache at the same time. The copy shares its blocks with the original, so it takes almost no space, and it keeps the time of the original, by which the next copy recognises it.
func clone(source, target string) error {
	temporary := target + ".uio-" + strconv.Itoa(os.Getpid())
	// An earlier helper with the same process ID can have been stopped before it renamed its file.
	_ = os.Remove(temporary)
	if err := unix.Clonefile(source, temporary, unix.CLONE_NOFOLLOW); err != nil {
		return &fs.PathError{Op: "clone", Path: source, Err: err}
	}
	if err := os.Rename(temporary, target); err != nil {
		_ = os.Remove(temporary)
		return err
	}
	return nil
}
