package snapshot

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"maps"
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
	"golang.org/x/text/unicode/norm"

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
	// Every snapshot of a new store copies its trees, so nothing has to be completed later.
	return true, store.markComplete()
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
	// The time is read before the content, so an index that the user changes meanwhile looks older than it is, never newer.
	info, err := os.Stat(store.index)
	if err != nil {
		return false
	}
	content, err := os.ReadFile(store.index)
	if err != nil || os.WriteFile(store.privateIndex(), content, 0o600) != nil {
		return false
	}
	// Git hashes a file again when it is not older than the index, because it may have changed within the same clock tick as the last git add. A copy with a new time would hide such a change.
	if err = os.Chtimes(store.privateIndex(), info.ModTime(), info.ModTime()); err != nil {
		_ = os.Remove(store.privateIndex())
		return false
	}
	return true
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

// prepareSnapshot writes the store's ignore rules, removes from the private index what a snapshot leaves out before git add runs, and returns the coverage and permission metadata for the snapshot.
func (store *Store) prepareSnapshot(ctx context.Context) (SnapshotMetadata, error) {
	metadata := SnapshotMetadata{Version: MetadataVersion, Branch: store.Branch()}
	prepare := store.prepareFolder
	if store.git {
		prepare = store.prepareGit
	}
	if err := prepare(ctx, &metadata); err != nil {
		return SnapshotMetadata{}, err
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

// prepareGit prepares the snapshot of a Git project, whose own ignore rules decide what it covers.
func (store *Store) prepareGit(ctx context.Context, metadata *SnapshotMetadata) error {
	var rules []string
	if content, err := os.ReadFile(store.exclude); err == nil {
		rules = append(rules, string(content))
	}
	if err := store.writeExclude(rules); err != nil {
		return err
	}
	listed, err := store.listFiles(ctx)
	if err != nil {
		return err
	}
	if err = store.clearFlags(ctx, listed.flagged); err != nil {
		return err
	}
	candidates := listed.names
	var unlisted []string
	if !store.inspecting {
		unlisted = store.trackedButIgnored(ctx, listed)
		candidates = append(candidates, unlisted...)
	}
	if limit := effectiveMaximumGitFiles(); len(candidates) > limit {
		return &TooLargeError{Root: store.root, Git: true, Limit: limit}
	}
	omitted := store.untrackedCredentials(candidates)
	if len(omitted) > 0 {
		candidates = slices.DeleteFunc(candidates, func(name string) bool { return slices.Contains(omitted, name) })
	}
	stated := store.statCandidates(candidates)
	metadata.Large, metadata.Modes = stated.large, stated.modes
	metadata.Directories = store.statDirectories(candidates)
	metadata.nested = listed.nested
	metadata.omitted = slices.Concat(metadata.Large, omitted, stated.unreadable)
	if err = store.addToPrivateIndex(ctx, slices.DeleteFunc(unlisted, func(name string) bool { return slices.Contains(metadata.omitted, name) })); err != nil {
		return err
	}
	ignored, err := store.run(ctx, nil, "ls-files", "-z", "--others", "--ignored", "--exclude-standard", "--directory")
	if err != nil {
		return err
	}
	metadata.Excluded = append(ignoredEntries(ignored), slices.Concat(metadata.omitted, metadata.nested)...)
	if len(metadata.omitted)+len(metadata.nested) == 0 {
		return nil
	}
	if err = store.writeExclude(append(rules, omissionRules(metadata)...)); err != nil {
		return err
	}
	// Rewriting a large index takes a while, so it only happens for a file that is in it.
	return store.removeFromPrivateIndex(ctx, append(slices.DeleteFunc(slices.Clone(metadata.omitted), func(name string) bool { return !listed.indexed[name] }), listed.links...))
}

// prepareFolder prepares the snapshot of a folder without Git, which has no ignore rules of its own.
func (store *Store) prepareFolder(ctx context.Context, metadata *SnapshotMetadata) error {
	if err := store.walkProject(ctx, metadata); err != nil {
		return err
	}
	var rules []string
	for _, name := range sandbox.DependencyFolders {
		rules = append(rules, name+"/")
	}
	// A Git project usually ignores its secret files; without Git, these rules keep them from being copied into the data folder.
	rules = append(rules, store.hidden.IgnoreRules()...)
	if err := store.writeExclude(append(rules, omissionRules(metadata)...)); err != nil {
		return err
	}
	removed := slices.Clone(metadata.omitted)
	for _, folder := range metadata.nested {
		// An earlier snapshot can hold the nested repository as a link to its commit.
		removed = append(removed, strings.TrimSuffix(folder, "/"))
	}
	return store.removeFromPrivateIndex(ctx, removed)
}

// omissionRules are the ignore rules that keep the omitted files and the nested repositories out of a snapshot. Git records a nested repository only by its commit, and refuses the whole snapshot when it has none.
func omissionRules(metadata *SnapshotMetadata) []string {
	var rules []string
	for _, name := range slices.Concat(metadata.omitted, metadata.nested) {
		rules = append(rules, "/"+escapePattern(name))
	}
	return rules
}

// ignoredEntries reads a NUL-separated list of ignored files and folders. Git also lists a folder that no rule ignores when it holds nothing but ignored files, next to those files. Such an entry is left out, because a new file in that folder is covered.
func ignoredEntries(output string) []string {
	var entries []string
	for entry := range strings.SplitSeq(output, "\x00") {
		if entry != "" {
			entries = append(entries, entry)
		}
	}
	sort.Strings(entries)
	kept := make([]string, 0, len(entries))
	for index, entry := range entries {
		// In sorted order, the entries below a folder follow it directly.
		if strings.HasSuffix(entry, "/") && index+1 < len(entries) && entries[index+1] != entry && strings.HasPrefix(entries[index+1], entry) {
			continue
		}
		kept = append(kept, entry)
	}
	return kept
}

// fileList is what the private index and the work tree of a Git project hold.
type fileList struct {
	// names are the files that the snapshot can cover, and indexed those of them that the private index holds.
	names   []string
	indexed map[string]bool
	// flagged are the files whose index entry tells Git to ignore changes on disk.
	flagged []string
	// nested are the folders of repositories inside the project, each with a slash at the end, and links the names of those that the private index holds as a link to a commit.
	nested, links []string
}

// listFiles lists the files of a Git project that are in the private index or that no rule ignores.
func (store *Store) listFiles(ctx context.Context) (fileList, error) {
	listed := fileList{indexed: map[string]bool{}}
	// With -v, "? " marks a file that is not in the private index and another letter one that is. S and lower-case letters are the skip-worktree and assume-unchanged flags. With -s, the mode of an indexed file comes before its name.
	output, err := store.run(ctx, nil, "ls-files", "-z", "-v", "-s", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return listed, err
	}
	for line := range strings.SplitSeq(output, "\x00") {
		tag, name, found := strings.Cut(line, " ")
		if !found {
			continue
		}
		if tag == "?" {
			if strings.HasSuffix(name, "/") {
				listed.nested = append(listed.nested, name)
			} else {
				listed.names = append(listed.names, name)
			}
			continue
		}
		mode, name, found := strings.Cut(name, "\t")
		if !found {
			continue
		}
		if strings.HasPrefix(mode, "160000 ") {
			// A submodule that is not checked out is an empty folder, which needs no mention.
			if isRepository(filepath.Join(store.root, filepath.FromSlash(name))) {
				listed.nested, listed.links = append(listed.nested, name+"/"), append(listed.links, name)
			}
			continue
		}
		listed.names = append(listed.names, name)
		listed.indexed[name] = true
		if tag == "S" || tag != strings.ToUpper(tag) {
			listed.flagged = append(listed.flagged, name)
		}
	}
	return listed, nil
}

// isRepository reports whether folder is the work tree of a repository of its own.
func isRepository(folder string) bool {
	info, err := os.Lstat(filepath.Join(folder, ".git"))
	if err != nil {
		return false
	}
	if !info.IsDir() {
		return true
	}
	_, err = os.Lstat(filepath.Join(folder, ".git", "HEAD"))
	return err == nil
}

// clearFlags removes the skip-worktree and assume-unchanged flags that a copied index brought along, because they hide a run's changes to the files. One update-index call with both options would clear only the last one.
func (store *Store) clearFlags(ctx context.Context, names []string) error {
	if len(names) == 0 {
		return nil
	}
	for _, option := range []string{"--no-skip-worktree", "--no-assume-unchanged"} {
		if _, err := store.run(ctx, strings.NewReader(strings.Join(names, "\x00")+"\x00"), "update-index", option, "-z", "--stdin"); err != nil {
			return err
		}
	}
	return nil
}

// trackedButIgnored returns the files that the project's Git tracks although a rule ignores them, and that the private index does not hold. git add would take them for ignored files.
func (store *Store) trackedButIgnored(ctx context.Context, listed fileList) []string {
	output, err := store.project(ctx, "ls-files", "-z", "--cached")
	if err != nil {
		// The listing only widens the coverage, so a project index that Git cannot read does not cost the snapshot.
		return nil
	}
	known := make(map[string]bool, len(listed.names))
	for _, name := range listed.names {
		known[name] = true
	}
	var names []string
	for name := range strings.SplitSeq(output, "\x00") {
		if name == "" || known[name] {
			continue
		}
		known[name] = true
		if parent, err := store.blockingParent(name); err != nil || parent != "" {
			continue
		}
		info, err := os.Lstat(filepath.Join(store.root, filepath.FromSlash(name)))
		if err == nil && (info.Mode().IsRegular() || info.Mode()&fs.ModeSymlink != 0) {
			names = append(names, name)
		}
	}
	return names
}

// addToPrivateIndex adds files that an ignore rule would keep from git add, so it follows their changes from then on.
func (store *Store) addToPrivateIndex(ctx context.Context, names []string) error {
	if len(names) == 0 {
		return nil
	}
	_, err := store.run(ctx, strings.NewReader(strings.Join(names, "\x00")+"\x00"), "update-index", "--add", "--replace", "-z", "--stdin")
	return err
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

// statedFiles is what statCandidates learned about the files of a Git project.
type statedFiles struct {
	// large are the files over LargeFile, and unreadable those the user may not read, which would make git add fail.
	large, unreadable []string
	// modes holds the permission bits that Git's two file modes cannot express.
	modes map[string]uint32
}

// readable reports whether the user may read a file. Only unusual permission bits cost a system call.
func readable(fullPath string, permission fs.FileMode) bool {
	return permission&0o444 == 0o444 || unix.Access(fullPath, unix.R_OK) == nil
}

// statCandidates inspects candidate paths in a Git project to find the files a snapshot leaves out and regular files with non-default POSIX permission bits.
func (store *Store) statCandidates(candidates []string) statedFiles {
	workers := 1
	if len(candidates) > 500 {
		workers = 8
	}
	results := make([]statedFiles, workers)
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
			local := statedFiles{modes: map[string]uint32{}}
			for _, relativePath := range slice {
				fullPath := filepath.Join(store.root, filepath.FromSlash(relativePath))
				info, err := os.Lstat(fullPath)
				if err != nil || !info.Mode().IsRegular() {
					continue
				}
				permission := info.Mode().Perm()
				switch {
				case info.Size() > LargeFile:
					local.large = append(local.large, relativePath)
				case !readable(fullPath, permission):
					local.unreadable = append(local.unreadable, relativePath)
				case permission != defaultGitPermission(permission):
					local.modes[relativePath] = uint32(permission)
				}
			}
			results[slot] = local
		}(worker, candidates[start:end])
	}
	group.Wait()
	merged := statedFiles{modes: map[string]uint32{}}
	for _, result := range results {
		merged.large = append(merged.large, result.large...)
		merged.unreadable = append(merged.unreadable, result.unreadable...)
		maps.Copy(merged.modes, result.modes)
	}
	return merged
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

// walkProject walks a folder without Git and records in the metadata the oversized files, the untracked credentials, every excluded path and directory prefix, and the non-default POSIX permissions of files and of folders. Names are recorded in the composed form of Unicode, as Git stores them on macOS. It returns a TooLargeError when the folder holds more than MaximumFiles files.
func (store *Store) walkProject(ctx context.Context, metadata *SnapshotMetadata) error {
	var names, unreadable []string
	var captured map[string]bool
	count := 0
	err := filepath.WalkDir(store.root, func(currentPath string, entry fs.DirEntry, err error) error {
		relative, _ := filepath.Rel(store.root, currentPath)
		relativeSlash := norm.NFC.String(filepath.ToSlash(relative))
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
			if isRepository(currentPath) {
				if captured == nil {
					captured = store.indexedFolders(ctx)
				}
				// Git follows the files of a folder that it already holds, also after a repository was made there.
				if !captured[relativeSlash] {
					metadata.nested = append(metadata.nested, relativeSlash+"/")
					return filepath.SkipDir
				}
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
			return nil
		}
		perm := info.Mode().Perm()
		if !readable(currentPath, perm) {
			unreadable = append(unreadable, relativeSlash)
			return nil
		}
		if perm != defaultGitPermission(perm) {
			if metadata.Modes == nil {
				metadata.Modes = map[string]uint32{}
			}
			metadata.Modes[relativeSlash] = uint32(perm)
		}
		return nil
	})
	credentials := store.untrackedCredentials(names)
	for _, name := range credentials {
		delete(metadata.Modes, name)
	}
	metadata.omitted = slices.Concat(metadata.Large, credentials, unreadable)
	metadata.Excluded = slices.Concat(metadata.Excluded, metadata.omitted, metadata.nested)
	return err
}

// indexedFolders returns every folder that holds a file of the private index.
func (store *Store) indexedFolders(ctx context.Context) map[string]bool {
	folders := map[string]bool{}
	if _, err := os.Stat(store.privateIndex()); err != nil {
		return folders
	}
	output, err := store.run(ctx, nil, "ls-files", "-z", "--cached")
	if err != nil {
		return folders
	}
	for name := range strings.SplitSeq(output, "\x00") {
		for parent := path.Dir(name); parent != "." && !folders[parent]; parent = path.Dir(parent) {
			folders[parent] = true
		}
	}
	return folders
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
