package sandbox

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/packagecache"
)

// packageManager is a package manager whose downloads uio copies to the private home, because it cannot read a second cache. A package manager that can, such as Maven, gets the user's folder through its own settings instead. Add a row only when a measurement shows that a command then works without network, or saves real time or space.
type packageManager struct {
	// projectFiles are the names of the files that show that a project uses it.
	projectFiles []string
	// folder is the place of the downloads below the home folder, the same in the private home, and parts are the folders in it that are copied, in that order. A part that refers to another one comes after it.
	folder string
	parts  []string
	// elsewhere are the variables that put the downloads in another place. With one of them, nothing is copied.
	elsewhere []string
	// offline are the variables that make the package manager use its downloads without asking the network. Without them, npm tries for more than a minute.
	offline []string
}

// packageManagers are the package managers whose downloads are copied. Without network, npm cannot look for known vulnerabilities and would still report that it found none, so an install does not look for them then. Cargo unpacks a package again when its source folder is missing, so that folder is not copied: half a copy would look complete.
var packageManagers = []packageManager{
	{projectFiles: []string{"package-lock.json", "npm-shrinkwrap.json"}, folder: ".npm/_cacache", parts: []string{"content-v2", "index-v5"}, elsewhere: []string{"npm_config_cache"}, offline: []string{"npm_config_offline=true", "npm_config_audit=false"}},
	{projectFiles: []string{"Cargo.toml"}, folder: ".cargo/registry", parts: []string{"cache", "index"}, elsewhere: []string{"CARGO_HOME"}, offline: []string{"CARGO_NET_OFFLINE=true"}},
}

// IdleCacheAge is how long a project may go without a turn before cleanup removes its private caches. It is the time after which Go removes a build result that nothing used.
const IdleCacheAge = 5 * 24 * time.Hour

// idleCaches are the folders in a private home that uio fills from the user's own caches or that a build fills again.
var idleCaches = []string{"Library/Caches/go-build", ".npm/_cacache", ".cargo/registry"}

// usesPackageManager reports whether a file with this name shows that a project uses one of the package managers.
func usesPackageManager(name string) bool {
	return slices.ContainsFunc(packageManagers, func(manager packageManager) bool { return slices.Contains(manager.projectFiles, name) })
}

// Prepare copies the user's downloads of the package managers that the project uses to the private home. It works once for each run and returns when the copy is complete, so it belongs right before the first command. The end of ctx stops the copy. A failure leaves the package manager with what the private home holds already.
func (policy Policy) Prepare(ctx context.Context) {
	if policy.prepare != nil {
		policy.prepare(ctx)
	}
}

// copyPackages runs the copies of Prepare in the sandbox, with the helper in internal/packagecache.
func (policy Policy) copyPackages(ctx context.Context, executable, home string) {
	if executable == "" || home == "" {
		return
	}
	var script []string
	for _, manager := range packageManagers {
		if !slices.ContainsFunc(policy.found().packages, func(name string) bool { return slices.Contains(manager.projectFiles, name) }) {
			continue
		}
		if slices.ContainsFunc(manager.elsewhere, func(name string) bool { return hasVariable(policy.Env, name) }) {
			continue
		}
		source := filepath.Join(home, filepath.FromSlash(manager.folder))
		if information, err := os.Stat(source); err != nil || !information.IsDir() {
			continue
		}
		words := append([]string{executable, packagecache.Command, source, filepath.Join(policy.Home, filepath.FromSlash(manager.folder))}, manager.parts...)
		for index, word := range words {
			words[index] = quoteForShell(word)
		}
		script = append(script, strings.Join(words, " "))
	}
	if len(script) == 0 {
		return
	}
	arguments := Wrap(policy, strings.Join(script, "; "))
	command := exec.CommandContext(ctx, arguments[0], arguments[1:]...)
	command.Dir, command.Env = policy.Home, policy.Env
	// The commands still work without the copy, as far as the network allows.
	_ = command.Run()
}

// quoteForShell writes a word so that a shell reads it unchanged.
func quoteForShell(word string) string {
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}

// offlineVariables tells the package managers that there is no network, so they use their downloads, or say at once that a package is missing. A local port can lead to a registry of the user, so the variables are left out then. A value that sandbox.pass_env forwards stays.
func offlineVariables(variables []string, policy Policy) []string {
	if policy.Network != NetworkOff || len(policy.AllowLocalhostPorts) > 0 {
		return variables
	}
	for _, manager := range packageManagers {
		for _, variable := range manager.offline {
			if name, _, _ := strings.Cut(variable, "="); !hasVariable(variables, name) {
				variables = append(variables, variable)
			}
		}
	}
	return variables
}

// hasVariable reports whether the list holds a value for a variable, whatever the case of its name, because npm reads its variables that way.
func hasVariable(variables []string, name string) bool {
	return slices.ContainsFunc(variables, func(variable string) bool {
		existing, value, _ := strings.Cut(variable, "=")
		return value != "" && strings.EqualFold(existing, name)
	})
}

// IdleCache is a cache in the private home of a project that had no turn for some time.
type IdleCache struct {
	home, name string
}

// Path is the folder of the cache.
func (cache IdleCache) Path() string {
	return filepath.Join(cache.home, filepath.FromSlash(cache.name))
}

// IdleCaches lists the caches of the projects below workDirectories that are not in active, the working directories with a recent turn or a run.
func IdleCaches(dataDirectory string, workDirectories, active []string) []IdleCache {
	skip := usedProjects(dataDirectory, active)
	var idle []IdleCache
	for folder := range usedProjects(dataDirectory, workDirectories) {
		if skip[folder] {
			continue
		}
		home := filepath.Join(folder, "home")
		root, err := openHome(home)
		if err != nil {
			continue
		}
		for _, name := range idleCaches {
			if information, err := root.Lstat(filepath.FromSlash(name)); err == nil && information.IsDir() {
				idle = append(idle, IdleCache{home, name})
			}
		}
		_ = root.Close()
	}
	slices.SortFunc(idle, func(first, second IdleCache) int { return strings.Compare(first.Path(), second.Path()) })
	return idle
}

// Remove deletes the cache. Commands can write in the private home, so the folder is opened as a root: a link that a command left there cannot lead the removal to another place. The cache first gets another name, so a run that starts now makes a new one instead of losing files one by one.
func (cache IdleCache) Remove() error {
	root, err := openHome(cache.home)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	// macOS moves a folder to another parent only when the folder itself is writable.
	_ = root.Chmod(filepath.FromSlash(cache.name), 0o700)
	if err = root.Rename(filepath.FromSlash(cache.name), removedCache); err != nil {
		// An interrupted removal can have left its folder behind.
		_ = removeWithin(root, removedCache)
		if err = root.Rename(filepath.FromSlash(cache.name), removedCache); err != nil {
			return err
		}
	}
	return removeWithin(root, removedCache)
}

// removedCache is the name in the private home of a cache that is being removed.
const removedCache = ".uio-removed"

// openHome opens a private home as a root, from the folder of its project, where commands cannot write.
func openHome(home string) (*os.Root, error) {
	project, err := os.OpenRoot(filepath.Dir(home))
	if err != nil {
		return nil, err
	}
	defer func() { _ = project.Close() }()
	return project.OpenRoot(filepath.Base(home))
}

// removeWithin deletes a folder below a root. As in Remove, a failed removal makes every folder writable and tries again.
func removeWithin(root *os.Root, name string) error {
	if root.RemoveAll(name) == nil {
		return nil
	}
	_ = fs.WalkDir(root.FS(), name, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			_ = root.Chmod(path, 0o700)
		}
		return nil
	})
	return root.RemoveAll(name)
}
