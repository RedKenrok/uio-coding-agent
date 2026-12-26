package applypatch

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// Limits on the files a patch may change. A file over MaxFileBytes is refused because it is read and rewritten in memory; a NUL byte in the first binaryProbe bytes marks a file that is not text.
const (
	MaxFileBytes = 16 << 20
	binaryProbe  = 8 << 10
)

// file is one path while a patch is planned.
type file struct {
	// display is the path as the patch wrote it, used in messages.
	display string
	// target is where the content lives: the path itself, or the file a symlink points to.
	target string
	// existed and original describe the file before the patch, for writing and for restoring after a failed write.
	existed  bool
	original []byte
	mode     fs.FileMode
	// regular is false for a symlink, device or other special file, which can be deleted but not edited; link keeps a deleted symlink's destination for a restore.
	regular bool
	link    string
	// info identifies the file on disk, to recognize it under another spelling of its name.
	info fs.FileInfo
	// exists and current describe the file after the changes planned so far.
	exists  bool
	current *state
	added   bool
	// moved is the content of a file that an update moved here without reading it as text, or nil.
	moved []byte
	// renameTo is the new spelling of the name on disk, when the patch changes only that, or empty.
	renameTo string
	// notes are the per-hunk remarks, and skipped counts hunks found already applied.
	notes   []string
	hunks   int
	skipped int
	// movedFrom names the display path of the file an update moved here.
	movedFrom string
}

// Result is a planned patch: the files in the order the patch first named them.
type Result struct {
	Format Format
	files  []*file
}

// planner holds the files a patch touches, keyed by the cleaned absolute path of the target.
type planner struct {
	directory string
	// root is the resolved project root that every path must stay inside, or empty when any path is allowed.
	root     string
	byTarget map[string]*file
	order    []*file
}

// Plan parses a patch and applies it in memory against the files under directory. Nothing is written. A MalformedError means the patch cannot be read, names a path outside root, or that it does not fit the files is a NotFitError. An empty root allows every path.
func Plan(directory, root, patch string) (*Result, error) {
	changes, format, err := Parse(patch)
	if err != nil {
		return nil, err
	}
	planned := &planner{directory: directory, root: root, byTarget: map[string]*file{}}
	blocks := map[string]int{}
	for _, change := range changes {
		if err := planned.apply(change, blocks); err != nil {
			return nil, err
		}
	}
	return &Result{Format: format, files: planned.order}, nil
}

// absolute resolves a patch path against the working directory.
func (planned *planner) absolute(path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(planned.directory, path)
}

// resolvedPath resolves the symlinks of the folders above path, so a link in the path cannot lead out of the project unseen. The last part is kept as it is: an update has already followed it, and a delete or an add works on the link itself. Folders that do not exist yet are kept as written.
func resolvedPath(path string) string {
	folder, rest := filepath.Dir(path), filepath.Base(path)
	for {
		if resolved, err := filepath.EvalSymlinks(folder); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(folder)
		if parent == folder {
			return path
		}
		rest = filepath.Join(filepath.Base(folder), rest)
		folder = parent
	}
}

// within reports whether path is root or lies below it. Both must be clean absolute paths.
func within(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// load returns the planned state of a path, reading it from disk the first time. An update follows a symlink to edit its target; a delete or an add looks at the path itself.
func (planned *planner) load(display string, follow bool) (*file, error) {
	path := planned.absolute(display)
	target := path
	if follow {
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			target = resolved
		}
	}
	if planned.root != "" && !within(planned.root, resolvedPath(target)) {
		return nil, &MalformedError{Message: fmt.Sprintf("%s is outside the project %s; apply_patch edits only files inside it", display, planned.root)}
	}
	if known, ok := planned.byTarget[target]; ok {
		return known, nil
	}
	if known, ok := planned.byTarget[path]; ok {
		return known, nil
	}
	loaded := &file{display: display, target: target, mode: 0o644 &^ fs.FileMode(umask())}
	info, err := os.Lstat(target)
	if err == nil {
		for _, known := range planned.order {
			if known.info != nil && os.SameFile(info, known.info) && sameEntry(target, known.target) {
				planned.byTarget[target] = known
				return known, nil
			}
		}
		loaded.info = info
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, &NotFitError{Message: fmt.Sprintf("%s: %v", display, err)}
	case info.IsDir():
		return nil, &NotFitError{Message: fmt.Sprintf("%s is a directory", display)}
	default:
		loaded.existed, loaded.exists, loaded.mode, loaded.regular = true, true, info.Mode().Perm(), info.Mode().IsRegular()
		if info.Mode()&fs.ModeSymlink != 0 {
			loaded.link, _ = os.Readlink(target)
		}
		if loaded.regular {
			if info.Size() > MaxFileBytes {
				return nil, &NotFitError{Message: fmt.Sprintf("%s is larger than 16 MiB; edit it another way", display)}
			}
			content, err := os.ReadFile(target)
			if err != nil {
				return nil, &NotFitError{Message: fmt.Sprintf("%s: %v", display, err)}
			}
			loaded.original = content
		}
	}
	planned.byTarget[target] = loaded
	planned.order = append(planned.order, loaded)
	return loaded, nil
}

// sameEntry reports whether two paths to one file name the same entry of a folder. The default file system of macOS ignores case and the Unicode form of a name, so Readme.md and README.md can be one file. Two hard links are different entries, and then the folder lists both names.
func sameEntry(first, second string) bool {
	firstFolder, firstErr := os.Stat(filepath.Dir(first))
	secondFolder, secondErr := os.Stat(filepath.Dir(second))
	if firstErr != nil || secondErr != nil || !os.SameFile(firstFolder, secondFolder) {
		return false
	}
	if filepath.Base(first) == filepath.Base(second) {
		return true
	}
	entries, err := os.ReadDir(filepath.Dir(first))
	if err != nil {
		return false
	}
	listed := 0
	for _, entry := range entries {
		if entry.Name() == filepath.Base(first) || entry.Name() == filepath.Base(second) {
			listed++
		}
	}
	return listed < 2
}

// respell plans the spelling of path as the new name of a file on disk, and reports whether that differs from the present one.
func (planned *planner) respell(loaded *file, path string) bool {
	name, present := filepath.Base(planned.absolute(path)), filepath.Base(loaded.target)
	if loaded.renameTo != "" {
		present = filepath.Base(loaded.renameTo)
	}
	if !loaded.existed || name == present {
		return false
	}
	loaded.renameTo = ""
	if name != filepath.Base(loaded.target) {
		loaded.renameTo = filepath.Join(filepath.Dir(loaded.target), name)
	}
	return true
}

// before is the content that the first hunk of a file edits.
func (loaded *file) before() []byte {
	if loaded.moved != nil {
		return loaded.moved
	}
	return loaded.original
}

// text returns the planned content of a file for editing, refusing content that is not text.
func (loaded *file) text() (*state, error) {
	if loaded.current != nil {
		return loaded.current, nil
	}
	if !loaded.regular {
		return nil, &NotFitError{Message: fmt.Sprintf("%s is not a regular file", loaded.display)}
	}
	content := loaded.before()
	probe := content[:min(len(content), binaryProbe)]
	if bytes.IndexByte(probe, 0) >= 0 {
		return nil, &NotFitError{Message: fmt.Sprintf("%s is a binary file; apply_patch edits text only", loaded.display)}
	}
	loaded.current = &state{file: parseDocument(string(content))}
	return loaded.current, nil
}

// apply plans one change. blocks counts the search_replace blocks per path, so messages number them as the model wrote them.
func (planned *planner) apply(change Change, blocks map[string]int) error {
	switch change.Kind {
	case Add:
		loaded, err := planned.load(change.Path, false)
		if err != nil {
			return err
		}
		if loaded.exists {
			return &NotFitError{Message: fmt.Sprintf("%s already exists; update it, or delete it first", change.Path)}
		}
		if len(change.Content) > MaxFileBytes {
			return &NotFitError{Message: fmt.Sprintf("%s would be larger than 16 MiB", change.Path)}
		}
		loaded.exists, loaded.added = true, true
		loaded.current = &state{file: parseDocument(change.Content)}
		if change.Executable {
			loaded.mode |= 0o111 &^ fs.FileMode(umask())
		}
		// A patch can delete a file and add it again with other capitals in its name.
		if planned.respell(loaded, change.Path) {
			loaded.display = change.Path
		}
		return nil
	case Delete:
		loaded, err := planned.load(change.Path, false)
		if err != nil {
			return err
		}
		if !loaded.exists {
			return &NotFitError{Message: fmt.Sprintf("%s does not exist, so it cannot be deleted", change.Path)}
		}
		loaded.exists, loaded.current = false, nil
		return nil
	}
	if change.MoveTo != "" {
		// Following the link would move the file that it points to, and leave the link without a target.
		if link, err := os.Readlink(planned.absolute(change.Path)); err == nil {
			return &NotFitError{Message: fmt.Sprintf("cannot move %s: it is a symbolic link to %s; move the link with mv, and change the text in %s", change.Path, link, link)}
		}
	}
	loaded, err := planned.load(change.Path, true)
	if err != nil {
		return err
	}
	if !loaded.exists {
		hint := "add it with *** Add File: or a unified diff from /dev/null"
		if len(change.Hunks) > 0 && change.Hunks[0].block() {
			hint = "create it with a block whose SEARCH part is empty"
		}
		return &NotFitError{Message: fmt.Sprintf("%s does not exist; %s", change.Path, hint)}
	}
	if len(change.Hunks) > 0 {
		if err := loaded.placeHunks(change, blocks); err != nil {
			return err
		}
	}
	if change.MoveTo == "" {
		return nil
	}
	return planned.move(loaded, change)
}

// placeHunks edits the planned content of a file with the hunks of a change.
func (loaded *file) placeHunks(change Change, blocks map[string]int) error {
	current, err := loaded.text()
	if err != nil {
		return err
	}
	current.cursor = 0
	for _, hunk := range change.Hunks {
		var result edit
		label := fmt.Sprintf("hunk %d", hunk.Number)
		if hunk.block() {
			blocks[loaded.target]++
			label = fmt.Sprintf("block %d", blocks[loaded.target])
			result, err = current.placeBlock(change.Path, hunk, blocks[loaded.target])
		} else {
			result, err = current.placeHunk(change.Path, hunk)
		}
		if err != nil {
			return err
		}
		loaded.hunks++
		if result.skipped {
			loaded.skipped++
		}
		if result.note != "" {
			loaded.notes = append(loaded.notes, fmt.Sprintf("%s %s: %s", change.Path, label, result.note))
		}
		if hunk.FinalNewline != nil {
			current.file.finalNewline = *hunk.FinalNewline
		}
	}
	return nil
}

// move plans the new name of an updated file.
func (planned *planner) move(loaded *file, change Change) error {
	if !loaded.regular && !loaded.added {
		return &NotFitError{Message: fmt.Sprintf("%s is not a regular file", loaded.display)}
	}
	destination, err := planned.load(change.MoveTo, false)
	if err != nil {
		return err
	}
	if destination == loaded && planned.respell(loaded, change.MoveTo) {
		loaded.movedFrom, loaded.display = change.Path, change.MoveTo
		return nil
	}
	if destination.exists {
		return &NotFitError{Message: fmt.Sprintf("cannot move %s to %s: %s already exists", change.Path, change.MoveTo, change.MoveTo)}
	}
	destination.exists, destination.added, destination.current, destination.mode = true, true, loaded.current, loaded.mode
	if loaded.current == nil {
		destination.moved = append([]byte{}, loaded.before()...)
	}
	planned.respell(destination, change.MoveTo)
	destination.movedFrom, destination.notes, destination.hunks, destination.skipped = change.Path, loaded.notes, loaded.hunks, loaded.skipped
	loaded.exists, loaded.current, loaded.notes = false, nil, nil
	return nil
}

// content is the planned bytes of a file that exists after the patch.
func (loaded *file) content() []byte {
	if loaded.current == nil {
		return loaded.before()
	}
	return []byte(loaded.current.file.String())
}

// changed reports whether the patch changes the file on disk.
func (loaded *file) changed() bool {
	if loaded.exists != loaded.existed || (loaded.exists && loaded.renameTo != "") {
		return true
	}
	return loaded.exists && !bytes.Equal(loaded.content(), loaded.original)
}

// Report lists what the patch does, one line per file and one per hunk that needed tolerance or was already applied.
func (result *Result) Report() string {
	var lines []string
	for _, loaded := range result.files {
		switch {
		case loaded.movedFrom != "":
			line := fmt.Sprintf("Moved %s to %s", loaded.movedFrom, loaded.display)
			if loaded.current != nil && len(loaded.current.ranges) > 0 {
				line += ": " + rangesText(loaded.current.ranges)
			}
			lines = append(lines, line)
		case loaded.added && loaded.exists:
			lines = append(lines, fmt.Sprintf("Added %s: %s", loaded.display, plural(len(loaded.current.file.lines), "line")))
		case loaded.existed && !loaded.exists:
			if _, moved := result.destination(loaded); !moved {
				lines = append(lines, "Deleted "+loaded.display)
			}
		case loaded.exists && !loaded.changed():
			lines = append(lines, fmt.Sprintf("Unchanged %s: every hunk was already applied", loaded.display))
		case loaded.exists:
			lines = append(lines, fmt.Sprintf("Updated %s: %s", loaded.display, rangesText(loaded.current.ranges)))
		}
		lines = append(lines, loaded.notes...)
	}
	return strings.Join(lines, "\n") + "\n"
}

// destination finds the file an update moved source to.
func (result *Result) destination(source *file) (*file, bool) {
	for _, loaded := range result.files {
		if loaded.movedFrom == source.display && loaded.exists {
			return loaded, true
		}
	}
	return nil, false
}

// Write applies the planned patch. Every file is written to a temporary file in its directory and renamed over the original, so a reader never sees a half-written file. When a write fails, the files already written are restored from memory and the error says so.
func (result *Result) Write() error {
	var done []*file
	for _, loaded := range result.files {
		if !loaded.changed() {
			continue
		}
		if err := loaded.write(); err != nil {
			restoreErr := restore(done)
			if restoreErr != nil {
				return fmt.Errorf("writing %s failed: %w; restoring the files written before it also failed: %w", loaded.display, err, restoreErr)
			}
			return fmt.Errorf("writing %s failed: %w; the files written before it were restored, so nothing changed", loaded.display, err)
		}
		done = append(done, loaded)
	}
	return nil
}

// write brings one file on disk to its planned state. When it fails, the file is as it was.
func (loaded *file) write() error {
	switch {
	case !loaded.exists:
		return os.Remove(loaded.target)
	case loaded.renameTo == "":
		return writeAtomic(loaded.target, loaded.content(), loaded.mode)
	}
	// Both names lead to one file, so a write to the new name and a removal of the old one would delete it.
	if err := os.Rename(loaded.target, loaded.renameTo); err != nil {
		return err
	}
	if loaded.regular && bytes.Equal(loaded.content(), loaded.original) {
		return nil
	}
	if err := writeAtomic(loaded.renameTo, loaded.content(), loaded.mode); err != nil {
		return errors.Join(err, os.Rename(loaded.renameTo, loaded.target))
	}
	return nil
}

// restore puts written files back as they were before the patch.
func restore(done []*file) error {
	var failures []error
	for index := len(done) - 1; index >= 0; index-- {
		loaded := done[index]
		if loaded.exists && loaded.renameTo != "" {
			if err := os.Rename(loaded.renameTo, loaded.target); err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", loaded.display, err))
				continue
			}
		}
		var err error
		switch {
		case loaded.link != "":
			err = os.Symlink(loaded.link, loaded.target)
		case loaded.existed:
			err = writeAtomic(loaded.target, loaded.original, loaded.mode)
		default:
			err = os.Remove(loaded.target)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", loaded.display, err))
		}
	}
	return errors.Join(failures...)
}

// writeAtomic writes content to a temporary file next to path and renames it into place, creating missing directories for a new file.
func writeAtomic(path string, content []byte, mode fs.FileMode) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(directory, "."+filepath.Base(path)+".apply_patch-*")
	if err != nil {
		return err
	}
	name := temporary.Name()
	_, err = temporary.Write(content)
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Chmod(name, mode)
	}
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		// The temporary file is only a by-product of the failed write; removing it is cleanup.
		_ = os.Remove(name)
	}
	return err
}

// umaskValue caches the process umask, which is read by setting it and putting it back.
var (
	umaskOnce  sync.Once
	umaskValue int
)

// umask returns the process umask, so a new file gets the permissions a shell redirection would give it.
func umask() int {
	umaskOnce.Do(func() {
		umaskValue = unix.Umask(0)
		unix.Umask(umaskValue)
	})
	return umaskValue
}
