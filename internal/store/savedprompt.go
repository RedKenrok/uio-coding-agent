package store

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// SavedPrompts is the folder below the data directory that holds the files uio --edit writes the prompt in. It lives there rather than in the shared temporary folder, because a prompt can hold private text.
const SavedPrompts = "prompts"

// ExpireSavedPrompts removes the prompt files older than maxAge, unless dryRun, and returns their paths. A file stays only when its prompt was not sent, and the user was told where it is; after the retention period it counts as abandoned. A file that cannot be removed now is tried again by the next cleanup.
func (store *Store) ExpireSavedPrompts(now time.Time, maxAge time.Duration, dryRun bool) []string {
	expired := []string{}
	if store.directory == "" {
		return expired
	}
	folder := filepath.Join(store.directory, SavedPrompts)
	entries, err := os.ReadDir(folder)
	if err != nil {
		return expired
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || !strings.HasSuffix(entry.Name(), ".md") || now.Sub(info.ModTime()) <= maxAge {
			continue
		}
		path := filepath.Join(folder, entry.Name())
		if dryRun || os.Remove(path) == nil {
			expired = append(expired, path)
		}
	}
	return expired
}
