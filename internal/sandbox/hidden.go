package sandbox

import (
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// BuiltinHidden are the secret files hidden from commands unless sandbox.builtin_hidden_files is false. Projects keep API keys and passwords in them, and a command that prints one would send it to the provider and into the stored conversation.
var BuiltinHidden = []string{".env", ".env.*"}

// hiddenTemplates stay visible although ".env.*" matches them, because they hold example values that commands and the model need to read.
var hiddenTemplates = []string{".env.example", ".env.sample", ".env.template", ".env.dist"}

// Hidden is the set of files commands may not read or change.
type Hidden struct {
	// Builtin hides BuiltinHidden apart from the templates, and the CredentialFiles that Git does not track. Match knows nothing of the second group, because a name does not tell whether Git tracks the file.
	Builtin bool
	// Patterns are the user's sandbox.hidden_files. A pattern without "/" matches a file or folder name anywhere; one with "/" matches a path from the root.
	Patterns []string
}

// Empty reports whether nothing is hidden.
func (hidden Hidden) Empty() bool { return !hidden.Builtin && len(hidden.Patterns) == 0 }

// All lists every pattern in force, the built-in ones first, for the model and for status.
func (hidden Hidden) All() []string {
	var patterns []string
	if hidden.Builtin {
		patterns = append(patterns, BuiltinHidden...)
	}
	return append(patterns, hidden.Patterns...)
}

// Untracked lists the patterns of the files that are hidden only when Git does not track them.
func (hidden Hidden) Untracked() []string {
	if !hidden.Builtin {
		return nil
	}
	return CredentialFiles
}

// Match reports whether a path relative to a root, with "/" between its parts, is hidden. A path below a hidden folder is hidden too. Names compare without regard to case, because the default file systems of macOS ignore it, so ".ENV" opens the same file as ".env".
func (hidden Hidden) Match(relative string) bool {
	relative = strings.ToLower(strings.Trim(relative, "/"))
	parts := strings.Split(relative, "/")
	if hidden.Builtin && !isTemplate(parts[len(parts)-1]) && matchAny(BuiltinHidden, parts) {
		return true
	}
	return matchAny(hidden.Patterns, parts)
}

// isTemplate reports whether a file name is one of the example files the built-in patterns leave visible.
func isTemplate(name string) bool {
	for _, template := range hiddenTemplates {
		if name == template {
			return true
		}
	}
	return false
}

// matchAny reports whether one of the patterns matches the path given as its lower-case parts, or a folder above it.
func matchAny(patterns []string, parts []string) bool {
	for _, pattern := range patterns {
		pattern = strings.ToLower(strings.Trim(pattern, "/"))
		if !strings.Contains(pattern, "/") {
			for _, part := range parts {
				if matched, _ := path.Match(pattern, part); matched {
					return true
				}
			}
			continue
		}
		depth := strings.Count(pattern, "/") + 1
		if depth <= len(parts) {
			if matched, _ := path.Match(pattern, strings.Join(parts[:depth], "/")); matched {
				return true
			}
		}
	}
	return false
}

// CheckHiddenPattern refuses a sandbox.hidden_files pattern that the sandbox cannot turn into a rule, so a mistake shows when the setting is saved rather than as a file that silently stays readable.
func CheckHiddenPattern(pattern string) error {
	return checkPattern("sandbox.hidden_files", pattern)
}

// checkPattern refuses a pattern that is empty, leaves the project or uses wildcards other than * and ?. The setting is named in the error.
func checkPattern(setting, pattern string) error {
	trimmed := strings.Trim(pattern, "/")
	switch {
	case trimmed == "":
		return fmt.Errorf("a %s pattern cannot be empty", setting)
	case strings.ContainsAny(trimmed, "[]\\"):
		return fmt.Errorf("%s pattern %q may use * and ? as wildcards, but not [, ] or \\", setting, pattern)
	case strings.HasPrefix(pattern, "~") || strings.Contains("/"+trimmed+"/", "/../") || strings.Contains("/"+trimmed+"/", "/./"):
		return fmt.Errorf("%s pattern %q must be a file name or a path inside the project, such as secrets.json or config/*.key", setting, pattern)
	}
	return nil
}

// DependencyFolders are folders that hold only installed packages, build or test caches, or Git's own data. They can hold many thousands of files that can be rebuilt, and a project keeps its own secrets elsewhere, so the walk for hidden files does not enter them and snapshots of a folder without Git leave them out.
var DependencyFolders = []string{
	".git", "node_modules", "vendor", "target", ".venv", "venv", "__pycache__",
	".gradle", "build", "dist",
	".tox", ".mypy_cache", ".pytest_cache", ".next", ".nuxt", ".turbo", ".zig-cache", "Pods",
}

// IgnoreRules turns the hidden patterns into gitignore rules, so a snapshot leaves out the same files the sandbox hides. The templates are rules that start with "!", which put back what an earlier rule left out, so they stay in the snapshot and can be undone.
func (hidden Hidden) IgnoreRules() []string {
	var rules []string
	if hidden.Builtin {
		for _, pattern := range BuiltinHidden {
			rules = append(rules, caseless(pattern))
		}
		for _, template := range hiddenTemplates {
			rules = append(rules, "!"+caseless(template))
		}
	}
	for _, pattern := range hidden.Patterns {
		trimmed := caseless(strings.Trim(pattern, "/"))
		// In gitignore, a rule with "/" inside already starts at the root, as a hidden pattern with "/" does; the leading "/" makes that explicit.
		if strings.Contains(trimmed, "/") {
			trimmed = "/" + trimmed
		}
		rules = append(rules, trimmed)
	}
	return rules
}

// caseless writes each letter of a pattern as a bracket of both its cases, such as "[eE][nN][vV]". Match ignores case, and Git compares case on a case-sensitive file system, so without this a file named ".ENV" would be hidden from commands but still copied into the snapshot store. A hidden pattern holds no brackets of its own (see CheckHiddenPattern), so the result is a valid gitignore rule.
func caseless(pattern string) string {
	var rule strings.Builder
	for _, character := range pattern {
		lower, upper := unicode.ToLower(character), unicode.ToUpper(character)
		if lower == upper {
			rule.WriteRune(character)
			continue
		}
		rule.WriteString("[" + string(lower) + string(upper) + "]")
	}
	return rule.String()
}

// FindHidden walks the roots and returns every existing file or folder the patterns hide, so a caller that needs the files themselves does not have to match patterns. A hidden folder is returned whole, without what is inside it.
func FindHidden(roots []string, hidden Hidden) []string {
	if hidden.Empty() {
		return nil
	}
	return discover(roots, hidden).hidden
}

// discovery is what one walk of the writable roots finds. The project can be large, so everything that needs its files is collected at once.
type discovery struct {
	// hidden are the files and folders that the hidden patterns match.
	hidden []string
	// pinned are the hidden ones among them that a pattern with "/" matches by their place, so a command could read them after moving a folder above them.
	pinned []string
	// repositories are the folders below a root that hold a repository or the .git file of a submodule, and protected the other paths below a root that uio protects by name.
	repositories []string
	protected    []string
	// credentials are the files whose name is one of CredentialFiles, before Git is asked which of them it tracks.
	credentials []string
	// packages are the names of the files that show which package managers the project uses, each name once.
	packages []string
}

// discover walks the roots. It does not enter dependency folders, so what lies in them is only covered by the rules that match names.
func discover(roots []string, hidden Hidden) discovery {
	var found discovery
	named := Hidden{Builtin: hidden.Builtin, Patterns: slices.DeleteFunc(slices.Clone(hidden.Patterns), func(pattern string) bool { return strings.Contains(strings.Trim(pattern, "/"), "/") })}
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || path == root {
				return nil //nolint:nilerr // an unreadable entry cannot leak content, so the walk skips it and goes on
			}
			relative := filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))
			if hidden.Match(relative) {
				found.hidden = append(found.hidden, path)
				if !named.Match(relative) {
					found.pinned = append(found.pinned, path)
				}
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if folder := filepath.Dir(path); folder != root {
				name := strings.ToLower(entry.Name())
				if name == ".git" {
					found.repositories = append(found.repositories, folder)
				}
				for _, protected := range nestedPaths[name] {
					found.protected = append(found.protected, filepath.Join(folder, filepath.FromSlash(protected)))
				}
			}
			if hidden.Builtin && !entry.IsDir() && CredentialName(entry.Name()) {
				found.credentials = append(found.credentials, path)
			}
			if name := entry.Name(); !entry.IsDir() && usesPackageManager(name) && !slices.Contains(found.packages, name) {
				found.packages = append(found.packages, name)
			}
			if entry.IsDir() && slices.Contains(DependencyFolders, entry.Name()) {
				return filepath.SkipDir
			}
			return nil
		})
	}
	return found
}
