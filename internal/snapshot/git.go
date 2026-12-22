package snapshot

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
)

// create makes the store when it does not exist yet and reports whether it did. An existing store must use SHA-1 objects, which every stored snapshot ID and file hash assumes.
func (store *Store) create(ctx context.Context) (bool, error) {
	if _, err := os.Stat(filepath.Join(store.directory, "HEAD")); err == nil {
		return false, store.checkFormat()
	}
	if err := os.MkdirAll(store.directory, 0o700); err != nil {
		return false, err
	}
	// Git's default object format can change in a later version or through init.defaultObjectFormat, so the store names SHA-1 itself.
	if _, err := store.run(ctx, nil, "init", "-q", "--object-format=sha1"); err != nil {
		return false, err
	}
	// One pack per command instead of one file per object keeps a first snapshot of many files fast; gc runs only when uio cleanup prunes the store.
	for _, setting := range [][2]string{{"core.bigFileThreshold", "1"}, {"gc.auto", "0"}, {"core.logAllRefUpdates", "false"}} {
		if _, err := store.run(ctx, nil, "config", setting[0], setting[1]); err != nil {
			return false, err
		}
	}
	return true, nil
}

// checkFormat refuses a store whose objects are not SHA-1. It reads the store's config file instead of asking Git, because it runs before every snapshot. A SHA-1 repository names no object format there, or names sha1.
func (store *Store) checkFormat() error {
	content, err := os.ReadFile(filepath.Join(store.directory, "config"))
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(content)) {
		key, value, found := strings.Cut(line, "=")
		if found && strings.EqualFold(strings.TrimSpace(key), "objectformat") {
			if format := strings.ToLower(strings.TrimSpace(value)); format != "sha1" {
				return fmt.Errorf("the undo snapshots in %s use %s objects instead of SHA-1; remove that folder to start new snapshots", store.directory, format)
			}
		}
	}
	return nil
}

// ensureAttributes writes info/attributes in the private snapshot store with highest Git attribute precedence so Git never applies line-ending conversion, clean/smudge filters, or working-tree encoding to snapshot blobs.
func (store *Store) ensureAttributes() error {
	folder := filepath.Join(store.directory, "info")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return err
	}
	attributesPath := filepath.Join(folder, "attributes")
	const rawAttributes = "* -text -eol -crlf -filter -ident -working-tree-encoding\n"
	if existing, err := os.ReadFile(attributesPath); err == nil && string(existing) == rawAttributes {
		return nil
	}
	return os.WriteFile(attributesPath, []byte(rawAttributes), 0o600)
}

// seed starts the private index of a new store from a copy of the project's index, whose recorded sizes and times let the first snapshot skip every file that has not changed since the user's last git add. It skips seeding when Git attributes or autocrlf could have normalized tracked blobs in the project index.
func (store *Store) seed(ctx context.Context) bool {
	if store.index == "" || store.hasProjectAttributes(ctx) {
		return false
	}
	content, err := os.ReadFile(store.index)
	if err != nil {
		return false
	}
	return os.WriteFile(store.privateIndex(), content, 0o600) == nil
}

// hasProjectAttributes reports whether the project uses .gitattributes, info/attributes, or core.autocrlf that could cause its index blobs to differ from raw bytes on disk.
func (store *Store) hasProjectAttributes(ctx context.Context) bool {
	if !store.git {
		return false
	}
	if value, err := store.project(ctx, "config", "--get", "core.autocrlf"); err == nil {
		trimmed := strings.ToLower(strings.TrimSpace(value))
		if trimmed != "" && trimmed != "false" {
			return true
		}
	}
	if value, err := store.project(ctx, "config", "--get", "core.attributesFile"); err == nil && strings.TrimSpace(value) != "" {
		return true
	}
	if store.exclude != "" {
		if info, err := os.Stat(filepath.Join(filepath.Dir(store.exclude), "attributes")); err == nil && info.Size() > 0 {
			return true
		}
	}
	if output, err := store.project(ctx, "ls-files", "--cached", "--others", "--exclude-standard", "--", ".gitattributes", ":(glob)**/.gitattributes"); err == nil && strings.TrimSpace(output) != "" {
		return true
	}
	return false
}

// prepareSnapshot writes the store's ignore rules, removes oversized files and untracked credentials from the private index before git add runs, and returns the coverage and permission metadata for the snapshot.
func (store *Store) prepareSnapshot(ctx context.Context) (SnapshotMetadata, error) {
	metadata := SnapshotMetadata{Version: MetadataVersion}
	var rules []string
	if store.git {
		if content, err := os.ReadFile(store.exclude); err == nil {
			rules = append(rules, string(content))
		}
		if err := store.writeExclude(rules); err != nil {
			return SnapshotMetadata{}, err
		}
		ignoredOutput, err := store.run(ctx, nil, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
		if err != nil {
			return SnapshotMetadata{}, err
		}
		for entry := range strings.SplitSeq(ignoredOutput, "\x00") {
			if entry != "" {
				metadata.Excluded = append(metadata.Excluded, entry)
			}
		}
		// With -t, "? " marks a file that is not in the private index and another letter one that is.
		candidateOutput, err := store.run(ctx, nil, "ls-files", "-z", "-t", "--cached", "--others", "--exclude-standard")
		if err != nil {
			return SnapshotMetadata{}, err
		}
		var candidates []string
		indexed := map[string]bool{}
		gitLimit := effectiveMaximumGitFiles()
		for line := range strings.SplitSeq(candidateOutput, "\x00") {
			tag, entry, _ := strings.Cut(line, " ")
			if entry != "" && !strings.HasSuffix(entry, "/") {
				candidates = append(candidates, entry)
				if tag != "?" {
					indexed[entry] = true
				}
				if len(candidates) > gitLimit {
					return SnapshotMetadata{}, &TooLargeError{Root: store.root, Git: true, Limit: gitLimit}
				}
			}
		}
		if metadata.credentials = store.untrackedCredentials(candidates); len(metadata.credentials) > 0 {
			candidates = slices.DeleteFunc(candidates, func(name string) bool { return slices.Contains(metadata.credentials, name) })
		}
		metadata.Large, metadata.Modes = store.statCandidates(candidates)
		metadata.Directories = store.statDirectories(candidates)
		omitted := slices.Concat(metadata.Large, metadata.credentials)
		for _, path := range omitted {
			metadata.Excluded = append(metadata.Excluded, path)
			rules = append(rules, "/"+escapePattern(path))
		}
		if len(omitted) > 0 {
			if err := store.writeExclude(rules); err != nil {
				return SnapshotMetadata{}, err
			}
			// Rewriting a large index takes a while, so it only happens for a file that is in it.
			if err := store.removeFromPrivateIndex(ctx, slices.DeleteFunc(omitted, func(name string) bool { return !indexed[name] })); err != nil {
				return SnapshotMetadata{}, err
			}
		}
	} else {
		if err := store.walkProject(&metadata); err != nil {
			return SnapshotMetadata{}, err
		}
		omitted := slices.Concat(metadata.Large, metadata.credentials)
		for _, name := range sandbox.DependencyFolders {
			rules = append(rules, name+"/")
		}
		// A Git project usually ignores its secret files; without Git, these rules keep them from being copied into the data folder.
		rules = append(rules, store.hidden.IgnoreRules()...)
		for _, path := range omitted {
			rules = append(rules, "/"+escapePattern(path))
		}
		if err := store.writeExclude(rules); err != nil {
			return SnapshotMetadata{}, err
		}
		if err := store.removeFromPrivateIndex(ctx, omitted); err != nil {
			return SnapshotMetadata{}, err
		}
	}
	sort.Strings(metadata.Large)
	sort.Strings(metadata.Excluded)
	metadata.Excluded = slices.Compact(metadata.Excluded)
	if len(metadata.Modes) == 0 {
		metadata.Modes = nil
	}
	if len(metadata.Directories) == 0 {
		metadata.Directories = nil
	}
	return metadata, nil
}

// untrackedCredentials returns which of the project's files, named relative to its root, the sandbox hides as credentials that Git does not track. A copy of them does not belong in the snapshot store either.
func (store *Store) untrackedCredentials(names []string) []string {
	if !store.hidden.Builtin {
		return nil
	}
	var candidates []string
	for _, name := range names {
		if sandbox.CredentialName(path.Base(name)) {
			candidates = append(candidates, filepath.Join(store.root, filepath.FromSlash(name)))
		}
	}
	var credentials []string
	for _, file := range sandbox.UntrackedCredentials([]string{store.root}, candidates, nil) {
		if relative, err := filepath.Rel(store.root, file); err == nil {
			credentials = append(credentials, filepath.ToSlash(relative))
		}
	}
	return credentials
}

// writeExclude writes ignore rules into the private snapshot store's info/exclude file.
func (store *Store) writeExclude(rules []string) error {
	folder := filepath.Join(store.directory, "info")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(folder, "exclude"), []byte(strings.Join(rules, "\n")+"\n"), 0o600)
}

// removeFromPrivateIndex drops files that a snapshot leaves out from the private index before git add runs, so a file that grew past LargeFile or that turned out to be a credential does not stay in it.
func (store *Store) removeFromPrivateIndex(ctx context.Context, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	input := strings.Join(paths, "\x00") + "\x00"
	_, err := store.run(ctx, strings.NewReader(input), "update-index", "--force-remove", "-z", "--stdin")
	return err
}

// statCandidates inspects candidate paths in a Git project to find files over LargeFile and regular files with non-default POSIX permission bits.
func (store *Store) statCandidates(candidates []string) ([]string, map[string]uint32) {
	if len(candidates) == 0 {
		return nil, nil
	}
	workers := 1
	if len(candidates) > 500 {
		workers = 8
	}
	type partial struct {
		large []string
		modes map[string]uint32
	}
	results := make([]partial, workers)
	var group sync.WaitGroup
	chunk := (len(candidates) + workers - 1) / workers
	for worker := range workers {
		start := worker * chunk
		if start >= len(candidates) {
			break
		}
		end := min(start+chunk, len(candidates))
		group.Add(1)
		go func(slot int, slice []string) {
			defer group.Done()
			var localLarge []string
			var localModes map[string]uint32
			for _, relativePath := range slice {
				info, err := os.Lstat(filepath.Join(store.root, filepath.FromSlash(relativePath)))
				if err != nil || !info.Mode().IsRegular() {
					continue
				}
				if info.Size() > LargeFile {
					localLarge = append(localLarge, relativePath)
					continue
				}
				perm := info.Mode().Perm()
				if perm != defaultGitPermission(perm) {
					if localModes == nil {
						localModes = map[string]uint32{}
					}
					localModes[relativePath] = uint32(perm)
				}
			}
			results[slot] = partial{large: localLarge, modes: localModes}
		}(worker, candidates[start:end])
	}
	group.Wait()
	var large []string
	var modes map[string]uint32
	for _, result := range results {
		large = append(large, result.large...)
		for relativePath, perm := range result.modes {
			if modes == nil {
				modes = map[string]uint32{}
			}
			modes[relativePath] = perm
		}
	}
	return large, modes
}

// statDirectories records the permission bits of every folder above a candidate file that differ from defaultDirectoryPermission. Only these folders can need recreating, because a restore writes only files the snapshot holds.
func (store *Store) statDirectories(candidates []string) map[string]uint32 {
	visited := map[string]bool{}
	var directories map[string]uint32
	for _, relativePath := range candidates {
		for parent := filepath.Dir(relativePath); parent != "." && !visited[parent]; parent = filepath.Dir(parent) {
			visited[parent] = true
			info, err := os.Lstat(filepath.Join(store.root, filepath.FromSlash(parent)))
			if err != nil || !info.IsDir() || info.Mode().Perm() == defaultDirectoryPermission {
				continue
			}
			if directories == nil {
				directories = map[string]uint32{}
			}
			directories[filepath.ToSlash(parent)] = uint32(info.Mode().Perm())
		}
	}
	return directories
}

// defaultGitPermission returns the default POSIX permission corresponding to Git's 100644 or 100755 mode.
func defaultGitPermission(perm fs.FileMode) fs.FileMode {
	if perm&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

// walkProject walks a folder without Git and records in the metadata the oversized files, the untracked credentials, every excluded path and directory prefix, and the non-default POSIX permissions of files and of folders. It returns a TooLargeError when the folder holds more than MaximumFiles files.
func (store *Store) walkProject(metadata *SnapshotMetadata) error {
	var names []string
	count := 0
	err := filepath.WalkDir(store.root, func(currentPath string, entry fs.DirEntry, err error) error {
		relative, _ := filepath.Rel(store.root, currentPath)
		relativeSlash := filepath.ToSlash(relative)
		if err != nil {
			// A folder the user cannot read is left out, as git add leaves it out.
			if entry != nil && entry.IsDir() && currentPath != store.root {
				metadata.Excluded = append(metadata.Excluded, relativeSlash+"/")
				return filepath.SkipDir
			}
			if currentPath != store.root {
				metadata.Excluded = append(metadata.Excluded, relativeSlash)
			}
			return nil
		}
		if entry.IsDir() {
			if currentPath != store.root && slices.Contains(sandbox.DependencyFolders, entry.Name()) {
				metadata.Excluded = append(metadata.Excluded, relativeSlash+"/")
				return filepath.SkipDir
			}
			if currentPath == store.root {
				return nil
			}
			if info, err := entry.Info(); err == nil && info.Mode().Perm() != defaultDirectoryPermission {
				if metadata.Directories == nil {
					metadata.Directories = map[string]uint32{}
				}
				metadata.Directories[relativeSlash] = uint32(info.Mode().Perm())
			}
			return nil
		}
		if count++; count > MaximumFiles {
			return &TooLargeError{Root: store.root}
		}
		if store.hidden.Match(relativeSlash) {
			metadata.Excluded = append(metadata.Excluded, relativeSlash)
			return nil
		}
		names = append(names, relativeSlash)
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			metadata.Excluded = append(metadata.Excluded, relativeSlash)
			return nil //nolint:nilerr // unreadable entry is recorded as excluded so the walk continues
		}
		if info.Size() > LargeFile {
			metadata.Large = append(metadata.Large, relativeSlash)
			metadata.Excluded = append(metadata.Excluded, relativeSlash)
			return nil
		}
		perm := info.Mode().Perm()
		if perm != defaultGitPermission(perm) {
			if metadata.Modes == nil {
				metadata.Modes = map[string]uint32{}
			}
			metadata.Modes[relativeSlash] = uint32(perm)
		}
		return nil
	})
	metadata.credentials = store.untrackedCredentials(names)
	for _, name := range metadata.credentials {
		metadata.Excluded = append(metadata.Excluded, name)
		delete(metadata.Modes, name)
	}
	return err
}

// escapePattern makes a path match itself in a gitignore rule, where *, ?, [ and \ are special and trailing spaces are dropped.
func escapePattern(path string) string {
	var escaped strings.Builder
	for _, character := range path {
		if strings.ContainsRune("*?[\\ !#", character) {
			escaped.WriteByte('\\')
		}
		escaped.WriteRune(character)
	}
	return escaped.String()
}

// privateIndex is the index file of the store, kept apart from the project's.
func (store *Store) privateIndex() string { return filepath.Join(store.directory, "uio-index") }

// runReference names the reference that keeps one snapshot of a run alive.
func runReference(run, side string) string { return "refs/uio/runs/" + run + "/" + side }

// runMetadataReference names the reference that keeps one snapshot's coverage and permission metadata alive.
func runMetadataReference(run, side string) string {
	return "refs/uio/runs/" + run + "/" + side + "-meta"
}

// locked runs action while holding the store's lock, so a snapshot, a restore and a prune of the same project never use the private index at the same time.
func (store *Store) locked(action func() error) error {
	if err := os.MkdirAll(filepath.Dir(store.directory), 0o700); err != nil {
		return err
	}
	lock, err := os.OpenFile(store.directory+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = unix.Flock(int(lock.Fd()), unix.LOCK_UN) }()
	return action()
}

// run runs a Git command against the store, reading the project's objects too, and returns its output.
func (store *Store) run(ctx context.Context, input io.Reader, arguments ...string) (string, error) {
	return store.runWith(ctx, nil, input, arguments...)
}

// runWith runs a Git command against the store with extra environment variables.
func (store *Store) runWith(ctx context.Context, environment []string, input io.Reader, arguments ...string) (string, error) {
	command := store.command(ctx, true, input, arguments...)
	command.Env = append(command.Env, environment...)
	var errorOutput bytes.Buffer
	command.Stderr = &errorOutput
	output, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", arguments[0], err, strings.TrimSpace(errorOutput.String()))
	}
	return strings.TrimRight(string(output), "\n"), nil
}

// command prepares a Git command against the store. alternates lets it read the project's objects; commands that must see only the store's own objects leave it out.
func (store *Store) command(ctx context.Context, alternates bool, input io.Reader, arguments ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, "git", arguments...)
	command.Dir = store.root
	// Pass core.autocrlf=false and core.safecrlf=false via GIT_CONFIG_COUNT so global Git config cannot normalize snapshot bytes while keeping subcommand argv unchanged.
	command.Env = append(cleanEnvironment(),
		"GIT_DIR="+store.directory,
		"GIT_INDEX_FILE="+store.privateIndex(),
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=core.autocrlf",
		"GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=core.safecrlf",
		"GIT_CONFIG_VALUE_1=false",
	)
	// A store opened for maintenance has no project; its commands only read and write the store itself.
	if store.root == "" {
		command.Dir = store.directory
	} else {
		command.Env = append(command.Env, "GIT_WORK_TREE="+store.root)
	}
	if alternates && store.objects != "" {
		command.Env = append(command.Env, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+store.objects)
	}
	if input != nil {
		command.Stdin = input
	}
	return command
}

// project runs a Git command in the project's own repository.
func (store *Store) project(ctx context.Context, arguments ...string) (string, error) {
	// Commands can change the project, so its configuration cannot be trusted to name programs: Git starts a file system monitor even to list files.
	command := exec.CommandContext(ctx, "git", append([]string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}, arguments...)...)
	command.Dir = store.root
	command.Env = cleanEnvironment()
	output, err := command.Output()
	return string(output), err
}

// cleanEnvironment is uio's environment without Git's own variables. uio started from a Git hook inherits variables such as GIT_DIR, which would point every command at that repository instead.
func cleanEnvironment() []string {
	var environment []string
	for _, variable := range os.Environ() {
		if !strings.HasPrefix(variable, "GIT_") {
			environment = append(environment, variable)
		}
	}
	return append(environment, "GIT_TERMINAL_PROMPT=0")
}

// blobID is the Git ID of content stored as a blob, which for a symbolic link is its target.
func blobID(content []byte) string {
	hash := sha1.New()
	hash.Write([]byte("blob " + strconv.Itoa(len(content)) + "\x00"))
	hash.Write(content)
	return hex.EncodeToString(hash.Sum(nil))
}
