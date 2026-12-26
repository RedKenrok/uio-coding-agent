package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// gitFacts is what the user's Git configuration, as Git sees it in the project, means for commands. It is read once in one process for each repository, because each process costs several milliseconds.
type gitFacts struct {
	// identity passes the user's Git name and email as environment variables, because the user's Git configuration is not readable inside the sandbox.
	identity []string
	// protected are the hook folder and the configuration files that Git reads from outside the .git folder. Those outside the writable roots are included too; no rule is needed for them, but none does harm.
	protected []string
	// gaps name what cannot be protected.
	gaps []string
	// unreadable name the repositories whose configuration Git could not read, so a custom hook folder is not known.
	unreadable []string
}

// repositoryVariables point Git at one repository. uio started from a Git hook inherits them, and they would make every command here read that repository instead.
var repositoryVariables = []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_PREFIX", "GIT_NAMESPACE"}

// gitCommand prepares a Git command that uio runs itself, outside the sandbox, in a folder that commands can change. A file system monitor and hooks are turned off, because Git would start the programs that the repository's configuration names for them.
func gitCommand(folder string, arguments ...string) *exec.Cmd {
	command := exec.Command("git", append([]string{"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}, arguments...)...)
	command.Dir = folder
	command.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return slices.Contains(repositoryVariables, name)
	})
	return command
}

// readGitFacts reads the Git configuration of the project, the first root, and of the other roots that are repositories. Everything is empty when Git is missing.
func readGitFacts(roots []string) gitFacts {
	var facts gitFacts
	for index, root := range roots {
		if _, err := os.Lstat(filepath.Join(root, ".git")); err != nil && index > 0 {
			continue
		}
		command := gitCommand(root, "config", "--list", "--show-origin", "-z")
		output, err := command.Output()
		if err != nil && !errors.Is(err, exec.ErrNotFound) {
			facts.unreadable = append(facts.unreadable, "Git cannot read the configuration of "+root+", so commands can change its Git hooks if core.hooksPath names another folder")
		}
		entries := parseGitConfiguration(string(output))
		if index == 0 {
			facts.identity = gitIdentity(entries)
		}
		facts.addProtected(root, roots, entries)
	}
	return facts
}

// gitEntry is one value of the Git configuration and the file it comes from, which is empty for a value from elsewhere.
type gitEntry struct{ file, key, value string }

// parseGitConfiguration splits the output of "git config --list --show-origin -z": an origin, then a key and its value on separate lines, each ended by a null byte. Git writes the section and the last part of a key in lower case.
func parseGitConfiguration(output string) []gitEntry {
	fields := strings.Split(output, "\x00")
	var entries []gitEntry
	for index := 0; index+1 < len(fields); index += 2 {
		file, _ := strings.CutPrefix(fields[index], "file:")
		if file == fields[index] {
			file = ""
		}
		key, value, _ := strings.Cut(fields[index+1], "\n")
		entries = append(entries, gitEntry{file: file, key: key, value: value})
	}
	return entries
}

// gitIdentity turns the configured name and email into the variables that Git reads for the author and the committer.
func gitIdentity(entries []gitEntry) []string {
	var variables []string
	for _, setting := range [][2]string{{"user.name", "GIT_AUTHOR_NAME"}, {"user.email", "GIT_AUTHOR_EMAIL"}, {"user.name", "GIT_COMMITTER_NAME"}, {"user.email", "GIT_COMMITTER_EMAIL"}} {
		if value := lastValue(entries, setting[0]); value != "" {
			variables = append(variables, setting[1]+"="+value)
		}
	}
	return variables
}

// lastValue is the value of a key that Git uses: the last one, or empty when the key is not set.
func lastValue(entries []gitEntry, key string) string {
	value := ""
	for _, entry := range entries {
		// uio turns hooks off for its own command, and that value comes from no file.
		if entry.key == key && entry.file != "" {
			value = entry.value
		}
	}
	return value
}

// addProtected adds the files that make up the configuration, those that an include names although its condition does not hold now or the file does not exist yet, and the folder that core.hooksPath names.
func (facts *gitFacts) addProtected(root string, roots []string, entries []gitEntry) {
	add := func(path string) {
		if path = filepath.Clean(path); !slices.Contains(facts.protected, path) {
			facts.protected = append(facts.protected, path)
		}
	}
	for _, entry := range entries {
		if entry.file == "" {
			continue
		}
		file := absolutePath(root, entry.file)
		add(file)
		if entry.key == "include.path" || strings.HasPrefix(entry.key, "includeif.") && strings.HasSuffix(entry.key, ".path") {
			add(absolutePath(filepath.Dir(file), entry.value))
		}
	}
	hooks := lastValue(entries, "core.hookspath")
	if hooks == "" {
		return
	}
	// Git resolves a relative hook folder from the work tree.
	folder := resolveMissing(absolutePath(root, hooks))
	for _, writable := range roots {
		if pathWithin(writable, folder) {
			facts.gaps = append(facts.gaps, "core.hooksPath names "+folder+", which holds the whole project, so commands can write Git hooks there")
			return
		}
	}
	add(folder)
}

// absolutePath reads a path from the Git configuration: absolute, below the home folder with "~/", or relative to folder.
func absolutePath(folder, path string) string {
	if rest, found := strings.CutPrefix(path, "~/"); found {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return filepath.Join(folder, path)
}
