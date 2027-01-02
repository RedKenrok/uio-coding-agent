package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// maximumLinks is how many links one path may pass through before it counts as a loop, the limit of filepath.EvalSymlinks.
const maximumLinks = 255

// resolvedPaths are the existing paths of sandbox.read_paths and sandbox.write_paths without links.
type resolvedPaths struct {
	read, write []string
	// withoutSkills is set when commands could have changed the way to the folder of global skills, which uio adds to the paths to read by itself.
	withoutSkills bool
	// leftOut are the paths that uio adds by itself and left out, here the global skills.
	leftOut []LeftOut
}

// LeftOut is a folder that commands normally can read, but that is out of reach because the way to it passes through Link, which lies in Folder, where commands of this or an earlier run could change it.
type LeftOut struct{ Path, Link, Folder string }

// String describes the folder for a person.
func (leftOut LeftOut) String() string {
	return leftOut.Path + " (through the link " + leftOut.Link + " in " + leftOut.Folder + ")"
}

// changeable finds links that commands can replace.
type changeable struct {
	// folders are the writable folders of this run.
	folders []string
	// private are uio's own folders, where commands change nothing except in a writable folder inside them.
	private []string
	// others lists the folders that the commands of other runs could change. It is asked only when a path passes through a link, and may be nil.
	others func() []string
}

// link returns the first of the links that lies in a folder which commands can change, and that folder, or empty strings. A link directly below / never does, because no project may be that folder.
func (places changeable) link(links []string) (string, string) {
	for _, link := range links {
		folder := filepath.Dir(link)
		if filepath.Dir(folder) == folder {
			continue
		}
		root := places.writable(folder, places.folders)
		if root == "" && places.others != nil {
			root = places.writable(folder, places.others())
		}
		if root != "" {
			return link, root
		}
	}
	return "", ""
}

// writable returns the root that holds the folder when commands that can change the roots can change it, or an empty string.
func (places changeable) writable(folder string, roots []string) string {
	if Inside(folder, places.private) {
		roots = slices.DeleteFunc(slices.Clone(roots), func(root string) bool { return !Inside(root, places.private) })
	}
	// One check of all roots is much cheaper than a check of each, and most folders are in none.
	if !Inside(folder, roots) {
		return ""
	}
	return roots[slices.IndexFunc(roots, func(root string) bool { return Inside(folder, []string{root}) })]
}

// extraPaths resolves sandbox.read_paths and sandbox.write_paths and skips the ones that do not exist. It refuses a path that passes through a link in a folder that commands can change, because they can make such a link lead anywhere and would get that place in the next run. The folder of global skills is left out instead, because no setting of the user names it. It also returns what it used to find such links, for the other paths of the policy.
func extraPaths(roots []string, options Options) (resolvedPaths, changeable, error) {
	type route struct {
		path, target string
		links        []string
	}
	var routes []route
	follow := func(paths []string) []string {
		var found []string
		for _, path := range paths {
			target, links, err := followLinks(path)
			if err != nil {
				continue
			}
			found, routes = append(found, target), append(routes, route{path, target, links})
		}
		return found
	}
	resolved := resolvedPaths{write: follow(options.WritePaths), read: follow(options.ReadPaths)}
	places := changeable{folders: slices.Concat(roots, resolved.write), private: privateFolders(options)}
	if options.OtherProjects != nil {
		places.others = sync.OnceValue(options.OtherProjects)
	}
	for _, route := range routes {
		link, folder := places.link(route.links)
		if link != "" && options.SettingsDirectory != "" && route.path == filepath.Join(options.SettingsDirectory, "skills") {
			resolved.withoutSkills = true
			resolved.leftOut = append(resolved.leftOut, LeftOut{route.path, link, folder})
			resolved.read = slices.DeleteFunc(resolved.read, func(path string) bool { return path == route.target })
			continue
		}
		if link != "" {
			return resolvedPaths{}, places, &RootError{"the extra sandbox path " + route.path + " passes through the link " + link + ", which commands can change; use the path that the link leads to instead"}
		}
	}
	return resolved, places, nil
}

// ProjectRoots returns the folders that commands can change in conversations with these working directories. A command can have removed such a directory, replaced it by a link or made a repository of it since then. So every repository above it counts, and every repository that holds a link on the way. The home folder and the folders above it are left out, because commands do not run there.
func ProjectRoots(workingDirectories []string) []string {
	home, _ := os.UserHomeDir()
	seen := map[string]bool{}
	var roots []string
	add := func(root string) {
		if !slices.Contains(roots, root) && !containsHome(root, home) {
			roots = append(roots, root)
		}
	}
	repositories := func(folder string) {
		for ; !seen[folder]; folder = filepath.Dir(folder) {
			seen[folder] = true
			if _, err := os.Lstat(filepath.Join(folder, ".git")); err == nil {
				add(folder)
			}
		}
	}
	for _, directory := range workingDirectories {
		repositories(filepath.Clean(directory))
		resolved, links, err := followLinks(directory)
		if err != nil {
			continue
		}
		add(resolved)
		repositories(resolved)
		for _, link := range links {
			repositories(filepath.Dir(link))
		}
	}
	return roots
}

// ChangeableFolders are the folders outside uio's own data that the commands of this run can change.
func (policy Policy) ChangeableFolders() []string {
	return slices.DeleteFunc(slices.Clone(policy.WriteRoots), func(root string) bool { return root == policy.Home || root == policy.Temporary })
}

// GoneFolders returns the folders that no longer exist, and with them every link that a command left there. A folder below /Volumes can be on a disk that is not connected now, so it never counts as gone.
func GoneFolders(folders []string) []string {
	var gone []string
	for _, folder := range folders {
		if _, err := os.Lstat(folder); errors.Is(err, os.ErrNotExist) && !pathWithin(folder, "/Volumes") {
			gone = append(gone, folder)
		}
	}
	return gone
}

// readRoots resolves the folders that commands may read: the toolchains of the user, uio itself, its output folder and the extra paths to read, which are resolved already. It also returns the folders that it left out because of a link.
func (places changeable) readRoots(options Options, home string, extra []string) ([]string, []LeftOut) {
	var roots []string
	var leftOut []LeftOut
	for _, path := range append(collectReadablePaths(home, options.Executable, options.LinkDirectory, extra), options.Output) {
		resolved, links, err := followLinks(path)
		if err != nil || slices.Contains(roots, resolved) {
			continue
		}
		// A toolchain folder that commands could have replaced by a link is left out. The link to uio itself is kept, because commands need it and whoever changes it decides what the user runs anyway.
		if path != options.Executable {
			if link, folder := places.link(links); link != "" {
				leftOut = append(leftOut, LeftOut{path, link, folder})
				continue
			}
		}
		roots = append(roots, resolved)
	}
	return roots, leftOut
}

// ChangeableLink returns a link on the way to path that lies in one of the folders, or an empty string. The folders are asked for only when there is a link.
func ChangeableLink(path string, folders func() []string) string {
	_, links, err := followLinks(path)
	if err != nil {
		return ""
	}
	link, _ := changeable{others: sync.OnceValue(folders)}.link(links)
	return link
}

// followLinks resolves an absolute path like filepath.EvalSymlinks, and also returns the links it passed through. One walk gives both, so a link that changes in between cannot make them disagree.
func followLinks(path string) (string, []string, error) {
	if !filepath.IsAbs(path) {
		return "", nil, errors.New("not an absolute path")
	}
	separator := string(filepath.Separator)
	current, rest := separator, strings.Split(filepath.Clean(path), separator)
	var links []string
	for len(rest) > 0 {
		part := rest[0]
		rest = rest[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			current = filepath.Dir(current)
			continue
		}
		next := filepath.Join(current, part)
		information, err := os.Lstat(next)
		if err != nil {
			return "", nil, err
		}
		if information.Mode()&os.ModeSymlink == 0 {
			current = next
			continue
		}
		if links = append(links, next); len(links) > maximumLinks {
			return "", nil, errors.New("too many links")
		}
		target, err := os.Readlink(next)
		if err != nil {
			return "", nil, err
		}
		if filepath.IsAbs(target) {
			current = separator
		}
		rest = append(strings.Split(target, separator), rest...)
	}
	return current, links, nil
}

// Inside reports whether a resolved path is one of the folders or lies in one. It compares the folders themselves when the names differ, because macOS opens the same folder under other capitals.
func Inside(path string, folders []string) bool {
	if slices.ContainsFunc(folders, func(folder string) bool { return pathWithin(path, folder) }) {
		return true
	}
	var known []os.FileInfo
	for _, folder := range folders {
		if information, err := os.Stat(folder); err == nil {
			known = append(known, information)
		}
	}
	for current := path; ; current = filepath.Dir(current) {
		if information, err := os.Stat(current); err == nil && slices.ContainsFunc(known, func(folder os.FileInfo) bool { return os.SameFile(folder, information) }) {
			return true
		}
		if filepath.Dir(current) == current {
			return false
		}
	}
}
