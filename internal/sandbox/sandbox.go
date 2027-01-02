// Package sandbox limits what the commands of a run can reach. A Policy describes the limits, and Wrap enforces them with Seatbelt, the sandbox that macOS uses for its own services.
package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/gocache"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// NetworkMode is whether commands may use the network.
type NetworkMode int

// The network modes. Off is the default, because a manipulated command that wants to send data out then finds no way to do it.
const (
	NetworkOff NetworkMode = iota
	// NetworkProxy lets commands reach only the uio network proxy on the loopback address, which lets through only allowed hosts.
	NetworkProxy
	NetworkOn
)

// ParseNetwork reads a network mode as sandbox.network gives it: off, proxy or on. 0, false, 1 and true are accepted for off and on, because a settings file may write the mode as a Boolean. Every reader of a mode goes through here, so the setting and the check of a delegated uio cannot disagree about a value.
func ParseNetwork(text string) (NetworkMode, error) {
	switch text {
	case "off", "0", "false":
		return NetworkOff, nil
	case "proxy":
		return NetworkProxy, nil
	case "on", "1", "true":
		return NetworkOn, nil
	}
	return NetworkOff, fmt.Errorf("invalid network mode %q; use off, proxy or on", text)
}

// String is the sandbox.network value of a mode.
func (mode NetworkMode) String() string {
	return [...]string{"off", "proxy", "on"}[mode]
}

// Policy is what the commands of a run may reach. Every path is absolute with symlinks resolved, because the operating system checks the real path a command opens.
type Policy struct {
	// Root is the project the run works in: the Git work tree around the working directory, or the working directory outside Git.
	Root string
	// ReadRoots may be read and executed. WriteRoots may also be changed, and are readable too.
	ReadRoots  []string
	WriteRoots []string
	// LeftOut are the folders that commands normally can read, but that a link puts out of reach.
	LeftOut []LeftOut
	// GitDirectories are the Git directories of the project, which are read-only. GitWritable are the parts of them that a normal Git workflow writes, which stay writable.
	GitDirectories []string
	GitWritable    []string
	// GitReadable are the Git directories outside the project that belong to it, as for a linked work tree or a submodule, which commands may read.
	GitReadable []string
	// Private are uio's own data and settings folders, which stay out of reach whatever the other lists say. PrivateReadable and PrivateWritable are the parts of them that commands use: the uio links, the output of the run, the global skills, and the private home and temporary folder.
	Private         []string
	PrivateReadable []string
	PrivateWritable []string
	// Hidden are the secret files commands may not read or change, below each of HiddenRoots: the project and the extra writable paths.
	Hidden      Hidden
	HiddenRoots []string
	// ProtectedPatterns are the user's sandbox.protected_paths, which stay read-only below each of HiddenRoots, with the pattern rules of Hidden.
	ProtectedPatterns []string
	// found walks the writable roots once, when the first command needs it, so runs that only answer pay for no walk. facts reads the Git configuration once, and protections derives from both what stays read-only.
	found       func() discovery
	credentials func() []string
	facts       func() gitFacts
	protections func() Protections
	// prepare is the work of Prepare, done once.
	prepare func(context.Context)
	Network NetworkMode
	// ProxyPort is the port of the network proxy on 127.0.0.1 in the proxy mode.
	ProxyPort int
	// AllowLocalhostPorts are loopback TCP ports commands may reach even when Network is off or proxy.
	AllowLocalhostPorts []int
	// Home and Temporary are the private HOME and TMPDIR of the commands. Temporary belongs to one run, and the run removes it when it ends.
	Home      string
	Temporary string
	// TemporaryLink is the short path to Temporary that commands get as TMPDIR, or empty when they get the path itself.
	TemporaryLink string
	// SystemTemporary names the project's own folder in the temporary folder that macOS keeps for each user. Some programs use that place whatever TMPDIR says, such as Java and Apple's developer tools: make, clang, git and others in /usr/bin look up in a cache there which program to start. In the shared cache, a command could change what the user's own make starts, so commands get a folder with a cache of their own.
	SystemTemporary string
	// Env is the environment of a command, apart from the Git identity that Environment adds and the variables the Bash tool adds for each call.
	Env []string
}

// ReadOnly is the policy with the project and the extra writable paths made read-only, for commands that may observe a run but not change it, such as the after_run hooks. Only the private home and temporary folder stay writable. The rules that keep parts of a writable root read-only are dropped, because nothing below the project can be written at all; GitWritable in particular would otherwise allow writes into the Git directory.
func (policy Policy) ReadOnly() Policy {
	readOnly := policy
	readOnly.WriteRoots = []string{policy.Home, policy.Temporary}
	readOnly.ReadRoots = slices.Clip(policy.ReadRoots)
	for _, root := range policy.WriteRoots {
		if root != policy.Home && root != policy.Temporary && !slices.Contains(readOnly.ReadRoots, root) {
			readOnly.ReadRoots = append(readOnly.ReadRoots, root)
		}
	}
	readOnly.protections, readOnly.ProtectedPatterns, readOnly.GitWritable = nil, nil, nil
	readOnly.PrivateWritable = readOnly.WriteRoots
	readOnly.PrivateReadable = slices.Concat(policy.PrivateReadable, policy.PrivateWritable)
	return readOnly
}

// Environment is the whole environment of a command, apart from the variables the Bash tool adds for each call. Reading the Git configuration starts a Git process, which costs several milliseconds, so it waits for the first command instead of delaying every run, many of which run no command at all.
func (policy Policy) Environment() []string {
	if policy.facts == nil {
		return policy.Env
	}
	return append(slices.Clip(policy.Env), policy.facts().identity...)
}

// UnreadableGit names the repositories whose configuration Git cannot read, so that commands could change a custom hook folder. Like Environment, it waits for the first command.
func (policy Policy) UnreadableGit() []string {
	if policy.facts == nil {
		return nil
	}
	return policy.facts().unreadable
}

// NetworkOn reports whether commands may use the network.
func (policy Policy) NetworkOn() bool { return policy.Network == NetworkOn }

// Status is whether this system can enforce a policy.
type Status struct {
	// Problem is empty when the sandbox can run. Otherwise it names the cause, and tool calls are refused instead of running without the sandbox.
	Problem string
	// Gaps name the parts of the policy this system cannot enforce while the rest still runs.
	Gaps []string
}

// State is what "uio status" and "uio doctor" report about the shell sandbox.
type State struct {
	Enabled bool   `json:"enabled"`
	Network string `json:"network"`
	// Problem is why the sandbox cannot run here, so tool calls are refused, or null when it can; Gaps are the rules this system cannot enforce while the rest runs.
	Problem string   `json:"-"`
	Gaps    []string `json:"gaps"`
	// Hidden are the patterns of the secret files commands may not read or change.
	Hidden []string `json:"hidden_files"`
	// HiddenUntracked are the patterns of the files that are hidden only when Git does not track them.
	HiddenUntracked []string `json:"hidden_untracked_files"`
	// Protected and Editable are the patterns of sandbox.protected_paths and sandbox.editable_paths.
	Protected []string `json:"protected_paths"`
	Editable  []string `json:"editable_paths"`
}

// MarshalJSON writes the state with problem as null when the sandbox can run, so every member is always present.
func (state State) MarshalJSON() ([]byte, error) {
	type plain State
	var problem *string
	if state.Problem != "" {
		problem = &state.Problem
	}
	return json.Marshal(struct {
		plain
		Problem *string `json:"problem"`
	}{plain(state), problem})
}

// Describe checks the sandbox that a run with these options would get. It only checks when the sandbox is on, because otherwise no command needs it.
func Describe(enabled bool, options Options) State {
	state := State{Enabled: enabled, Network: options.Network.String(), Gaps: []string{}, Hidden: []string{}, HiddenUntracked: []string{}, Protected: []string{}, Editable: []string{}}
	if enabled {
		state.Hidden = append(state.Hidden, options.Hidden.All()...)
		state.HiddenUntracked = append(state.HiddenUntracked, options.Hidden.Untracked()...)
		state.Protected = append(state.Protected, options.ProtectedPatterns...)
		state.Editable = append(state.Editable, options.EditablePatterns...)
		status := Check()
		// Build refuses the same roots, so a person sees the reason before a run fails on it.
		if root, err := ProjectRoot(options.WorkingDirectory); status.Problem == "" && err == nil {
			if err = checkRoot(root, options); err == nil {
				_, _, err = extraPaths([]string{root}, options)
			}
			if err != nil {
				status.Problem = err.Error()
			} else {
				facts := readGitFacts([]string{root})
				status.Gaps = append(append(status.Gaps, facts.gaps...), facts.unreadable...)
			}
		}
		state.Problem = status.Problem
		state.Gaps = append(state.Gaps, status.Gaps...)
	}
	return state
}

// Short is the state in a few words for a person, such as "on, network off".
func (state State) Short() string {
	switch {
	case !state.Enabled:
		return "off"
	case state.Problem != "":
		return "on, but unavailable: " + state.Problem
	}
	return "on, network " + state.Network
}

// Summary is Short followed by the file patterns that the sandbox hides, protects or lets commands change.
func (state State) Summary() string {
	summary := state.Short()
	if !state.Enabled || state.Problem != "" {
		return summary
	}
	if len(state.Hidden) > 0 {
		summary += ", hides " + strings.Join(state.Hidden, ", ")
	}
	if len(state.HiddenUntracked) > 0 {
		summary += ", hides when untracked " + strings.Join(state.HiddenUntracked, ", ")
	}
	if len(state.Protected) > 0 {
		summary += ", protects " + strings.Join(state.Protected, ", ")
	}
	if len(state.Editable) > 0 {
		summary += ", can change " + strings.Join(state.Editable, ", ")
	}
	return summary
}

// Options are the facts Build needs about a run.
type Options struct {
	// WorkingDirectory is the run's pinned working directory.
	WorkingDirectory string
	// DataDirectory is uio's data directory. The private homes and temporary folders live below it, while the rest of it stays out of reach.
	DataDirectory string
	// SettingsDirectory is uio's own settings folder, which stays out of reach apart from its skills folder. Empty when it cannot be determined.
	SettingsDirectory string
	// Run names the run's temporary folder.
	Run string
	// Output is the folder with the whole output of the run's commands, which commands may read but not change. Empty when the run keeps none.
	Output string
	// Executable is the uio binary and LinkDirectory the folder of its apply_patch links; commands must be able to run both.
	Executable    string
	LinkDirectory string
	Network       NetworkMode
	// ProxyPort is the port of the run's network proxy, in the proxy mode.
	ProxyPort int
	// AllowLocalhostPorts are loopback TCP ports commands may reach even when Network is off or proxy.
	AllowLocalhostPorts []int
	// PassEnv are environment variable names or glob patterns forwarded from uio's environment into sandboxed commands.
	PassEnv []string
	// UserPassEnvExact are exact variable names explicitly listed in the user's own settings (never globs or project files), which may forward non-provider credential-like variables.
	UserPassEnvExact []string
	// ProviderKeyEnvs are provider api_key_env names that must never be forwarded into sandboxed commands.
	ProviderKeyEnvs []string
	// ReadPaths and WritePaths are the user's extra paths, absolute, from sandbox.read_paths and sandbox.write_paths.
	ReadPaths  []string
	WritePaths []string
	// Reach are the folders that the project must lie in, for a uio that a sandboxed command started: what that command could change itself. Nil allows any project.
	Reach []string
	// OtherProjects lists the folders that the commands of other runs could change. They could have placed a link on the way to a path of this policy. Nil checks only the folders of this run.
	OtherProjects func() []string
	// withoutSkills leaves the global skills out of reach, which Build sets when commands could have changed the way to them.
	withoutSkills bool
	// Hidden are the files commands may not read or change, from sandbox.hidden_files and sandbox.builtin_hidden_files.
	Hidden Hidden
	// ProtectedPatterns add files and folders that commands may not change, from sandbox.protected_paths. EditablePatterns let commands change files that uio protects by default, from sandbox.editable_paths.
	ProtectedPatterns []string
	EditablePatterns  []string
}

// toolchainFolders are the folders below the home folder that compilers, package managers and their caches use. They are readable, while the rest of the home folder, with its keys and credentials, is not. A folder is only added when it exists. A folder that also holds credentials or private source code is listed part by part. ~/.m2/settings.xml, ~/.gradle/gradle.properties, ~/.composer/auth.json, ~/.nuget/NuGet, ~/.cargo/credentials.toml, ~/.opam/plugins and ~/.local/share/uv/credentials hold registry tokens, ~/.dotnet/corefx holds private keys, ~/go/src holds source code, ~/.npm/_logs holds command lines, and ~/.cache holds tokens such as huggingface/token. The Gradle caches also hold the key of stored build configurations, so only the downloaded modules are readable.
var toolchainFolders = []string{
	".cargo/bin", ".cargo/registry", ".cargo/git", ".cargo/config.toml", ".cargo/config", ".rustup", "go/bin", "go/pkg", ".npm/_cacache", ".npm/_npx", ".nvm", ".pyenv", ".rbenv", ".local/bin", ".local/share/mise", ".bun", ".deno", ".sdkman",
	".asdf", ".volta", ".fnm", ".local/share/uv/python", ".local/share/uv/tools", ".local/share/pnpm", ".pnpm-store", "Library/pnpm",
	".gradle/caches/modules-2", ".gradle/wrapper", ".gradle/jdks", ".m2/repository", ".m2/wrapper", ".composer/cache", ".composer/vendor", ".nuget/packages",
	".dotnet/dotnet", ".dotnet/sdk", ".dotnet/shared", ".dotnet/host", ".dotnet/packs", ".dotnet/sdk-manifests", ".dotnet/templates", ".dotnet/tools", ".dotnet/toolResolverCache", ".dotnet/metadata",
	".nix-profile", ".ghcup", ".zig",
	".cache/go-build", ".cache/golangci-lint", ".cache/pip", ".cache/uv", ".cache/pypoetry", ".cache/pre-commit", ".cache/yarn",
	".cache/pnpm", ".cache/node-gyp", ".cache/ms-playwright", ".cache/deno", ".cache/bazel", ".cache/sccache", ".cache/mise",
	"Library/Caches/go-build", "Library/Caches/golangci-lint", "Library/Caches/pip", "Library/Caches/pypoetry", "Library/Caches/Yarn",
	"Library/Caches/pnpm", "Library/Caches/node-gyp", "Library/Caches/ms-playwright", "Library/Caches/deno", "Library/Caches/Homebrew",
	"Library/Caches/bazel", "Library/Caches/Mozilla.sccache", "Library/Caches/mise",
}

// passedVariables are the base variables of uio's own environment that commands get (PATH is filtered to readable sandbox folders separately).
var passedVariables = []string{"LANG", "LC_ALL", "LC_CTYPE", "USER", "LOGNAME", "SHELL", "TZ"}

// defaultToolchainVariables are non-secret toolchain variables passed into sandboxed commands when set in uio's environment.
var defaultToolchainVariables = []string{
	"VIRTUAL_ENV", "CONDA_PREFIX", "SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "REQUESTS_CA_BUNDLE",
	"CC", "CXX", "PKG_CONFIG_PATH", "JAVA_HOME", "CARGO_HOME", "RUSTUP_HOME", "VOLTA_HOME", "ASDF_DATA_DIR", "MISE_DATA_DIR", "NIX_SSL_CERT_FILE", "NIX_PROFILES",
}

// toolchainHomes are the variables of the version managers whose small starter programs look for the real toolchain below HOME, with their default folders there. Commands get a private HOME, so without the variable a starter finds no toolchain.
var toolchainHomes = []struct{ variable, folder string }{
	{"RUSTUP_HOME", ".rustup"}, {"VOLTA_HOME", ".volta"}, {"ASDF_DATA_DIR", ".asdf"}, {"MISE_DATA_DIR", ".local/share/mise"},
}

// builtinProviderKeys are the built-in provider credential variable names that sandbox.pass_env must never forward.
var builtinProviderKeys = []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "OPENROUTER_API_KEY"}

// Build makes the policy of a run and creates its private home and temporary folder.
func Build(options Options) (Policy, error) {
	root, err := ProjectRoot(options.WorkingDirectory)
	if err != nil {
		return Policy{}, err
	}
	if err = checkRoot(root, options); err != nil {
		return Policy{}, err
	}
	// The command that started this uio can replace a folder by a link at any moment, so the check is on the resolved root that the policy uses.
	if options.Reach != nil && !Inside(root, options.Reach) {
		return Policy{}, &RootError{"the project folder " + root + " is outside the folders that the run which started this subagent can change"}
	}
	project := ProjectFolder(options.DataDirectory, root)
	policy := Policy{Root: root, Home: filepath.Join(project, "home"), Temporary: filepath.Join(project, "tmp", options.Run), SystemTemporary: "uio-" + filepath.Base(project)}
	for _, folder := range []string{policy.Home, policy.Temporary} {
		if err = os.MkdirAll(folder, 0o700); err != nil {
			return Policy{}, err
		}
	}
	for _, folder := range []*string{&policy.Home, &policy.Temporary} {
		// Commands write in these folders, so a link in the place of one was not made by uio, and following it would open what it leads to.
		if information, err := os.Lstat(*folder); err != nil {
			return Policy{}, err
		} else if !information.IsDir() {
			return Policy{}, fmt.Errorf("%s is a link instead of a folder; remove it and try again", *folder)
		}
		if *folder, err = filepath.EvalSymlinks(*folder); err != nil {
			return Policy{}, err
		}
	}
	policy.Network = options.Network
	if policy.Network == NetworkProxy {
		policy.ProxyPort = options.ProxyPort
	}
	if len(options.AllowLocalhostPorts) > 0 {
		ports := slices.Clone(options.AllowLocalhostPorts)
		slices.Sort(ports)
		policy.AllowLocalhostPorts = slices.Compact(ports)
	}
	policy.WriteRoots = []string{root, policy.Home, policy.Temporary}
	policy.Hidden, policy.HiddenRoots = options.Hidden, []string{root}
	// A rule for a path that does not exist would let commands create it, so it is skipped.
	extra, places, err := extraPaths(policy.WriteRoots, options)
	if err != nil {
		return Policy{}, err
	}
	options.withoutSkills = extra.withoutSkills
	for _, resolved := range extra.write {
		if !slices.Contains(policy.WriteRoots, resolved) {
			policy.WriteRoots = append(policy.WriteRoots, resolved)
			policy.HiddenRoots = append(policy.HiddenRoots, resolved)
		}
	}
	home, _ := os.UserHomeDir()
	policy.ReadRoots, policy.LeftOut = places.readRoots(options, home, extra.read)
	policy.LeftOut = append(extra.leftOut, policy.LeftOut...)
	for _, writableRoot := range policy.WriteRoots {
		if writableRoot == policy.Home || writableRoot == policy.Temporary {
			continue
		}
		directories, readable, writable := gitWritable(writableRoot)
		for _, directory := range directories {
			if !slices.Contains(policy.GitDirectories, directory) {
				policy.GitDirectories = append(policy.GitDirectories, directory)
			}
		}
		for _, directory := range readable {
			if !slices.Contains(policy.GitReadable, directory) {
				policy.GitReadable = append(policy.GitReadable, directory)
			}
		}
		for _, path := range writable {
			if !slices.Contains(policy.GitWritable, path) {
				policy.GitWritable = append(policy.GitWritable, path)
			}
		}
	}
	policy.Private = privateFolders(options)
	policy.PrivateReadable, policy.PrivateWritable = privateParts(policy, options)
	policy.TemporaryLink = shortTemporary(home, policy.Temporary)
	policy.Env = environment(policy, options, home)
	policy.ProtectedPatterns = options.ProtectedPatterns
	roots, hidden, editable := policy.HiddenRoots, policy.Hidden, Hidden{Patterns: options.EditablePatterns}
	policy.found = sync.OnceValue(func() discovery { return discover(roots, hidden) })
	readableParts := readableInside(roots, extra.read)
	policy.credentials = sync.OnceValue(func() []string {
		return UntrackedCredentials(roots, policy.found().credentials, readableParts)
	})
	policy.facts = sync.OnceValue(func() gitFacts { return readGitFacts(roots) })
	unprotected := policy
	policy.protections = sync.OnceValue(func() Protections { return unprotected.protect(editable) })
	complete := policy
	var once sync.Once
	policy.prepare = func(ctx context.Context) {
		once.Do(func() { complete.copyPackages(ctx, options.Executable, home) })
	}
	return policy, nil
}

// privateParts lists what commands may read and write inside uio's own folders: the uio links, the output of the run and the global skills to read, the private home, the temporary folder and a project inside the skills folder to write.
func privateParts(policy Policy, options Options) ([]string, []string) {
	var readable []string
	for _, path := range []string{options.LinkDirectory, options.Executable, options.Output} {
		if resolved, err := filepath.EvalSymlinks(path); path != "" && err == nil {
			readable = append(readable, resolved)
		}
	}
	skills := skillFolders(options)
	readable = append(readable, skills...)
	writable := []string{policy.Home, policy.Temporary}
	for _, root := range policy.WriteRoots {
		if slices.ContainsFunc(skills, func(folder string) bool { return pathWithin(root, folder) }) {
			writable = append(writable, root)
		}
	}
	return readable, writable
}

// HiddenPaths are the hidden files and folders that exist below the hidden roots.
func (policy Policy) HiddenPaths() []string {
	if policy.found == nil {
		return nil
	}
	return policy.found().hidden
}

// Credentials are the files below the hidden roots that hold credentials and that Git does not track. The list is made once for each run, so a key that a command creates stays usable for the rest of the run.
func (policy Policy) Credentials() []string {
	if policy.credentials == nil {
		return nil
	}
	return policy.credentials()
}

// readableInside returns the paths of sandbox.read_paths that name a part of a root, resolved. Such an entry has no other use than to open a file that would be hidden, while one that holds a whole root says nothing about the keys in it.
func readableInside(roots, paths []string) []string {
	var parts []string
	for _, path := range paths {
		if resolved, err := filepath.EvalSymlinks(path); err == nil && !slices.Contains(roots, resolved) && below(roots, resolved) {
			parts = append(parts, resolved)
		}
	}
	return parts
}

// Protections are the paths inside the writable roots that stay read-only, or none in a policy that makes the roots read-only as a whole.
func (policy Policy) Protections() Protections {
	if policy.protections == nil {
		return Protections{}
	}
	return policy.protections()
}

// ProjectFolder is the folder that holds a project's private data: its private home, the temporary folders of its runs and the file snapshots that undo restores. It is named by a hash of the project root, so the data persists per project without the folder name revealing the path.
func ProjectFolder(dataDirectory, root string) string {
	digest := sha256.Sum256([]byte(root))
	return filepath.Join(dataDirectory, "sandbox", hex.EncodeToString(digest[:8]))
}

// runFolderAge is how long the folder of a run that is not active stays, so a folder that is only just left behind is not removed while its run still ends.
const runFolderAge = 30 * time.Minute

// Leftovers lists the sandbox folders that nothing uses any more: the whole folder of a project that no stored conversation works in, with its private home, the temporary, output and session folder of a run that is not in activeRuns and whose folder is older than runFolderAge, which a run that crashed left behind. Also listed is a link to a private home, a temporary folder or an output folder that is gone.
func Leftovers(dataDirectory string, workDirectories, activeRuns []string, now time.Time) []string {
	used := usedProjects(dataDirectory, workDirectories)
	base := filepath.Join(dataDirectory, "sandbox")
	projects, _ := os.ReadDir(base)
	leftovers := append(unusedLinks(dataDirectory), expiredRuns(outputFolders(dataDirectory), activeRuns, now)...)
	leftovers = append(leftovers, expiredRuns(filepath.Dir(SessionFolder(dataDirectory, "run")), activeRuns, now)...)
	for _, project := range projects {
		folder := filepath.Join(base, project.Name())
		if !used[folder] {
			leftovers = append(leftovers, folder)
			continue
		}
		leftovers = append(leftovers, expiredRuns(filepath.Join(folder, "tmp"), activeRuns, now)...)
	}
	return leftovers
}

// usedProjects are the project folders of the working directories.
func usedProjects(dataDirectory string, workDirectories []string) map[string]bool {
	used := map[string]bool{}
	for _, directory := range workDirectories {
		root, err := ProjectRoot(directory)
		if err != nil {
			// A working directory that is gone still keeps its data until its conversations go, as the rest of its data does.
			root = filepath.Clean(directory)
		}
		used[ProjectFolder(dataDirectory, root)] = true
		// A run with the sandbox off, or before the repository was ignored, can have kept its snapshots under that repository.
		if ignored := IgnoredRepository(directory); ignored != "" {
			used[ProjectFolder(dataDirectory, ignored)] = true
		}
	}
	return used
}

// expiredRuns lists the folders in parent, one for each run and named after it, that are older than runFolderAge and whose run is not active.
func expiredRuns(parent string, activeRuns []string, now time.Time) []string {
	var expired []string
	runs, _ := os.ReadDir(parent)
	for _, run := range runs {
		if slices.Contains(activeRuns, run.Name()) {
			continue
		}
		if info, err := run.Info(); err == nil && info.ModTime().Before(now.Add(-runFolderAge)) {
			expired = append(expired, filepath.Join(parent, run.Name()))
		}
	}
	return expired
}

// outputFolders is the folder that holds the output folder of each run. It lies outside the folders of the projects, because a run without the sandbox has one too.
func outputFolders(dataDirectory string) string { return filepath.Join(dataDirectory, "output") }

// MakeOutput creates the folder for the whole output of a run's commands. It returns the folder and the path that commands get, which has no space, so a command that leaves out the quotes still works. The caller removes both with RemoveOutput.
func MakeOutput(dataDirectory, run string) (folder, path string, err error) {
	folder = filepath.Join(outputFolders(dataDirectory), run)
	if err = os.MkdirAll(folder, 0o700); err != nil {
		return "", "", err
	}
	home, _ := os.UserHomeDir()
	if path = linkWithoutSpace(home, outputLinks, folder); strings.ContainsAny(path, " \t") {
		return "", "", errors.Join(errors.New("no path without a space leads to the output folder"), Remove(folder))
	}
	return folder, path, nil
}

// RemoveOutput removes the output folder of a run and the link to it, if there is one.
func RemoveOutput(folder, path string) error {
	if path != folder {
		_ = os.Remove(path)
	}
	return Remove(folder)
}

// SessionFolder is the folder of a run's bash_session when the sandbox is off. In the sandbox, the session is in the private temporary folder instead. The caller removes it with Remove.
func SessionFolder(dataDirectory, run string) string {
	return filepath.Join(dataDirectory, "session", run)
}

// Remove deletes a sandbox folder. Tools sometimes leave read-only folders in a private home, which a plain removal cannot empty, so a failed removal makes every folder writable and tries again.
func Remove(path string) error {
	if os.RemoveAll(path) == nil {
		return nil
	}
	_ = filepath.WalkDir(path, func(entry string, info os.DirEntry, err error) error {
		if err == nil && info.IsDir() {
			_ = os.Chmod(entry, 0o700)
		}
		return nil
	})
	return os.RemoveAll(path)
}

// gitWorkflowFolders and gitWorkflowFiles are the parts of a Git directory that add, commit, stash, checkout, merge, rebase, bisect and fetch write. Each file also gets its ".lock" sibling, because Git writes a lock file and renames it over the file. Everything else in a Git directory decides what Git runs or where it reads its configuration, so it stays read-only.
var (
	gitWorkflowFolders = []string{"objects", "refs", "logs", "rebase-merge", "rebase-apply", "sequencer", "rr-cache", "reftable"}
	gitWorkflowFiles   = []string{
		"index",
		"HEAD",
		"ORIG_HEAD",
		"FETCH_HEAD",
		"COMMIT_EDITMSG",
		"MERGE_HEAD",
		"MERGE_MSG",
		"MERGE_MODE",
		"MERGE_RR",
		"SQUASH_MSG",
		"AUTO_MERGE",
		"CHERRY_PICK_HEAD",
		"REVERT_HEAD",
		"REBASE_HEAD",
		"packed-refs",
		"packed-refs.new",
		"shallow",
		"gc.pid",
		"gc.log",
		"BISECT_LOG",
		"BISECT_START",
		"BISECT_TERMS",
		"BISECT_EXPECTED_REV",
		"BISECT_ANCESTORS_OK",
		"BISECT_NAMES",
		"BISECT_RUN",
		"BISECT_HEAD",
	}
)

// gitWritable returns the Git directories of root, without the .git file of a linked work tree, those of them that lie outside root and belong to it, and the paths inside them that a Git workflow writes. A directory that does not belong to root is only returned as one that stays read-only.
func gitWritable(root string) (directories, readable, writable []string) {
	for _, directory := range gitDirectories(root) {
		if info, err := os.Lstat(directory); err != nil || !info.IsDir() {
			continue
		}
		directory = resolveMissing(directory)
		directories = append(directories, directory)
	}
	if len(directories) == 0 {
		return nil, nil, nil
	}
	if slices.ContainsFunc(directories, func(directory string) bool { return !pathWithin(directory, root) }) {
		if !belongsTo(root, directories) {
			return directories, nil, nil
		}
		readable = directories
	}
	for _, directory := range directories {
		for _, name := range gitWorkflowFolders {
			writable = append(writable, filepath.Join(directory, name))
		}
		for _, name := range gitWorkflowFiles {
			writable = append(writable, filepath.Join(directory, name), filepath.Join(directory, name+".lock"))
		}
	}
	return directories, readable, writable
}

// belongsTo reports whether the Git directories that the .git file of root names are really those of root. A .git file can name any folder, also in a project that came from elsewhere, so the folder has to name root in return: a linked work tree in its "gitdir" file, and a submodule in the core.worktree of its configuration. directories holds the work tree's own directory first and the shared one after it.
func belongsTo(root string, directories []string) bool {
	own, shared := directories[0], directories[len(directories)-1]
	home, _ := os.UserHomeDir()
	for _, directory := range directories {
		// A repository around the home folder would open everything in it.
		if home != "" && pathWithin(resolveMissing(home), directory) {
			return false
		}
	}
	for _, name := range []string{"HEAD", "objects"} {
		if _, err := os.Stat(filepath.Join(shared, name)); err != nil {
			return false
		}
	}
	if own != shared {
		if filepath.Dir(own) != filepath.Join(shared, "worktrees") {
			return false
		}
		text, err := os.ReadFile(filepath.Join(own, "gitdir"))
		return err == nil && sameFolder(own, filepath.Dir(strings.TrimSpace(string(text))), root)
	}
	output, err := gitCommand(root, "config", "--file", filepath.Join(own, "config"), "--get", "core.worktree").Output()
	return err == nil && sameFolder(own, strings.TrimSuffix(string(output), "\n"), root)
}

// sameFolder reports whether path, relative to base unless it is absolute, is the folder root.
func sameFolder(base, path, root string) bool {
	if path == "" {
		return false
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(base, path)
	}
	named, err := os.Stat(path)
	if err != nil {
		return false
	}
	wanted, err := os.Stat(root)
	return err == nil && os.SameFile(named, wanted)
}

// gitDirectories finds the Git directories whose hooks and configuration apply to root: .git itself, or for a linked work tree the folder its "gitdir:" line names and the main repository's folder that holds the shared hooks and configuration.
func gitDirectories(root string) []string {
	marker := filepath.Join(root, ".git")
	info, err := os.Lstat(marker)
	if err != nil {
		return nil
	}
	if info.IsDir() {
		return []string{marker}
	}
	text, err := os.ReadFile(marker)
	if err != nil {
		return []string{marker}
	}
	target, ok := strings.CutPrefix(strings.TrimSpace(string(text)), "gitdir: ")
	if !ok {
		return []string{marker}
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(root, target)
	}
	directories := []string{marker, target}
	if common, err := os.ReadFile(filepath.Join(target, "commondir")); err == nil {
		shared := strings.TrimSpace(string(common))
		if !filepath.IsAbs(shared) {
			shared = filepath.Join(target, shared)
		}
		directories = append(directories, filepath.Clean(shared))
	}
	return directories
}

// resolveMissing resolves the symlinks of a path that may not exist yet, through its nearest existing parent, so a rule for it matches the real path the operating system checks.
func resolveMissing(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	parent := filepath.Dir(path)
	if parent == path {
		return path
	}
	return filepath.Join(resolveMissing(parent), filepath.Base(path))
}

// environment is the environment of the commands: the private HOME and TMPDIR, a filtered PATH with only sandbox-readable folders, default non-secret toolchain variables, variables matching sandbox.pass_env (excluding provider keys and unmatched credential-like names), and cache/proxy locations. The Git identity comes from gitVariables.
func environment(policy Policy, options Options, home string) []string {
	// macOS adds the last variable to the path of the temporary folder that it gives a program. A uio that a command starts runs outside the sandbox and must not get it, or it would read the cache that commands can change.
	temporary := policy.Temporary
	if policy.TemporaryLink != "" {
		temporary = policy.TemporaryLink
	}
	variables := []string{"HOME=" + policy.Home, "TMPDIR=" + temporary, "DIRHELPER_USER_DIR_SUFFIX=" + policy.SystemTemporary}
	seen := map[string]bool{"HOME": true, "TMPDIR": true, "DIRHELPER_USER_DIR_SUFFIX": true, "PATH": true}
	if pathValue, ok := os.LookupEnv("PATH"); ok {
		if filtered := filterReadablePath(pathValue, policy); filtered != "" {
			variables = append(variables, "PATH="+filtered)
		}
	}
	providerKeys := map[string]bool{}
	for _, name := range builtinProviderKeys {
		providerKeys[name] = true
	}
	for _, name := range options.ProviderKeyEnvs {
		if name != "" {
			providerKeys[name] = true
		}
	}
	userExact := map[string]bool{}
	for _, name := range options.UserPassEnvExact {
		if name != "" && !strings.ContainsAny(name, "*?[") {
			userExact[name] = true
		}
	}
	addVar := func(name, value string) {
		if seen[name] || providerKeys[name] {
			return
		}
		seen[name] = true
		variables = append(variables, name+"="+value)
	}
	for _, name := range passedVariables {
		if value, ok := os.LookupEnv(name); ok {
			addVar(name, value)
		}
	}
	for _, name := range defaultToolchainVariables {
		if value, ok := os.LookupEnv(name); ok {
			addVar(name, value)
		}
	}
	for _, toolchain := range toolchainHomes {
		folder := filepath.Join(home, toolchain.folder)
		if info, err := os.Stat(folder); home != "" && err == nil && info.IsDir() {
			addVar(toolchain.variable, folder)
		}
	}
	if len(options.PassEnv) > 0 {
		for _, entry := range os.Environ() {
			name, value, ok := strings.Cut(entry, "=")
			if !ok || seen[name] || strings.HasPrefix(name, "UIO_") || providerKeys[name] {
				continue
			}
			if !matchesAnyGlob(options.PassEnv, name) {
				continue
			}
			if isCredentialLikeEnv(name) && !userExact[name] {
				continue
			}
			addVar(name, value)
		}
	}
	// Go makes its module cache read-only, which would stop uio from removing a private home that nothing uses any more.
	variables = joinVariable(variables, "GOFLAGS", "-modcacherw", " ")
	variables = goModuleProxy(variables, home, policy.Network != NetworkOff)
	variables = goBuildCache(variables, policy, options.Executable, home)
	variables = offlineVariables(variables, policy)
	if policy.Network == NetworkProxy {
		// Programs disagree on the case they read: curl reads only the lower-case http_proxy, others only the upper case, so both are set.
		address := "http://127.0.0.1:" + strconv.Itoa(policy.ProxyPort)
		for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
			variables = append(variables, name+"="+address)
		}
		socks := "socks5h://127.0.0.1:" + strconv.Itoa(policy.ProxyPort)
		variables = append(variables, "ALL_PROXY="+socks, "all_proxy="+socks)
		// A program also asks the proxy for local addresses, and the proxy refuses those. The sandbox itself decides which local ports are open.
		direct := "localhost,127.0.0.1,::1"
		for _, name := range []string{"NO_PROXY", "no_proxy"} {
			if value := variableValue(variables, name); value != "" {
				direct = value + "," + direct
				break
			}
		}
		variables = setVariable(setVariable(variables, "NO_PROXY", direct), "no_proxy", direct)
		// The clients built into Node, such as fetch, ignore the proxy variables without this one.
		addVar("NODE_USE_ENV_PROXY", "1")
	}
	return javaBuildVariables(variables, policy, home)
}

// variableValue returns the value of a variable in the list, or empty when the list does not hold it.
func variableValue(variables []string, name string) string {
	for _, variable := range variables {
		if value, found := strings.CutPrefix(variable, name+"="); found {
			return value
		}
	}
	return ""
}

// setVariable puts a variable in the list, in the place of an earlier value when there is one. Programs disagree on which of two equal names counts.
func setVariable(variables []string, name, value string) []string {
	for index, variable := range variables {
		if strings.HasPrefix(variable, name+"=") {
			variables[index] = name + "=" + value
			return variables
		}
	}
	return append(variables, name+"="+value)
}

// joinVariable puts a variable in the list, after the value that sandbox.pass_env forwarded when there is one.
func joinVariable(variables []string, name, value, separator string) []string {
	if forwarded := variableValue(variables, name); forwarded != "" {
		value = forwarded + separator + value
	}
	return setVariable(variables, name, value)
}

// javaBuildVariables points Maven and Gradle at the private home. Java takes the home folder from the user's account instead of HOME, so both tools would otherwise use the real ~/.m2 and ~/.gradle. Maven refuses to start when it finds a settings.xml there that it may not read, and Gradle must write to its folder. The user's downloaded packages stay available as a second, read-only repository. Java also ignores the usual proxy variables, so Maven gets the address of the network proxy here. A value that sandbox.pass_env forwards comes last and wins.
func javaBuildVariables(variables []string, policy Policy, home string) []string {
	passed := func(name string) int {
		return slices.IndexFunc(variables, func(variable string) bool { return strings.HasPrefix(variable, name+"=") })
	}
	if passed("GRADLE_USER_HOME") < 0 {
		variables = append(variables, "GRADLE_USER_HOME="+filepath.Join(policy.Home, ".gradle"))
	}
	caches := filepath.Join(home, ".gradle", "caches")
	if info, err := os.Stat(filepath.Join(caches, "modules-2")); err == nil && info.IsDir() && passed("GRADLE_RO_DEP_CACHE") < 0 {
		variables = append(variables, "GRADLE_RO_DEP_CACHE="+caches)
	}
	settings := []string{"-Duser.home=" + linkWithoutSpace(home, homeLinks, policy.Home)}
	repository := filepath.Join(home, ".m2", "repository")
	if info, err := os.Stat(repository); err == nil && info.IsDir() {
		settings = append(settings, "-Dmaven.repo.local.tail="+repository)
	}
	if policy.Network == NetworkProxy {
		port := strconv.Itoa(policy.ProxyPort)
		settings = append(settings, "-Daether.connector.http.useSystemProperties=true", "-Dhttp.proxyHost=127.0.0.1", "-Dhttp.proxyPort="+port, "-Dhttps.proxyHost=127.0.0.1", "-Dhttps.proxyPort="+port)
	}
	// Maven splits MAVEN_OPTS at every space without a way to quote one, so a path with a space would break every Maven command.
	settings = slices.DeleteFunc(settings, func(setting string) bool { return strings.ContainsAny(setting, " \t") })
	options := strings.Join(settings, " ")
	if index := passed("MAVEN_OPTS"); index >= 0 {
		variables[index] = "MAVEN_OPTS=" + options + " " + strings.TrimPrefix(variables[index], "MAVEN_OPTS=")
		return variables
	}
	return append(variables, "MAVEN_OPTS="+options)
}

// homeLinks, outputLinks and temporaryLinks are the folders of the links that linkWithoutSpace and shortTemporary make, below the user's home folder. Commands cannot write there.
const (
	homeLinks      = "Library/Caches/uio/homes"
	outputLinks    = "Library/Caches/uio/o"
	temporaryLinks = "Library/Caches/uio/t"
)

// linkWithoutSpace returns another path to a folder whose own path has a space, as below ~/Library/Application Support, for tools that split their options at spaces and for commands without quotes: a link in links, one of the folders in the user's cache folder. It returns the path itself when that has no space, or when the link cannot be made.
func linkWithoutSpace(home, links, folder string) string {
	if home == "" || !strings.ContainsAny(folder, " \t") {
		return folder
	}
	digest := sha256.Sum256([]byte(folder))
	link := filepath.Join(home, links, hex.EncodeToString(digest[:8]))
	if !linkTo(link, folder) {
		return folder
	}
	return link
}

// shortTemporary returns a short link to a temporary folder, or empty when the link would not be shorter or cannot be made. macOS allows 103 bytes for the path of a Unix socket, and the path of the folder itself takes nearly all of them with the default data folder. The sandbox checks the real path, so the link opens nothing.
func shortTemporary(home, temporary string) string {
	digest := sha256.Sum256([]byte(temporary))
	link := filepath.Join(home, temporaryLinks, hex.EncodeToString(digest[:4]))
	if home == "" || len(link) >= len(temporary) || !linkTo(link, temporary) {
		return ""
	}
	return link
}

// linkTo makes a symbolic link with this target, and reports whether the link is there.
func linkTo(link, target string) bool {
	if current, err := os.Readlink(link); err == nil {
		return current == target
	}
	if os.MkdirAll(filepath.Dir(link), 0o700) != nil {
		return false
	}
	if os.Symlink(target, link) == nil {
		return true
	}
	// Another run in the project can have made the same link in the meantime.
	current, err := os.Readlink(link)
	return err == nil && current == target
}

// RemoveTemporary removes the temporary folder of the run and the link to it.
func (policy Policy) RemoveTemporary() error {
	if policy.TemporaryLink != "" {
		_ = os.Remove(policy.TemporaryLink)
	}
	// Tools can leave read-only folders behind, which a plain removal cannot empty.
	return Remove(policy.Temporary)
}

// unusedLinks lists the links of linkWithoutSpace and shortTemporary to folders in this data folder that no longer exist.
func unusedLinks(dataDirectory string) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	if resolved, err := filepath.EvalSymlinks(dataDirectory); err == nil {
		dataDirectory = resolved
	}
	var unused []string
	for _, folder := range []string{filepath.Join(home, homeLinks), filepath.Join(home, outputLinks), filepath.Join(home, temporaryLinks)} {
		entries, _ := os.ReadDir(folder)
		for _, entry := range entries {
			link := filepath.Join(folder, entry.Name())
			target, err := os.Readlink(link)
			if err != nil || !pathWithin(target, dataDirectory) {
				continue
			}
			if _, err = os.Stat(target); errors.Is(err, os.ErrNotExist) {
				unused = append(unused, link)
			}
		}
	}
	return unused
}

// collectReadablePaths gathers every folder that a sandboxed command may read: system paths, toolchain folders below home, environment-selected Cargo/Rustup/Java folders, any Go root on PATH, Go module downloads, the uio binary and links, and explicit sandbox.read_paths.
func collectReadablePaths(home, executable, linkDirectory string, readPaths []string) []string {
	readable := append([]string{}, systemPaths...)
	if home != "" {
		for _, folder := range toolchainFolders {
			readable = append(readable, filepath.Join(home, folder))
		}
		readable = append(readable, opamFolders(home)...)
	}
	// Read CARGO_HOME part by part so credentials.toml stays out of reach; RUSTUP_HOME and JAVA_HOME hold toolchains without credentials.
	if cargoHome := os.Getenv("CARGO_HOME"); cargoHome != "" {
		for _, sub := range []string{"bin", "registry", "git", "config.toml", "config"} {
			readable = append(readable, filepath.Join(cargoHome, sub))
		}
	}
	if rustupHome := os.Getenv("RUSTUP_HOME"); rustupHome != "" {
		readable = append(readable, rustupHome)
	}
	if javaHome := os.Getenv("JAVA_HOME"); javaHome != "" {
		readable = append(readable, javaHome)
	}
	// Starting a program needs no read access on macOS, so a go command outside the readable folders, such as the one GitHub's runners install below /Users/runner, starts but cannot read its standard library next to its bin folder. A Go installation holds no secrets, so the Go root of every go on PATH is readable.
	for _, folder := range filepath.SplitList(os.Getenv("PATH")) {
		if root := goRoot(folder); root != "" {
			readable = append(readable, root)
		}
	}
	readable = append(readable, executable, linkDirectory)
	readable = append(readable, readPaths...)
	// A module cache outside the home folder's toolchain folders, set with GOMODCACHE or GOPATH, must still be readable for the Go proxy below.
	if download := goModuleDownloads(home); download != "" {
		readable = append(readable, download)
	}
	return readable
}

// opamFolders lists the readable parts of the opam folder. Each compiler has a folder with a name the user chose, so the parts cannot be a fixed list, and only the plugins folder, where opam-publish keeps a GitHub token, is left out.
func opamFolders(home string) []string {
	root := filepath.Join(home, ".opam")
	entries, _ := os.ReadDir(root)
	var folders []string
	for _, entry := range entries {
		// The disk ignores case by default, so the comparison does too.
		if !strings.EqualFold(entry.Name(), "plugins") {
			folders = append(folders, filepath.Join(root, entry.Name()))
		}
	}
	return folders
}

// matchesAnyGlob reports whether name matches at least one filepath.Match pattern in patterns.
func matchesAnyGlob(patterns []string, name string) bool {
	for _, pattern := range patterns {
		if matched, err := filepath.Match(pattern, name); err == nil && matched {
			return true
		}
	}
	return false
}

// isCredentialLikeEnv reports whether an environment variable name looks like a secret or credential, so globs and project files cannot forward it by accident. It also holds for every name whose value is removed from output, such as GITHUB_PAT.
func isCredentialLikeEnv(name string) bool {
	if textutil.CredentialName(name) {
		return true
	}
	upper := strings.ToUpper(name)
	for _, token := range []string{"KEY", "SECRET", "TOKEN", "PASSWORD", "PASSWD", "CREDENTIAL", "AUTH", "PRIVATE"} {
		if strings.Contains(upper, token) {
			return true
		}
	}
	return false
}

// filterReadablePath drops PATH entries that cannot be read inside policy (missing folders, folders outside ReadRoots and WriteRoots, or folders hidden by policy.Hidden).
func filterReadablePath(pathValue string, policy Policy) string {
	var kept []string
	for _, entry := range filepath.SplitList(pathValue) {
		if entry == "" {
			continue
		}
		if reason := pathUnreadableReason(entry, policy.ReadRoots, policy.WriteRoots, policy.HiddenRoots, policy.Hidden); reason == "" {
			kept = append(kept, entry)
		}
	}
	return strings.Join(kept, string(filepath.ListSeparator))
}

// pathWithin reports whether candidate is root or lies beneath root.
func pathWithin(candidate, root string) bool {
	return candidate == root || strings.HasPrefix(candidate, root+string(filepath.Separator))
}

// pathUnreadableReason returns "" when path is readable inside the sandbox roots, or a short reason code ("outside_sandbox", "hidden", "missing") when it is not.
func pathUnreadableReason(path string, readRoots, writeRoots, hiddenRoots []string, hidden Hidden) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "missing"
	}
	for _, hiddenRoot := range hiddenRoots {
		if relative, ok := strings.CutPrefix(resolved, hiddenRoot+string(filepath.Separator)); ok && hidden.Match(relative) {
			return "hidden"
		}
	}
	for _, root := range writeRoots {
		if pathWithin(resolved, root) {
			return ""
		}
	}
	for _, root := range readRoots {
		if pathWithin(resolved, root) {
			return ""
		}
	}
	return "outside_sandbox"
}

// PathIssue describes one PATH folder or shadowed command that cannot run inside the sandbox, or one toolchain or skills folder that commands cannot read because of a link.
type PathIssue struct {
	Kind    string `json:"kind"`
	Name    string `json:"name,omitempty"`
	Path    string `json:"path"`
	Reason  string `json:"reason"`
	Shadows string `json:"shadows,omitempty"`
	// Link and Folder are set for a folder that is left out because of a link: the link, and the folder that commands could change it in.
	Link   string `json:"link,omitempty"`
	Folder string `json:"folder,omitempty"`
}

// commonShadowedTools are everyday shell commands checked by uio doctor for wrappers in unreadable PATH folders.
var commonShadowedTools = []string{"sh", "bash", "rm", "cp", "mv", "cat", "ls", "sed", "awk", "grep", "find", "git", "make", "python", "python3", "node", "go"}

// InspectPath checks each PATH folder and any shadowed commands against the folders that a run with these options could read, without creating directories or running any commands.
func InspectPath(options Options, pathValue string, extraCommands []string) []PathIssue {
	var writeRoots []string
	if options.WorkingDirectory != "" {
		if root, err := ProjectRoot(options.WorkingDirectory); err == nil {
			writeRoots = append(writeRoots, root)
		}
	}
	extra, places, err := extraPaths(writeRoots, options)
	if err != nil {
		// Describe reports why no command runs at all.
		return nil
	}
	for _, resolved := range extra.write {
		if !slices.Contains(writeRoots, resolved) {
			writeRoots = append(writeRoots, resolved)
		}
	}
	hiddenRoots, hidden := writeRoots, options.Hidden
	home, _ := os.UserHomeDir()
	readRoots, leftOut := places.readRoots(options, home, extra.read)
	folders := filepath.SplitList(pathValue)
	var issues []PathIssue
	for _, item := range append(extra.leftOut, leftOut...) {
		issues = append(issues, PathIssue{Kind: "read_folder", Path: item.Path, Reason: "changeable_link", Link: item.Link, Folder: item.Folder})
	}
	seenFolders := map[string]bool{}
	for _, folder := range folders {
		if folder == "" || seenFolders[folder] {
			continue
		}
		seenFolders[folder] = true
		reason := pathUnreadableReason(folder, readRoots, writeRoots, hiddenRoots, hidden)
		if reason != "" && reason != "missing" {
			issues = append(issues, PathIssue{Kind: "path_folder", Path: folder, Reason: reason})
		}
	}
	names := slices.Clone(commonShadowedTools)
	for _, extra := range extraCommands {
		if !slices.Contains(names, extra) {
			names = append(names, extra)
		}
	}
	for _, name := range names {
		var firstPath, firstReason, fallback string
		for _, folder := range folders {
			if folder == "" {
				continue
			}
			candidate := filepath.Join(folder, name)
			info, err := os.Stat(candidate)
			if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
				continue
			}
			reason := pathUnreadableReason(candidate, readRoots, writeRoots, hiddenRoots, hidden)
			if firstPath == "" {
				firstPath, firstReason = candidate, reason
				if firstReason == "" {
					break
				}
				continue
			}
			if reason == "" {
				fallback = candidate
				break
			}
		}
		if firstPath != "" && firstReason != "" {
			issues = append(issues, PathIssue{Kind: "command", Name: name, Path: firstPath, Reason: firstReason, Shadows: fallback})
		}
	}
	return issues
}

// goRoot returns the Go installation that a PATH folder holds the go command of, or empty when it holds none. The standard library in src/runtime marks the folder above as a real Go root, so an unrelated bin folder that happens to contain a go program does not open its parent.
func goRoot(folder string) string {
	if info, err := os.Stat(filepath.Join(folder, "go")); err != nil || info.IsDir() || filepath.Base(folder) != "bin" {
		return ""
	}
	root := filepath.Dir(folder)
	if info, err := os.Stat(filepath.Join(root, "src", "runtime")); err != nil || !info.IsDir() {
		return ""
	}
	return root
}

// goModuleDownloads is the download folder of the user's Go module cache, or empty when there is none. Go reads GOMODCACHE first, then the first folder of GOPATH, then ~/go.
func goModuleDownloads(home string) string {
	cache := os.Getenv("GOMODCACHE")
	if cache == "" {
		gopath := os.Getenv("GOPATH")
		if gopath == "" {
			gopath = filepath.Join(home, "go")
		}
		cache = filepath.Join(filepath.SplitList(gopath)[0], "pkg", "mod")
	}
	download := filepath.Join(cache, "cache", "download")
	if info, err := os.Stat(download); err != nil || !info.IsDir() {
		return ""
	}
	return download
}

// goBuildCache lets Go builds use the results in the user's own build cache, through the helper in internal/gocache. The private home starts with an empty build cache, so without this every project would build and store the standard library again. Only a cache that commands may read already is used, and a cache or helper that sandbox.pass_env forwards stays as the user set it.
func goBuildCache(variables []string, policy Policy, executable, home string) []string {
	if executable == "" || variableValue(variables, "GOCACHE") != "" || variableValue(variables, "GOCACHEPROG") != "" {
		return variables
	}
	folder := os.Getenv("GOCACHE")
	if folder == "" && home != "" {
		folder = filepath.Join(home, "Library", "Caches", "go-build")
	}
	if !filepath.IsAbs(folder) || pathUnreadableReason(folder, policy.ReadRoots, policy.WriteRoots, policy.HiddenRoots, policy.Hidden) != "" {
		return variables
	}
	command := make([]string, 0, 3)
	for _, argument := range []string{executable, gocache.Command, folder} {
		quoted, ok := quoteForGo(argument)
		if !ok {
			return variables
		}
		command = append(command, quoted)
	}
	return setVariable(variables, "GOCACHEPROG", strings.Join(command, " "))
}

// quoteForGo writes one argument of a variable that Go splits at spaces. Go knows single and double quotes but no way to escape one, so an argument with both has no form.
func quoteForGo(argument string) (string, bool) {
	if !strings.ContainsAny(argument, " \t\r\n'\"") {
		return argument, true
	}
	for _, quote := range []string{"'", "\""} {
		if !strings.Contains(argument, quote) {
			return quote + argument + quote, true
		}
	}
	return "", false
}

// goModuleProxy lets Go builds use the modules the user already downloaded. The private home starts with an empty module cache, and the network is usually off, so without this every Go project would fail to build. Build makes the real download folder readable but not writable, so it is offered as a read-only proxy that Go copies from, before the proxy that sandbox.pass_env forwards or else the usual network proxy. Without network the checksum database is out of reach too, so it is turned off.
func goModuleProxy(variables []string, home string, network bool) []string {
	download := goModuleDownloads(home)
	if download == "" {
		return variables
	}
	proxies := variableValue(variables, "GOPROXY")
	if proxies == "" {
		proxies = "https://proxy.golang.org,direct"
	}
	variables = setVariable(variables, "GOPROXY", "file://"+filepath.ToSlash(download)+","+proxies)
	if !network {
		// Go checks every new module against the checksum database, which needs the network. Without it, modules can only come from the user's own cache, which Go checked when it downloaded them, so the check is skipped rather than failing every build.
		variables = setVariable(variables, "GOSUMDB", "off")
	}
	return variables
}
