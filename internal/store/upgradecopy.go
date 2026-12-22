package store

import (
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// UpgradeCopyAge is how long the copy of the last database upgrade is kept. The copy is as large as the database, so it should not stay for good, and after a week of use the new version has shown whether the user needs to go back.
const UpgradeCopyAge = 7 * 24 * time.Hour

// unfinishedCopyAge is when a copy that an upgrade was still writing counts as left behind. Only a process that died during an upgrade leaves one, and no upgrade takes this long.
const unfinishedCopyAge = 24 * time.Hour

// upgradeCopyName matches the copy of a finished upgrade, and unfinishedCopyName one an upgrade writes under its own name before it commits.
var (
	upgradeCopyName    = regexp.MustCompile(`^uio\.db\.before-v[0-9]+$`)
	unfinishedCopyName = regexp.MustCompile(`^uio\.db\.before-v[0-9]+\.[0-9]+-[0-9]+$`)
)

// UpgradeCopy is the copy of the database that the last upgrade kept, as cleanup reports it.
type UpgradeCopy struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
	// RemoveAtMS is when cleanup removes the copy; Removed is set when this cleanup did.
	RemoveAtMS int64 `json:"remove_at_ms"`
	Removed    bool  `json:"removed"`
}

// ExpireUpgradeCopies removes the copy of the last upgrade once it is older than UpgradeCopyAge, and copies that an interrupted upgrade left behind, unless dryRun. It returns the copy of the last upgrade, or nil when there is none. A file that cannot be removed now is tried again by the next cleanup.
func (store *Store) ExpireUpgradeCopies(now time.Time, dryRun bool) *UpgradeCopy {
	if store.directory == "" {
		return nil
	}
	entries, err := os.ReadDir(store.directory)
	if err != nil {
		return nil
	}
	var kept *UpgradeCopy
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		path := filepath.Join(store.directory, entry.Name())
		age := now.Sub(info.ModTime())
		switch {
		case unfinishedCopyName.MatchString(entry.Name()):
			if age > unfinishedCopyAge && !dryRun {
				_ = os.Remove(path)
			}
		case upgradeCopyName.MatchString(entry.Name()):
			kept = &UpgradeCopy{Path: path, Bytes: info.Size(), RemoveAtMS: info.ModTime().Add(UpgradeCopyAge).UnixMilli()}
			if age > UpgradeCopyAge {
				kept.Removed = dryRun || os.Remove(path) == nil
			}
		}
	}
	return kept
}
