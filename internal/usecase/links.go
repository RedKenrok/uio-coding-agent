package usecase

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"

	"github.com/RedKenrok/uio-coding-agent/internal/applypatch"
	"github.com/RedKenrok/uio-coding-agent/internal/bashsession"
)

// makeLinks makes sure uio, and the commands that the settings give to the model, exist as symlinks to the running executable in a directory under dataDirectory, and returns that directory for the front of PATH. Linking uio means the model can always run uio, also when the user's PATH has none, and that subagents always run the same build as their parent.
//
// The directory is named after a digest of the executable's path, so an installed uio and a development build running at the same time never repoint each other's links. Each link is created under a temporary name and renamed into place, so a concurrent run of the same binary sees either the old link or the new one, never a missing one.
//
// Each choice of commands has a directory of its own, because runs with other settings use the links at the same time.
func makeLinks(dataDirectory string, withPatch, withSession bool) (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(executable); err == nil {
		executable = resolved
	}
	digest := sha256.Sum256([]byte(executable))
	directory := filepath.Join(dataDirectory, "bin", hex.EncodeToString(digest[:6]))
	names := []string{"uio"}
	if withPatch {
		names = append(names, applypatch.Names...)
	} else {
		directory += "-uio"
	}
	if withSession {
		names = append(names, bashsession.Name)
		directory += "-session"
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", err
	}
	for _, name := range names {
		path := filepath.Join(directory, name)
		if current, err := os.Readlink(path); err == nil && current == executable {
			continue
		}
		temporary := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
		// A leftover from an interrupted run of the same process ID would make Symlink fail; it holds nothing worth keeping.
		_ = os.Remove(temporary)
		if err := os.Symlink(executable, temporary); err != nil {
			return "", err
		}
		if err := os.Rename(temporary, path); err != nil {
			_ = os.Remove(temporary)
			return "", err
		}
	}
	return directory, nil
}
