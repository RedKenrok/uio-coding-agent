package snapshot

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// The formats Render can show the difference between two trees in.
const (
	// FormatPatch is a unified diff that git apply accepts.
	FormatPatch = "patch"
	// FormatStat is one line per file with the number of changed lines, and a total.
	FormatStat = "stat"
	// FormatNames is one changed file name per line.
	FormatNames = "name-only"
)

// Entry is one file of a tree that Compose builds.
type Entry struct {
	Path string
	// Mode is a Git file mode such as 100644, 100755 or 120000; Blob is the ID of the content.
	Mode, Blob string
}

// Render shows the difference between two trees in one of the formats, with paths relative to the project root. paths lists literal names to limit it to; none shows every file. It is plumbing output, so the user's diff settings, such as external diff tools, text conversion and color, cannot change it.
func (store *Store) Render(ctx context.Context, before, after string, paths []string, format string) (string, error) {
	if tooManyPaths(paths) {
		view, err := store.selected(ctx, before, after, paths)
		if err != nil {
			return "", err
		}
		defer view.Close()
		return view.Render(ctx, format)
	}
	// The store sets core.bigFileThreshold to 1 so snapshots pack quickly, and Git shows every file above that threshold as binary; Git's own default of 512 MiB gives text files a readable diff again.
	arguments := []string{"--literal-pathspecs", "-c", "core.bigFileThreshold=512m", "diff-tree", "-r", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color"}
	switch format {
	case FormatPatch:
		arguments = append(arguments, "-p")
	case FormatStat:
		arguments = append(arguments, "--stat")
	case FormatNames:
		arguments = append(arguments, "--name-only")
	default:
		return "", fmt.Errorf("unknown diff format %q", format)
	}
	arguments = append(arguments, before, after, "--")
	text, err := store.run(ctx, nil, append(arguments, paths...)...)
	if err != nil || text == "" {
		return text, err
	}
	// run trims the final newline, which a patch needs to apply.
	return text + "\n", nil
}

// Totals counts the lines added and removed between two trees. A binary file counts no lines, as in git diff --numstat.
func (store *Store) Totals(ctx context.Context, before, after string, paths []string) (added, removed int, err error) {
	if tooManyPaths(paths) {
		view, err := store.selected(ctx, before, after, paths)
		if err != nil {
			return 0, 0, err
		}
		defer view.Close()
		return view.Totals(ctx)
	}
	arguments := []string{"--literal-pathspecs", "-c", "core.bigFileThreshold=512m", "diff-tree", "-r", "--no-renames", "--no-ext-diff", "--no-textconv", "--numstat", before, after, "--"}
	output, err := store.run(ctx, nil, append(arguments, paths...)...)
	if err != nil {
		return 0, 0, err
	}
	for line := range strings.Lines(output) {
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) < 3 {
			continue
		}
		// A binary file shows "-" instead of a count, which Atoi rejects and the total leaves out.
		if count, err := strconv.Atoi(fields[0]); err == nil {
			added += count
		}
		if count, err := strconv.Atoi(fields[1]); err == nil {
			removed += count
		}
	}
	return added, removed, nil
}

// disposable returns a temporary store that reads this store's objects and the project's through alternates, and a function that removes it. Inspections build their trees there, so they never write to the snapshot store, which a run in another conversation may repack at any moment, and never need its lock.
func (store *Store) disposable(ctx context.Context) (*Store, func(), error) {
	directory, err := os.MkdirTemp("", "uio-view-")
	if err != nil {
		return nil, nil, err
	}
	remove := func() { _ = os.RemoveAll(directory) }
	temporary := *store
	temporary.directory = directory
	temporary.inspecting = true
	temporary.objects = filepath.Join(store.directory, "objects")
	if store.objects != "" {
		temporary.objects += string(os.PathListSeparator) + store.objects
	}
	if _, err = temporary.create(ctx); err != nil {
		remove()
		return nil, nil, err
	}
	return &temporary, remove, nil
}

// tooManyPaths reports whether the names are too long together to pass them to one Git command.
func tooManyPaths(paths []string) bool {
	size := 0
	for _, name := range paths {
		size += len(name) + 1
	}
	return size > maximumPathArguments
}

// selected composes a view of only the changes between two trees that paths names, so that their difference needs no names as arguments.
func (store *Store) selected(ctx context.Context, before, after string, paths []string) (*View, error) {
	changes, err := store.Changes(ctx, before, after)
	if err != nil {
		return nil, err
	}
	wanted := make(map[string]bool, len(paths))
	for _, name := range paths {
		wanted[name] = true
	}
	var left, right []Entry
	for _, change := range changes {
		if !wanted[change.Path] {
			continue
		}
		if change.BeforeMode != "" {
			left = append(left, Entry{Path: change.Path, Mode: change.BeforeMode, Blob: change.BeforeBlob})
		}
		if change.AfterMode != "" {
			right = append(right, Entry{Path: change.Path, Mode: change.AfterMode, Blob: change.AfterBlob})
		}
	}
	return store.Compose(ctx, left, right)
}

// View holds two trees that Compose built, in a disposable store that Close removes.
type View struct {
	store         *Store
	remove        func()
	before, after string
}

// Compose builds one tree from the before entries and one from the after entries, and returns a view that renders their difference. It writes only to a disposable store, so it changes neither the snapshot store nor the project.
func (store *Store) Compose(ctx context.Context, before, after []Entry) (*View, error) {
	temporary, remove, err := store.disposable(ctx)
	if err != nil {
		return nil, err
	}
	view := &View{store: temporary, remove: remove}
	if view.before, err = temporary.build(ctx, before); err == nil {
		view.after, err = temporary.build(ctx, after)
	}
	if err != nil {
		view.Close()
		return nil, err
	}
	return view, nil
}

// Render shows the difference between the two composed trees in one of the formats.
func (view *View) Render(ctx context.Context, format string) (string, error) {
	return view.store.Render(ctx, view.before, view.after, nil, format)
}

// Totals counts the lines added and removed between the two composed trees.
func (view *View) Totals(ctx context.Context) (int, int, error) {
	return view.store.Totals(ctx, view.before, view.after, nil)
}

// Close removes the disposable store.
func (view *View) Close() { view.remove() }

// build writes a tree that holds exactly the entries. It refuses a name that is also the folder of another entry, because Git would silently keep only one of them.
func (store *Store) build(ctx context.Context, entries []Entry) (string, error) {
	names := map[string]bool{}
	for _, entry := range entries {
		if !fs.ValidPath(entry.Path) || entry.Path == "." {
			return "", fmt.Errorf("invalid snapshot path %q", entry.Path)
		}
		names[entry.Path] = true
	}
	var input strings.Builder
	for _, entry := range entries {
		for parent := path.Dir(entry.Path); parent != "."; parent = path.Dir(parent) {
			if names[parent] {
				return "", fmt.Errorf("%q is both a file and the folder of %q", parent, entry.Path)
			}
		}
		input.WriteString(entry.Mode + " blob " + entry.Blob + "\t" + entry.Path + "\x00")
	}
	if _, err := store.run(ctx, nil, "read-tree", "--empty"); err != nil {
		return "", err
	}
	if _, err := store.run(ctx, strings.NewReader(input.String()), "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	// The project's own gc may have pruned content that a snapshot names without changing; the tree may name it without holding it, as in Take.
	return store.run(ctx, nil, "write-tree", "--missing-ok")
}
