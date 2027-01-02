package sandbox

import (
	"os"
	"path/filepath"
	"slices"
)

// ProjectRoot is the Git work tree around directory, so a command run from a subfolder can still change the rest of the project, or directory itself outside Git. A repository in the home folder or above it does not count for a folder further down, because it would make every folder of the user part of one project; IgnoredRepository names it.
func ProjectRoot(directory string) (string, error) {
	root, _, err := projectRoot(directory)
	return root, err
}

// IgnoredRepository is the folder whose .git ProjectRoot ignored for directory because it holds the home folder, or empty when it ignored none.
func IgnoredRepository(directory string) string {
	_, ignored, _ := projectRoot(directory)
	return ignored
}

// projectRoot finds the root of a project and the first repository it ignored on the way, for ProjectRoot and IgnoredRepository.
func projectRoot(directory string) (string, string, error) {
	resolved, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return "", "", err
	}
	home, _ := os.UserHomeDir()
	ignored := ""
	for candidate := resolved; ; candidate = filepath.Dir(candidate) {
		if _, err := os.Lstat(filepath.Join(candidate, ".git")); err == nil {
			if candidate == resolved || !containsHome(candidate, home) {
				return candidate, ignored, nil
			}
			if ignored == "" {
				ignored = candidate
			}
		}
		if filepath.Dir(candidate) == candidate {
			return resolved, ignored, nil
		}
	}
}

// containsHome reports whether folder is the home folder, a folder above it, or /. It compares the folders themselves instead of their names, because macOS opens the same folder under other capitals and through /System/Volumes/Data.
func containsHome(folder, home string) bool {
	if filepath.Dir(folder) == folder {
		return true
	}
	info, err := os.Stat(folder)
	if err != nil || home == "" {
		return false
	}
	resolved, err := filepath.EvalSymlinks(home)
	if err != nil {
		resolved = filepath.Clean(home)
	}
	for ancestor := resolved; ; ancestor = filepath.Dir(ancestor) {
		if other, err := os.Stat(ancestor); err == nil && os.SameFile(info, other) {
			return true
		}
		if filepath.Dir(ancestor) == ancestor {
			return false
		}
	}
}

// RootError is why a project root is refused. It reads as a cause: "commands cannot run, because ...".
type RootError struct{ message string }

// Error is the cause of the refusal.
func (problem *RootError) Error() string { return problem.message }

// checkRoot refuses a project root that would put the user's private files or uio's own data within reach of commands.
func checkRoot(root string, options Options) error {
	home, _ := os.UserHomeDir()
	if containsHome(root, home) {
		return &RootError{"the project folder " + root + " is your home folder or contains it, so commands could reach your keys and private files; start uio in a subfolder"}
	}
	for _, folder := range privateFolders(options) {
		if pathWithin(root, folder) && !slices.ContainsFunc(skillFolders(options), func(skills string) bool { return pathWithin(root, skills) }) {
			return &RootError{"the project folder is inside uio's own data or settings folder, which commands may not reach; start uio in another folder"}
		}
	}
	return nil
}

// privateFolders are uio's data and settings folders, resolved, and the file a linked settings file points to. They hold every conversation, the sign-in and the settings that turn the sandbox off, so no setting opens them to commands.
func privateFolders(options Options) []string {
	var folders []string
	add := func(path string) {
		if resolved := resolveMissing(path); !slices.Contains(folders, resolved) {
			folders = append(folders, resolved)
		}
	}
	if options.DataDirectory != "" {
		add(options.DataDirectory)
	}
	if options.SettingsDirectory != "" {
		add(options.SettingsDirectory)
		// People who keep their settings in a dotfiles repository link the file or the folder to it.
		add(filepath.Join(options.SettingsDirectory, "config.toml"))
	}
	return slices.DeleteFunc(folders, func(folder string) bool {
		return slices.ContainsFunc(folders, func(other string) bool { return folder != other && pathWithin(folder, other) })
	})
}

// skillFolders is the folder of global skills below the settings folder, resolved, or nothing when it does not exist. The model reads global skills by path, so this part of the settings folder stays readable.
func skillFolders(options Options) []string {
	if options.SettingsDirectory == "" || options.withoutSkills {
		return nil
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(options.SettingsDirectory, "skills"))
	if err != nil {
		return nil
	}
	return []string{resolved}
}
