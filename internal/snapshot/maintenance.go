package snapshot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// CacheState describes the latest snapshot cache reference of a project store after pruning.
type CacheState struct {
	// Exists reports whether refs/uio/latest still exists in the store.
	Exists bool
	// Dropped reports whether this prune removed refs/uio/latest.
	Dropped bool
	// TakenAt is when refs/uio/latest was last updated, or zero when it does not exist.
	TakenAt time.Time
}

// Prune lets go of the snapshots of the runs that kept does not list, and with repack writes the store again without the content that no kept snapshot needs. It also repacks when many small packs and loose trees have built up, which each snapshot adds. It returns whether it repacked. Without repack it only drops the references, which takes milliseconds; the content then goes with the next repack, which Keep starts once the store is crowded. kept is read while the store's lock is held: a run that started after an earlier read would not be listed, and its first snapshot would be removed.
func (store *Store) Prune(ctx context.Context, kept func(context.Context) (map[string]bool, error), repack bool) (bool, error) {
	repacked, _, err := store.PruneProject(ctx, kept, nil, repack)
	return repacked, err
}

// PruneProject prunes unkept run snapshots like Prune and, when canDropCache is non-nil and returns true under the store lock, also drops refs/uio/latest and refs/uio/latest-meta without taking a replacement snapshot. It returns whether the store was repacked and the resulting cache state.
func (store *Store) PruneProject(ctx context.Context, kept func(context.Context) (map[string]bool, error), canDropCache func(context.Context) (bool, error), repack bool) (bool, CacheState, error) {
	repacked := false
	var cache CacheState
	err := store.locked(func() error {
		if _, err := os.Stat(filepath.Join(store.directory, "HEAD")); err != nil {
			return nil //nolint:nilerr // a store that was never written has nothing to prune
		}
		runs, err := kept(ctx)
		if err != nil {
			return err
		}
		keep := func(run string) bool { return runs[run] }
		output, err := store.run(ctx, nil, "for-each-ref", "--format=%(refname)", "refs/uio/runs/")
		if err != nil {
			return err
		}
		var deletions strings.Builder
		for reference := range strings.Lines(output) {
			reference = strings.TrimSpace(reference)
			run := strings.Split(strings.TrimPrefix(reference, "refs/uio/runs/"), "/")[0]
			if reference != "" && !keep(run) {
				deletions.WriteString("delete " + reference + "\n")
			}
		}
		exists, takenAt := store.cacheTakenAt(ctx)
		droppedCache := false
		if canDropCache != nil && exists {
			drop, dropErr := canDropCache(ctx)
			if dropErr != nil {
				return dropErr
			}
			if drop {
				deletions.WriteString("delete refs/uio/latest\n")
				if store.hasReference(ctx, "refs/uio/latest-meta") {
					deletions.WriteString("delete refs/uio/latest-meta\n")
				}
				droppedCache = true
			}
		}
		if deletions.Len() > 0 {
			if _, err = store.run(ctx, strings.NewReader(deletions.String()), "update-ref", "--stdin"); err != nil {
				return err
			}
		}
		if droppedCache {
			// The private index names blobs reached through refs/uio/latest; remove it before repacking so a future snapshot hashes files cleanly.
			if removeErr := os.Remove(store.privateIndex()); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				return removeErr
			}
		}
		if repack && (deletions.Len() > 0 || store.crowded()) {
			repacked = true
			if err = store.repack(ctx); err != nil {
				return err
			}
		}
		if droppedCache {
			cache = CacheState{Exists: false, Dropped: true}
		} else {
			cache = CacheState{Exists: exists, Dropped: false, TakenAt: takenAt}
		}
		return nil
	})
	return repacked, cache, err
}

// hasReference reports whether reference exists in the private snapshot store.
func (store *Store) hasReference(ctx context.Context, reference string) bool {
	return store.command(ctx, false, nil, "show-ref", "--verify", "--quiet", reference).Run() == nil
}

// cacheTakenAt reports whether refs/uio/latest exists and when it was last written.
func (store *Store) cacheTakenAt(ctx context.Context) (bool, time.Time) {
	if !store.hasReference(ctx, "refs/uio/latest") {
		return false, time.Time{}
	}
	if info, err := os.Stat(filepath.Join(store.directory, "refs", "uio", "latest")); err == nil {
		return true, info.ModTime()
	}
	if info, err := os.Stat(filepath.Join(store.directory, "packed-refs")); err == nil {
		return true, info.ModTime()
	}
	return true, time.Time{}
}

// crowded reports whether enough loose objects or packs have built up that reading the store slows down.
func (store *Store) crowded() bool {
	packs, loose := store.objectFiles()
	return packs > 50 || loose > 128
}

// Crowded reports whether the store has built up enough packs and loose objects for uio cleanup to repack it.
func (store *Store) Crowded() bool { return store.crowded() }

// overcrowded reports a store four times past the pack limit of crowded, or with loose objects in nearly every one of the 256 object folders.
func (store *Store) overcrowded() bool {
	packs, loose := store.objectFiles()
	return packs > 200 || loose > 240
}

// objectFiles counts the store's packs and its folders of loose objects.
func (store *Store) objectFiles() (packs, loose int) {
	packFiles, _ := filepath.Glob(filepath.Join(store.directory, "objects", "pack", "*.pack"))
	looseFolders, _ := filepath.Glob(filepath.Join(store.directory, "objects", "[0-9a-f][0-9a-f]"))
	return len(packFiles), len(looseFolders)
}

// completeMarker is the file that says that the store holds the trees of all its snapshots itself.
const completeMarker = "uio-trees"

// complete reports whether the store holds the trees of all its snapshots itself.
func (store *Store) complete() bool {
	_, err := os.Stat(filepath.Join(store.directory, completeMarker))
	return err == nil
}

// markComplete records that the store holds the trees of all its snapshots itself.
func (store *Store) markComplete() error {
	return os.WriteFile(filepath.Join(store.directory, completeMarker), nil, 0o600)
}

// completeTrees copies the trees that older snapshots read from the project into the store, once, without the content of the files. A repack needs every tree, while it can leave out content.
func (store *Store) completeTrees(ctx context.Context) error {
	if store.complete() {
		return nil
	}
	output, err := store.run(ctx, nil, "for-each-ref", "--format=%(objecttype) %(objectname)", "refs/uio/")
	if err != nil {
		return err
	}
	var trees strings.Builder
	for line := range strings.Lines(output) {
		if tree, found := strings.CutPrefix(strings.TrimSpace(line), "tree "); found {
			trees.WriteString(tree + "\n")
		}
	}
	if trees.Len() > 0 {
		var errorOutput bytes.Buffer
		pack := store.command(ctx, true, strings.NewReader(trees.String()), "pack-objects", "--revs", "--filter=blob:none", "--missing=allow-any", "--stdout", "-q")
		pack.Stderr = &errorOutput
		content, err := pack.Output()
		if err != nil {
			return fmt.Errorf("the project no longer holds the folders that older snapshots name: git pack-objects: %w: %s", err, strings.TrimSpace(errorOutput.String()))
		}
		if output, err := store.command(ctx, false, bytes.NewReader(content), "index-pack", "--stdin").CombinedOutput(); err != nil {
			return fmt.Errorf("git index-pack: %w: %s", err, output)
		}
	}
	return store.markComplete()
}

// repack writes everything the store's references reach into one new pack and removes every other pack and loose object. git gc cannot do this: it walks every file the trees name, and the files read from the project's objects are not in the store, so it would fail on them or copy them all. Leaving those out is safe, because Keep copied every file a run changed. Every tree has to be there, which completeTrees and copyTrees see to.
func (store *Store) repack(ctx context.Context) error {
	if err := store.completeTrees(ctx); err != nil {
		return err
	}
	objects := filepath.Join(store.directory, "objects")
	output, err := store.command(ctx, false, strings.NewReader(""), "pack-objects", "--all", "--revs", "--missing=allow-any", "--delta-base-offset", filepath.Join(objects, "pack", "pack")).Output()
	if err != nil {
		return fmt.Errorf("git pack-objects: %w", err)
	}
	hash := strings.TrimSpace(string(output))
	kept := ""
	if hash != "" {
		kept = "pack-" + hash + "."
	}
	files, _ := filepath.Glob(filepath.Join(objects, "pack", "pack-*"))
	for _, path := range files {
		if kept == "" || !strings.HasPrefix(filepath.Base(path), kept) {
			if err := os.Remove(path); err != nil {
				return err
			}
		}
	}
	loose, _ := filepath.Glob(filepath.Join(objects, "[0-9a-f][0-9a-f]"))
	for _, folder := range loose {
		if err := os.RemoveAll(folder); err != nil {
			return err
		}
	}
	return nil
}

// Size is the number of bytes the store takes on disk.
func (store *Store) Size() int64 {
	var total int64
	_ = filepath.WalkDir(store.directory, func(_ string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			if info, err := entry.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}
