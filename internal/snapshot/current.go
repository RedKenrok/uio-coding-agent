package snapshot

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Current reads the baseline through alternate object directories. A disposable index and object store keep this inspection out of the project's index and the snapshot retention graph. keep, when set, limits the result to the changes it accepts; format names how to render them, or is empty for no text.
func (store *Store) Current(ctx context.Context, before, format string, keep func(Change) bool) ([]Change, string, error) {
	temporary, remove, err := store.disposable(ctx)
	if err != nil {
		return nil, "", err
	}
	defer remove()
	if err = temporary.ensureAttributes(); err != nil {
		return nil, "", err
	}
	metadata, err := temporary.prepareSnapshot(ctx)
	if err != nil {
		return nil, "", err
	}
	left := map[string]bool{}
	for _, name := range slices.Concat(metadata.Large, metadata.credentials) {
		left[name] = true
	}
	if _, err = temporary.run(ctx, nil, "read-tree", before); err != nil {
		return nil, "", err
	}
	// ls-files supplies names only. Filter before asking Git to hash anything, including tracked files that ignore rules cannot hide.
	names, err := temporary.run(ctx, nil, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, "", err
	}
	var omit, visible strings.Builder
	for name := range strings.SplitSeq(names, "\x00") {
		if name == "" || strings.HasSuffix(name, "/") {
			continue
		}
		if store.hidden.Match(name) || left[name] {
			omit.WriteString(name + "\x00")
			continue
		}
		parent, err := store.blockingParent(name)
		if err != nil {
			return nil, "", err
		}
		if parent != "" {
			continue
		}
		info, err := os.Lstat(filepath.Join(store.root, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		if info.Mode().IsRegular() || info.Mode()&fs.ModeSymlink != 0 {
			visible.WriteString(name + "\x00")
		}
	}
	if omit.Len() > 0 {
		if _, err = temporary.run(ctx, strings.NewReader(omit.String()), "update-index", "--force-remove", "-z", "--stdin"); err != nil {
			return nil, "", err
		}
		if before, err = temporary.run(ctx, nil, "write-tree", "--missing-ok"); err != nil {
			return nil, "", err
		}
	}
	if _, err = temporary.run(ctx, nil, "read-tree", "--empty"); err != nil {
		return nil, "", err
	}
	if _, err = temporary.run(ctx, strings.NewReader(visible.String()), "update-index", "--add", "-z", "--stdin"); err != nil {
		return nil, "", err
	}
	after, err := temporary.run(ctx, nil, "write-tree")
	if err != nil {
		return nil, "", err
	}
	changes, err := temporary.Changes(ctx, before, after)
	if err != nil {
		return nil, "", err
	}
	// Rendering only the kept names keeps the text and the list of changes in agreement.
	var paths []string
	if keep != nil {
		kept := changes[:0]
		for _, change := range changes {
			if keep(change) {
				kept = append(kept, change)
				paths = append(paths, change.Path)
			}
		}
		changes = kept
	}
	if format == "" || len(changes) == 0 {
		return changes, "", nil
	}
	text, err := temporary.Render(ctx, before, after, paths, format)
	return changes, text, err
}
