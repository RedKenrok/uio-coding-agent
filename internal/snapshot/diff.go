package snapshot

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Changes lists the files that differ between two trees. Renames appear as a deleted and an added file, which undo handles the same way.
func (store *Store) Changes(ctx context.Context, before, after string) ([]Change, error) {
	output, err := store.run(ctx, nil, "diff-tree", "-r", "-z", "--no-renames", before, after)
	if err != nil {
		return nil, err
	}
	fields := strings.Split(output, "\x00")
	var changes []Change
	for index := 0; index+1 < len(fields); index += 2 {
		header := strings.Fields(strings.TrimPrefix(fields[index], ":"))
		if len(header) != 5 {
			return nil, fmt.Errorf("unexpected git diff-tree line %q", fields[index])
		}
		change := Change{Path: fields[index+1], BeforeMode: header[0], AfterMode: header[1], BeforeBlob: header[2], AfterBlob: header[3]}
		// A nested repository is recorded by its commit alone, whose files no snapshot holds.
		if change.BeforeMode == "160000" || change.AfterMode == "160000" {
			continue
		}
		change.Status = "modified"
		if strings.Trim(change.BeforeMode, "0") == "" {
			change.Status, change.BeforeMode, change.BeforeBlob = "added", "", ""
		}
		if strings.Trim(change.AfterMode, "0") == "" {
			change.Status, change.AfterMode, change.AfterBlob = "deleted", "", ""
		}
		changes = append(changes, change)
	}
	return changes, nil
}

// PlanChanges returns the changes between two trees annotated with per-path coverage and POSIX permission metadata from both sides of the run. Paths explicitly excluded on either side (ignored, skipped, hidden, or larger than LargeFile) are returned separately and omitted from the restorable list.
func (store *Store) PlanChanges(ctx context.Context, run, before, after string) ([]Change, []string, error) {
	beforeMetadata, err := store.LoadMetadata(ctx, run, "before")
	if err != nil {
		return nil, nil, err
	}
	afterMetadata, err := store.LoadMetadata(ctx, run, "after")
	if err != nil {
		return nil, nil, err
	}
	return store.PlanChangesWithMetadata(ctx, before, after, beforeMetadata, afterMetadata)
}

// PlanChangesWithMetadata annotates tree differences with coverage and permission metadata from both snapshots, adds pure POSIX permission changes that Git's two-bit mode cannot represent, and separates out paths outside coverage on either side.
func (store *Store) PlanChangesWithMetadata(ctx context.Context, before, after string, beforeMetadata, afterMetadata *SnapshotMetadata) ([]Change, []string, error) {
	rawChanges, err := store.Changes(ctx, before, after)
	if err != nil {
		return nil, nil, err
	}
	seen := make(map[string]bool, len(rawChanges))
	var restorable []Change
	var unavailable []string
	for _, change := range rawChanges {
		seen[change.Path] = true
		if beforeMetadata.IsExcluded(change.Path) || afterMetadata.IsExcluded(change.Path) {
			unavailable = append(unavailable, change.Path)
			continue
		}
		change.BeforeCoverage = sideCoverage(change.BeforeMode, beforeMetadata)
		change.AfterCoverage = sideCoverage(change.AfterMode, afterMetadata)
		change.BeforePerm = beforeMetadata.Permission(change.Path, change.BeforeMode)
		change.AfterPerm = afterMetadata.Permission(change.Path, change.AfterMode)
		restorable = append(restorable, change)
	}
	if beforeMetadata != nil && afterMetadata != nil {
		permissionCandidates := permissionChangeCandidates(beforeMetadata, afterMetadata, seen)
		if len(permissionCandidates) > 0 {
			permissionChanges, err := store.permissionOnlyChanges(ctx, before, permissionCandidates, beforeMetadata, afterMetadata)
			if err != nil {
				return nil, nil, err
			}
			restorable = append(restorable, permissionChanges...)
			sort.Slice(restorable, func(left, right int) bool { return restorable[left].Path < restorable[right].Path })
		}
	}
	return restorable, unavailable, nil
}

// sideCoverage classifies one side of a change as captured, absent, or unknown when coverage metadata is missing.
func sideCoverage(gitMode string, metadata *SnapshotMetadata) string {
	if gitMode != "" {
		return CoverageCaptured
	}
	if metadata == nil {
		return CoverageUnknown
	}
	return CoverageAbsent
}

// permissionChangeCandidates returns sorted paths whose recorded non-default POSIX permission differs between snapshots and were not already seen in diff-tree. A path that only one side records counts as different.
func permissionChangeCandidates(beforeMetadata, afterMetadata *SnapshotMetadata, seen map[string]bool) []string {
	var candidates []string
	visited := map[string]bool{}
	for _, modes := range []map[string]uint32{beforeMetadata.Modes, afterMetadata.Modes} {
		for relativePath := range modes {
			if seen[relativePath] || visited[relativePath] || beforeMetadata.Modes[relativePath] == afterMetadata.Modes[relativePath] {
				continue
			}
			visited[relativePath] = true
			if beforeMetadata.IsExcluded(relativePath) || afterMetadata.IsExcluded(relativePath) {
				continue
			}
			candidates = append(candidates, relativePath)
		}
	}
	sort.Strings(candidates)
	return candidates
}

// maximumPathArguments bounds the bytes of file names given to one Git command. macOS limits the arguments and the environment of a program together to 1 MiB.
const maximumPathArguments = 256 << 10

// permissionOnlyChanges inspects paths that did not change in Git's tree to detect POSIX permission changes such as 0600 to 0644.
func (store *Store) permissionOnlyChanges(ctx context.Context, tree string, candidates []string, beforeMetadata, afterMetadata *SnapshotMetadata) ([]Change, error) {
	var listing strings.Builder
	for start, end := 0, 0; start < len(candidates); start = end {
		for size := 0; end < len(candidates) && (end == start || size+len(candidates[end]) < maximumPathArguments); end++ {
			size += len(candidates[end]) + 1
		}
		output, err := store.run(ctx, nil, append([]string{"--literal-pathspecs", "ls-tree", "-r", "-z", tree, "--"}, candidates[start:end]...)...)
		if err != nil {
			return nil, err
		}
		listing.WriteString(output)
	}
	output := listing.String()
	var changes []Change
	for entry := range strings.SplitSeq(output, "\x00") {
		if entry == "" {
			continue
		}
		metaPart, relativePath, found := strings.Cut(entry, "\t")
		if !found {
			continue
		}
		fields := strings.Fields(metaPart)
		if len(fields) != 3 || fields[1] != "blob" || fields[0] == "120000" {
			continue
		}
		gitMode, blob := fields[0], fields[2]
		beforePerm := beforeMetadata.Permission(relativePath, gitMode)
		afterPerm := afterMetadata.Permission(relativePath, gitMode)
		if beforePerm == afterPerm {
			continue
		}
		changes = append(changes, Change{
			Path:           relativePath,
			Status:         "modified",
			BeforeCoverage: CoverageCaptured,
			AfterCoverage:  CoverageCaptured,
			BeforeMode:     gitMode,
			AfterMode:      gitMode,
			BeforeBlob:     blob,
			AfterBlob:      blob,
			BeforePerm:     beforePerm,
			AfterPerm:      afterPerm,
		})
	}
	return changes, nil
}

// Patch returns the unified diff from one tree to another, with paths relative to the project root. Renames appear as a deleted and an added file, as in Changes, so the patch lists the same files.
func (store *Store) Patch(ctx context.Context, before, after string, paths []string) (string, error) {
	return store.Render(ctx, before, after, paths, FormatPatch)
}

// Matches reports, for each change, whether the file on disk holds what one side of the change holds: the after side when undo checks that nothing changed the file since the run, the before side when redo checks that nothing changed it since the undo. It compares raw file bytes and recorded POSIX permissions without applying .gitattributes or clean filters.
func (store *Store) Matches(ctx context.Context, changes []Change, after bool) ([]bool, error) {
	matches := make([]bool, len(changes))
	for index, change := range changes {
		mode, blob, perm := change.BeforeMode, change.BeforeBlob, change.BeforePerm
		if after {
			mode, blob, perm = change.AfterMode, change.AfterBlob, change.AfterPerm
		}
		parent, err := store.blockingParent(change.Path)
		if err != nil {
			return nil, err
		}
		if parent != "" {
			matches[index] = mode == ""
			continue
		}
		fullPath := filepath.Join(store.root, filepath.FromSlash(change.Path))
		info, err := os.Lstat(fullPath)
		switch {
		case mode == "":
			// A folder in the place of a missing file is what a run leaves when it replaced the file with a folder; that folder's own files are separate changes.
			matches[index] = errors.Is(err, fs.ErrNotExist) || err == nil && info.IsDir()
		case err != nil:
		case mode == "120000":
			if target, err := os.Readlink(fullPath); err == nil && info.Mode()&fs.ModeSymlink != 0 {
				matches[index] = blobID([]byte(target)) == blob
			}
		case info.Mode().IsRegular():
			if perm != 0 {
				if info.Mode().Perm() != perm {
					continue
				}
			} else if (mode == "100755") != (info.Mode()&0o111 != 0) {
				continue
			}
			digest, err := rawFileBlobID(fullPath)
			if err != nil {
				continue
			}
			matches[index] = digest == blob
		}
	}
	return matches, nil
}

// rawFileBlobID computes the raw Git blob SHA-1 of a regular file on disk without following symbolic links or applying Git text filters.
func rawFileBlobID(fullPath string) (string, error) {
	descriptor, err := unix.Open(fullPath, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	file := os.NewFile(uintptr(descriptor), fullPath)
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("not a regular file")
	}
	hash := sha1.New()
	_, _ = hash.Write([]byte("blob " + strconv.FormatInt(info.Size(), 10) + "\x00"))
	written, err := io.Copy(hash, file)
	if err != nil {
		return "", err
	}
	if written != info.Size() {
		return "", errors.New("file size changed while hashing")
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
