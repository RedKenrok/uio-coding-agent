package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Protections are the paths inside the writable roots that stay read-only, because they run code or change settings later, outside the sandbox.
type Protections struct {
	// Paths are read-only with everything below them. A path that does not exist yet is listed too, so a command cannot create it.
	Paths []string
	// Pinned are the folders above a protected path, and the links on the way to it. They cannot be renamed, removed or replaced, though the contents of a folder can change, because a command could otherwise move a protected path aside, change it and move it back.
	Pinned []string
	// Missing are the folders above a protected path that do not exist. macOS checks only the path of a folder that is moved, not the files inside it, so a command must not create such a folder in any way.
	Missing []string
	// NestedRepositories are the folders below the roots that hold a repository, NestedFiles the other protected paths there, and NestedFolders the folders above both. A project can have thousands, so the profile matches them in groups.
	NestedRepositories []string
	NestedFiles        []string
	NestedFolders      []string
}

// startupFiles run when a shell starts in a folder, or when a tool such as direnv enters it.
var startupFiles = []string{".bashrc", ".bash_profile", ".bash_login", ".profile", ".zshrc", ".zprofile", ".zshenv", ".zlogin", ".envrc"}

// settingsPath is uio's own project settings file, which can turn the sandbox off.
const settingsPath = ".agents/uio.toml"

// programFiles are the files and folders of editors, coding agents and hook managers that start programs or change what starts them. The rest of a folder such as .vscode or .claude holds caches, notes and skills that commands may write. Husky points Git at .husky/_, whose scripts run the files one level higher, so .husky is listed as a whole.
var programFiles = []string{
	".vscode/tasks.json", ".vscode/launch.json", ".vscode/settings.json", ".vscode/extensions.json", ".vscode/mcp.json",
	".idea/workspace.xml", ".idea/runConfigurations", ".idea/externalDependencies.xml", ".idea/tasks.xml",
	".zed/tasks.json", ".zed/settings.json", ".zed/debug.json",
	".exrc", ".vimrc", ".nvimrc", ".nvim.lua",
	".husky",
	".claude/settings.json", ".claude/settings.local.json", ".mcp.json",
	".codex/config.toml", ".codex/hooks.json", ".codex/rules",
	".cursor/mcp.json", ".cursor/hooks.json",
	".gemini/settings.json", ".gemini/sandbox.Dockerfile",
}

// fixedPaths are the protected paths that sandbox.editable_paths cannot open. A top-level HEAD would make Git read the folder as a bare repository with a configuration of its own.
func fixedPaths() []string {
	return append([]string{".git", "HEAD", settingsPath}, startupFiles...)
}

// nestedPaths maps the first part of a protected path to the paths below a folder that it begins, so the walk recognizes them by one name. HEAD is left out, because a file of that name is only dangerous beside the rest of a repository.
var nestedPaths = func() map[string][]string {
	byName := map[string][]string{}
	for _, path := range slices.Concat(startupFiles, []string{settingsPath}, programFiles) {
		first, _, _ := strings.Cut(path, "/")
		byName[first] = append(byName[first], path)
	}
	return byName
}()

// CheckProtectedPattern refuses a sandbox.protected_paths pattern that the sandbox cannot turn into a rule.
func CheckProtectedPattern(pattern string) error {
	return checkPattern("sandbox.protected_paths", pattern)
}

// CheckEditablePattern refuses a sandbox.editable_paths pattern that would open a path uio always protects, or that opens nothing, so a mistake shows when the setting is saved.
func CheckEditablePattern(pattern string) error {
	if err := checkPattern("sandbox.editable_paths", pattern); err != nil {
		return err
	}
	editable := Hidden{Patterns: []string{pattern}}
	for _, path := range fixedPaths() {
		folder, _, nested := strings.Cut(path, "/")
		if editable.Match(path) || nested && editable.Match(folder) {
			return fmt.Errorf("sandbox.editable_paths pattern %q cannot be used, because it covers %s, which commands may never change", pattern, path)
		}
	}
	for _, path := range programFiles {
		if editable.Match(path) {
			return nil
		}
	}
	return fmt.Errorf("sandbox.editable_paths pattern %q names no file that uio protects by default; use one of these, or the folder they are in: %s", pattern, strings.Join(programFiles, ", "))
}

// protect finds what stays read-only in the writable roots of the policy, apart from the built-in paths that editable matches.
func (policy Policy) protect(editable Hidden) Protections {
	builder := protector{roots: policy.HiddenRoots, seen: map[string]bool{}}
	for _, root := range policy.HiddenRoots {
		for _, path := range slices.Concat(fixedPaths(), programFiles) {
			// The folder of an existing repository is not read-only itself, because a normal Git workflow writes parts of it; GitDirectories covers the rest.
			if path == ".git" && !gitMarkerProtected(root) || editable.Match(path) {
				continue
			}
			builder.protect(filepath.Join(root, path))
		}
		for _, directory := range gitDirectories(root) {
			for _, name := range []string{"hooks", "config", "commondir", "config.worktree"} {
				builder.protect(filepath.Join(directory, name))
			}
		}
		for _, pattern := range policy.ProtectedPatterns {
			// The files are matched by pattern, but their folder must not be moved into place either.
			if folder, _, found := cutLast(strings.Trim(pattern, "/")); found && !strings.ContainsAny(folder, "*?") {
				builder.guard(filepath.Join(root, folder, "file"))
			}
		}
	}
	if policy.facts != nil {
		husky := Hidden{Patterns: []string{"/.husky"}}
		for _, path := range policy.facts().protected {
			// Husky names a folder below .husky, which a user who opens .husky means to open too.
			if relative, inside := builder.relative(path); inside && editable.Match(relative) && husky.Match(relative) {
				continue
			}
			builder.protect(path)
		}
	}
	for _, folder := range policy.Private {
		builder.guard(folder)
	}
	if policy.found == nil {
		return builder.result
	}
	found := policy.found()
	builder.result.NestedRepositories = found.repositories
	for _, repository := range found.repositories {
		builder.nestedFolders(repository)
	}
	for _, path := range found.protected {
		if relative, _ := builder.relative(path); editable.Match(relative) {
			continue
		}
		if linked(builder.roots, path) {
			// A link on the way leads to a path of another name, which the groups below would not match.
			builder.protect(path)
			continue
		}
		builder.result.NestedFiles = append(builder.result.NestedFiles, path)
		builder.nestedFolders(filepath.Dir(path))
	}
	// These files are matched by their place, so a command could read them after moving a folder above them.
	for _, path := range slices.Concat(found.pinned, policy.Credentials()) {
		builder.nestedFolders(filepath.Dir(path))
	}
	return builder.result
}

// gitMarkerProtected reports whether the .git of a root is read-only itself: when it is missing, so a command cannot plant one, and when it is a file, because it names the Git directory of a linked work tree and a command could point Git at a folder of its own.
func gitMarkerProtected(root string) bool {
	info, err := os.Lstat(filepath.Join(root, ".git"))
	return err != nil || !info.IsDir()
}

// cutLast splits a path at its last "/".
func cutLast(path string) (string, string, bool) {
	index := strings.LastIndex(path, "/")
	if index < 0 {
		return "", path, false
	}
	return path[:index], path[index+1:], true
}

// linked reports whether a path below one of the roots is a link or passes through one.
func linked(roots []string, path string) bool {
	for current := path; !slices.Contains(roots, current) && filepath.Dir(current) != current; current = filepath.Dir(current) {
		if info, err := os.Lstat(current); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// protector collects the protections of a policy, each path once.
type protector struct {
	roots  []string
	result Protections
	seen   map[string]bool
}

// add appends a path to one of the lists unless that list has it. The kind tells the lists apart.
func (builder *protector) add(kind string, list *[]string, path string) {
	if key := kind + path; !builder.seen[key] {
		builder.seen[key] = true
		*list = append(*list, path)
	}
}

// relative is a path from the root that holds it, and whether one does.
func (builder *protector) relative(path string) (string, bool) {
	for _, root := range builder.roots {
		if relative, found := strings.CutPrefix(path, root+string(filepath.Separator)); found {
			return filepath.ToSlash(relative), true
		}
	}
	return "", false
}

// protect makes a path read-only. A symlink at the path would let a command write the file it points to, so the rule covers the resolved path.
func (builder *protector) protect(path string) {
	builder.guard(path)
	builder.add("path", &builder.result.Paths, resolveMissing(path))
}

// guard keeps the way to a path in place: it pins the existing folders and links between the root and the path, and stops commands from creating the first missing folder. A path outside every writable root is out of reach anyway.
func (builder *protector) guard(path string) {
	relative, inside := builder.relative(path)
	if !inside {
		return
	}
	current := strings.TrimSuffix(path, string(filepath.Separator)+filepath.FromSlash(relative))
	parts := strings.Split(relative, "/")
	for index, part := range parts {
		current = filepath.Join(current, part)
		last := index == len(parts)-1
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			if !last {
				builder.add("missing", &builder.result.Missing, current)
			}
			return
		}
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			builder.add("pinned", &builder.result.Pinned, current)
			target, err := filepath.EvalSymlinks(current)
			if err != nil {
				// Creating the missing target of a link gives the link its contents.
				if target, err = os.Readlink(current); err != nil {
					return
				}
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(current), target)
				}
				target = resolveMissing(target)
				builder.guard(target)
				builder.add("missing", &builder.result.Missing, target)
				return
			}
			// The resolved path holds no more links, so this ends after one more step.
			builder.guard(filepath.Join(append([]string{target}, parts[index+1:]...)...))
			return
		}
		if !last {
			builder.add("pinned", &builder.result.Pinned, current)
		}
	}
}

// nestedFolders pins a folder below a root and every folder above it, up to the root.
func (builder *protector) nestedFolders(folder string) {
	for current := folder; ; current = filepath.Dir(current) {
		if _, inside := builder.relative(current); !inside || builder.seen["pinned"+current] {
			return
		}
		builder.seen["pinned"+current] = true
		builder.result.NestedFolders = append(builder.result.NestedFolders, current)
	}
}

// ProtectedName reports whether a path that a refusal named is one that uio protects by name, at any depth, and whether sandbox.editable_paths can open it. A folder that holds protected files counts too, because a command cannot create it while it is missing.
func ProtectedName(path string) (protected, editable bool) {
	path = "/" + strings.ToLower(strings.Trim(filepath.ToSlash(path), "/")) + "/"
	names := func(paths []string) bool {
		return slices.ContainsFunc(paths, func(name string) bool {
			name = strings.ToLower(name)
			folder, _, nested := strings.Cut(name, "/")
			return strings.Contains(path, "/"+name+"/") || nested && strings.HasSuffix(path, "/"+folder+"/")
		})
	}
	if names(programFiles) {
		return true, true
	}
	return names(fixedPaths()), false
}
