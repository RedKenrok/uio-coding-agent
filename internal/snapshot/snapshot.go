// Package snapshot keeps the files of a project before and after each run, so that uio undo can put them back. It stores them in a private Git object store per project, written with Git's plumbing commands and a private index, so it never touches the project's own repository.
package snapshot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
)

// ErrNoGit means the git command is missing. uio runs without it, but it needs Git to take snapshots.
var ErrNoGit = errors.New("undo needs Git, and no git command was found; install Git to undo the file changes of a run")

// LargeFile is the size above which a file in a folder without Git is left out of the snapshots. Such a folder has no ignore rules that keep build output and downloads out, and copying them on every run would fill the data folder.
const LargeFile = 10 << 20

// MaximumFiles is the number of files above which a folder without Git gets no snapshots at all. A prompt started in a home folder or at the root of a disk would otherwise copy the whole disk.
const MaximumFiles = 100_000

// MaximumGitFiles is the number of tracked and untracked files above which a Git repository gets no snapshots. Above 100,000 files, taking two snapshots per run adds seconds of overhead on every prompt.
const MaximumGitFiles = 100_000

// TooLargeError says a project holds more files than a snapshot takes.
type TooLargeError struct {
	Root  string
	Git   bool
	Limit int
}

// Error names the folder and the limit.
func (problem *TooLargeError) Error() string {
	limit := problem.Limit
	if limit <= 0 {
		limit = MaximumFiles
	}
	if problem.Git {
		return fmt.Sprintf("%s holds more than %d files, so undo is off for this repository", problem.Root, limit)
	}
	return fmt.Sprintf("%s holds more than %d files outside node_modules and similar folders, so uio takes no snapshots of it; start uio in a project folder or run git init there", problem.Root, limit)
}

// Store is the private snapshot store of one project.
type Store struct {
	// directory is the private Git directory, below uio's data folder.
	directory string
	// root is the project: the Git work tree around the working directory, or the working directory itself outside Git.
	root string
	// git is set when root is a Git work tree, whose HEAD a run records.
	git bool
	// objects is the project's object store, which the private store reads committed content from, or empty when it cannot (outside Git, or a repository with another hash function).
	objects string
	// index is the project's index file, which seeds the private index of a new store.
	index string
	// exclude is the project's info/exclude file, whose rules apply to the project but not to the private store.
	exclude string
	// hidden are the secret files of the sandbox settings. A folder without Git has no ignore rules that keep them out, and copying them into the data folder would spread the secrets.
	hidden sandbox.Hidden
}

// Coverage constants describe how well a snapshot observed a path on one side of a run.
const (
	// CoverageUnknown means the snapshot did not inspect the path (ignored, skipped folder, hidden, unreadable, or larger than LargeFile), or comes from an older record without coverage metadata.
	CoverageUnknown = "unknown"
	// CoverageAbsent means the snapshot inspected the path's parent and confirmed the path did not exist.
	CoverageAbsent = "absent"
	// CoverageCaptured means the snapshot captured the path's raw content and permission bits.
	CoverageCaptured = "captured"
	// MetadataVersion is the version of SnapshotMetadata written into the private snapshot store.
	MetadataVersion = 1
)

// SnapshotMetadata records coverage exclusions, oversized files, and non-default POSIX permission bits alongside a snapshot tree.
type SnapshotMetadata struct {
	Version  int               `json:"version"`
	Excluded []string          `json:"excluded,omitempty"`
	Large    []string          `json:"large,omitempty"`
	Modes    map[string]uint32 `json:"modes,omitempty"`
	// Directories holds the permission bits of folders that hold captured files, for the folders whose bits are not 0755. Git trees keep no folder permissions, and a restore that recreates a private folder must not make it readable to others.
	Directories map[string]uint32 `json:"directories,omitempty"`
	// credentials are the files that were left out because they hold credentials that Git does not track. Excluded names them too, so they are not stored apart.
	credentials []string
}

// defaultDirectoryPermission is the folder permission that Directories leaves out, because most folders have it.
const defaultDirectoryPermission fs.FileMode = 0o755

// DirectoryPermission returns the permission bits a restore gives a folder it recreates. Without metadata nothing is known, so the folder stays private to the user.
func (metadata *SnapshotMetadata) DirectoryPermission(relativePath string) fs.FileMode {
	if metadata == nil {
		return 0o700
	}
	if recorded, ok := metadata.Directories[relativePath]; ok {
		return fs.FileMode(recorded) & fs.ModePerm
	}
	return defaultDirectoryPermission
}

// IsExcluded reports whether path was outside snapshot coverage because it or an ancestor directory was ignored, skipped, hidden, unreadable, or larger than LargeFile.
func (metadata *SnapshotMetadata) IsExcluded(relativePath string) bool {
	if metadata == nil || len(metadata.Excluded) == 0 {
		return false
	}
	for _, entry := range metadata.Excluded {
		if strings.HasSuffix(entry, "/") {
			if strings.HasPrefix(relativePath, entry) || relativePath+"/" == entry {
				return true
			}
		} else if relativePath == entry {
			return true
		}
	}
	return false
}

// Permission returns the recorded POSIX permission bits of a captured regular file, or zero when metadata is absent or the entry is not a regular file.
func (metadata *SnapshotMetadata) Permission(relativePath, gitMode string) fs.FileMode {
	if metadata == nil || gitMode == "" || gitMode == "120000" {
		return 0
	}
	if recorded, ok := metadata.Modes[relativePath]; ok {
		return fs.FileMode(recorded) & fs.ModePerm
	}
	if gitMode == "100755" {
		return 0o755
	}
	return 0o644
}

// Snapshot is the state of a project's files at one moment.
type Snapshot struct {
	// Tree is the ID of the Git tree that holds the files.
	Tree string
	// Head is the commit the project's HEAD named, or empty outside Git or before the first commit.
	Head string
	// Uncovered lists the files left out for their size, relative to the project root.
	Uncovered []string
	// Metadata holds the versioned coverage and permission record captured alongside Tree.
	Metadata SnapshotMetadata
}

// Change is one file that differs between two snapshots.
type Change struct {
	Path string
	// Status is "added", "modified" or "deleted", from the earlier snapshot to the later one.
	Status string
	// BeforeCoverage and AfterCoverage are CoverageCaptured, CoverageAbsent, or CoverageUnknown.
	BeforeCoverage, AfterCoverage string
	// BeforeMode and AfterMode are Git file modes, such as 100644, 100755 or 120000 for a symbolic link; empty when the file is missing on that side.
	BeforeMode, AfterMode string
	// BeforeBlob and AfterBlob are the raw Git blob IDs of the file's content on each side; empty when the file is missing on that side.
	BeforeBlob, AfterBlob string
	// BeforePerm and AfterPerm are the recorded POSIX permission bits of a regular file on each side; zero when absent, symlink, or from an older record without stored permissions.
	BeforePerm, AfterPerm fs.FileMode
}

// Available reports whether the git command exists.
func Available() bool {
	_, err := exec.LookPath("git")
	return err == nil
}

// Root returns the project folder that holds workingDirectory, the folder a snapshot covers.
func Root(workingDirectory string) (string, error) {
	return sandbox.ProjectRoot(workingDirectory)
}

// Open returns the store of the project around workingDirectory, kept in the project's folder below dataDirectory. Nothing is written until the first snapshot. Snapshots of a folder without Git leave out the hidden files.
func Open(ctx context.Context, dataDirectory, workingDirectory string, hidden sandbox.Hidden) (*Store, error) {
	if !Available() {
		return nil, ErrNoGit
	}
	root, err := Root(workingDirectory)
	if err != nil {
		return nil, err
	}
	store := &Store{directory: filepath.Join(sandbox.ProjectFolder(dataDirectory, root), "snapshots"), root: root, hidden: hidden}
	output, err := store.project(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir", "--git-path", "index", "--show-object-format")
	if err != nil {
		// A folder without .git, or one Git cannot read, is snapshotted as a plain folder.
		return store, nil //nolint:nilerr // see above
	}
	fields := strings.Split(strings.TrimSpace(output), "\n")
	if len(fields) != 3 {
		return store, nil
	}
	store.git = true
	store.exclude = filepath.Join(fields[0], "info", "exclude")
	// The private store uses SHA-1, so it can only read a project's objects when the project uses SHA-1 too.
	if fields[2] == "sha1" {
		store.objects, store.index = filepath.Join(fields[0], "objects"), fields[1]
	}
	return store, nil
}

// Directory is the private Git directory of the store.
func (store *Store) Directory() string { return store.directory }

// ProjectRoot is the folder the snapshots cover.
func (store *Store) ProjectRoot() string { return store.root }

// Git reports whether the project is a Git work tree.
func (store *Store) Git() bool { return store.git }

// Take records the project's files and returns the snapshot. With a run, the snapshot is also kept as that run's side ("before" or "after") in the same locked step, so a repack by another run in the project cannot remove it before Keep runs, or when the run's process dies first. Without a run, only the latest snapshot holds it, which suits a comparison that nothing restores from.
func (store *Store) Take(ctx context.Context, run, side string) (Snapshot, error) {
	var snapshot Snapshot
	err := store.locked(func() error {
		created, err := store.create(ctx)
		if err != nil {
			return err
		}
		if err = store.ensureAttributes(); err != nil {
			return err
		}
		seeded := created && store.seed(ctx)
		metadata, err := store.prepareSnapshot(ctx)
		if err != nil {
			return err
		}
		snapshot.Metadata = metadata
		snapshot.Uncovered = metadata.Large
		if _, err = store.run(ctx, nil, "-c", "advice.addEmbeddedRepo=false", "add", "-A", "--", "."); err != nil && seeded {
			// A copied index that Git cannot use here, such as a split index whose shared part stays in the project, is replaced by a full first snapshot.
			if removeErr := os.Remove(store.privateIndex()); removeErr != nil {
				return removeErr
			}
			if metadata, err = store.prepareSnapshot(ctx); err != nil {
				return err
			}
			snapshot.Metadata = metadata
			snapshot.Uncovered = metadata.Large
			_, err = store.run(ctx, nil, "-c", "advice.addEmbeddedRepo=false", "add", "-A", "--", ".")
		}
		if err != nil {
			return err
		}
		// Index entries copied from the project can name content that the project's own gc has since pruned; such a file did not change, so the tree may name it without holding it.
		if snapshot.Tree, err = store.run(ctx, nil, "write-tree", "--missing-ok"); err != nil {
			return err
		}
		metadataBlob, err := store.writeMetadata(ctx, metadata)
		if err != nil {
			return err
		}
		// The latest tree and metadata stay reachable, so pruning keeps the content the private index names.
		updates := "update refs/uio/latest " + snapshot.Tree + "\n" + "update refs/uio/latest-meta " + metadataBlob + "\n"
		if run != "" {
			updates += "update " + runReference(run, side) + " " + snapshot.Tree + "\n"
			updates += "update " + runMetadataReference(run, side) + " " + metadataBlob + "\n"
		}
		_, err = store.run(ctx, strings.NewReader(updates), "update-ref", "--stdin")
		return err
	})
	if err != nil {
		return Snapshot{}, err
	}
	snapshot.Head = store.Head(ctx)
	return snapshot, nil
}

// Head returns the commit the project's HEAD names, or empty outside Git and before the first commit.
func (store *Store) Head(ctx context.Context) string {
	if !store.git {
		return ""
	}
	head, err := store.project(ctx, "rev-parse", "-q", "--verify", "HEAD^{commit}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(head)
}

// Keep holds on to the two snapshots of a run until Prune lets them go, and copies the content of the files the run changed into the store. Committed content is otherwise read from the project, whose own gc could later remove a version that only the snapshot still needs.
func (store *Store) Keep(ctx context.Context, run, before, after string, changes []Change) error {
	return store.locked(func() error {
		updates := fmt.Sprintf("update %s %s\nupdate %s %s\n", runReference(run, "before"), before, runReference(run, "after"), after)
		if _, err := store.run(ctx, strings.NewReader(updates), "update-ref", "--stdin"); err != nil {
			return err
		}
		// Every snapshot adds a pack and loose trees. uio cleanup packs them together, so the end of a prompt does not wait for a repack; only a store far past crowded, of a user who never cleans up, is repacked here so reading it does not keep slowing down.
		if store.overcrowded() {
			if err := store.repack(ctx); err != nil {
				return err
			}
		}
		if store.objects == "" {
			return nil
		}
		var blobs []string
		for _, change := range changes {
			for _, blob := range []string{change.BeforeBlob, change.AfterBlob} {
				if blob != "" {
					blobs = append(blobs, blob)
				}
			}
		}
		return store.copyBlobs(ctx, blobs)
	})
}

// copyBlobs copies the blobs that only the project holds into the store's own objects, as one pack.
func (store *Store) copyBlobs(ctx context.Context, blobs []string) error {
	if len(blobs) == 0 {
		return nil
	}
	// Without the project's objects, the check names exactly the blobs the store lacks.
	output, err := store.command(ctx, false, strings.NewReader(strings.Join(blobs, "\n")+"\n"), "cat-file", "--batch-check=%(objectname)").CombinedOutput()
	if err != nil {
		return fmt.Errorf("git cat-file: %w: %s", err, output)
	}
	var missing []string
	for line := range strings.Lines(string(output)) {
		if name, found := strings.CutSuffix(strings.TrimSpace(line), " missing"); found {
			missing = append(missing, name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	pack, err := store.command(ctx, true, strings.NewReader(strings.Join(missing, "\n")+"\n"), "pack-objects", "--stdout").Output()
	if err != nil {
		return fmt.Errorf("git pack-objects: %w", err)
	}
	if output, err = store.command(ctx, false, bytes.NewReader(pack), "index-pack", "--stdin").CombinedOutput(); err != nil {
		return fmt.Errorf("git index-pack: %w: %s", err, output)
	}
	return nil
}

// LoadMetadata reads the versioned SnapshotMetadata stored for one side of a run, or returns nil when the run predates snapshot metadata.
func (store *Store) LoadMetadata(ctx context.Context, run, side string) (*SnapshotMetadata, error) {
	if run == "" {
		return nil, nil
	}
	reference := runMetadataReference(run, side)
	output, err := store.command(ctx, false, nil, "cat-file", "blob", reference).Output()
	if err != nil {
		// Older runs stored only Git trees without metadata references.
		return nil, nil //nolint:nilerr // missing metadata ref signals a legacy snapshot
	}
	var metadata SnapshotMetadata
	if err := json.Unmarshal(output, &metadata); err != nil {
		return nil, fmt.Errorf("read snapshot metadata for %s/%s: %w", run, side, err)
	}
	return &metadata, nil
}

// writeMetadata stores metadata as a Git blob in the private snapshot store and returns its object ID.
func (store *Store) writeMetadata(ctx context.Context, metadata SnapshotMetadata) (string, error) {
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return "", err
	}
	return store.run(ctx, bytes.NewReader(encoded), "hash-object", "-w", "--stdin")
}

// Commits lists the commits the project gained between two HEADs, newest first, as "abc1234 subject" lines.
func (store *Store) Commits(ctx context.Context, before, after string) ([]string, error) {
	if !store.git || before == after || after == "" {
		return nil, nil
	}
	revisions := after
	if before != "" {
		revisions = before + ".." + after
	}
	output, err := store.project(ctx, "log", "--format=%h %s", revisions, "--")
	if err != nil {
		return nil, fmt.Errorf("git log %s: %w", revisions, err)
	}
	return strings.Split(strings.TrimSpace(output), "\n"), nil
}

// Stores returns the snapshot stores below dataDirectory, one per project. They are opened without a project, which only Prune and Size need.
func Stores(dataDirectory string) []*Store {
	directories, _ := filepath.Glob(filepath.Join(dataDirectory, "sandbox", "*", "snapshots"))
	stores := make([]*Store, 0, len(directories))
	for _, directory := range directories {
		stores = append(stores, &Store{directory: directory})
	}
	return stores
}

// StoreOf returns the snapshot store of the project at root for maintenance, as Stores does, also when the project folder no longer exists.
func StoreOf(dataDirectory, root string) *Store {
	return &Store{directory: filepath.Join(sandbox.ProjectFolder(dataDirectory, root), "snapshots")}
}
