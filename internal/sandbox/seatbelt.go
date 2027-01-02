package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// systemPaths are the folders every program needs to start and run: the system itself, its configuration and the usual package manager prefixes. They are readable and executable, never writable.
var systemPaths = []string{
	"/bin", "/sbin", "/usr", "/System", "/Library", "/opt", "/Applications/Xcode.app", "/nix/var/nix",
	"/private/etc", "/private/var/db/timezone", "/private/var/db/dyld", "/private/var/select",
	"/dev/null", "/dev/zero", "/dev/random", "/dev/urandom", "/dev/fd", "/dev/tty", "/dev/dtracehelper",
}

// sandboxExec is the program that applies a Seatbelt profile and then runs the command. Apple marks it as deprecated but ships it and uses the same engine for its own services.
const sandboxExec = "/usr/bin/sandbox-exec"

// Check reports a missing sandbox-exec. File metadata stays readable everywhere, because path resolution and many programs stat the folders above the files they open. The permissions guide states that, so it is not reported as a gap.
func Check() Status {
	if _, err := os.Stat(sandboxExec); err != nil {
		return Status{Problem: sandboxExec + " is missing, so commands cannot run in the sandbox"}
	}
	return Status{}
}

// Wrap returns sandbox-exec with the profile and its paths as parameters. Passing paths with -D instead of writing them into the profile means a path with quotes or backslashes cannot change the profile's meaning.
func Wrap(policy Policy, script string) []string {
	profile, parameters := Profile(policy)
	command := []string{sandboxExec, "-p", profile}
	for _, parameter := range parameters {
		command = append(command, "-D", parameter)
	}
	return append(command, "bash", "-c", script)
}

// Profile is the Seatbelt profile of a policy and the -D parameters it reads its paths from.
func Profile(policy Policy) (string, []string) {
	var builder strings.Builder
	var parameters []string
	// rule adds one allow or deny rule for a list of paths, each as a parameter.
	rule := func(action, operations, prefix, filter string, paths []string) {
		if len(paths) == 0 {
			return
		}
		fmt.Fprintf(&builder, "(%s %s\n", action, operations)
		for index, path := range paths {
			name := fmt.Sprintf("%s_%d", prefix, index)
			parameters = append(parameters, name+"="+path)
			fmt.Fprintf(&builder, "  (%s (param %q))\n", filter, name)
		}
		builder.WriteString(")\n")
	}
	builder.WriteString(baseProfile)
	// The folder is at a different place for each user, and the system creates it when a command first asks for it, so a pattern names it.
	systemTemporary := "^/private/var/folders/[^/]+/[^/]+/T/" + regexp.QuoteMeta(policy.SystemTemporary) + "(/.*)?$"
	if policy.SystemTemporary != "" {
		rule("allow", "file-read* file-write*", "SYSTEM_TEMPORARY", "regex", []string{systemTemporary})
	}
	rule("allow", "file-read*", "READ", "subpath", policy.ReadRoots)
	rule("allow", "file-read*", "GIT_READABLE", "subpath", policy.GitReadable)
	rule("allow", "file-read* file-write*", "WRITE", "subpath", policy.WriteRoots)
	// uio's own folders are closed after every rule for a root, so a wide sandbox.read_paths or sandbox.write_paths cannot open them. The parts that commands use are opened again, and the rules below still apply inside those. Metadata stays readable, as it is everywhere, because programs look at each folder above their home.
	rule("deny", "file-read* file-write*", "PRIVATE", "subpath", policy.Private)
	rule("allow", "file-read-metadata", "PRIVATE_METADATA", "subpath", policy.Private)
	rule("allow", "file-read*", "PRIVATE_READABLE", "subpath", policy.PrivateReadable)
	rule("allow", "file-read* file-write*", "PRIVATE_WRITABLE", "subpath", policy.PrivateWritable)
	// The Git directories are read-only apart from what a normal workflow writes. An allow list holds against names this code does not know, such as a commondir file or a submodule's configuration, which Git outside the sandbox would follow.
	rule("deny", "file-write*", "GIT", "subpath", policy.GitDirectories)
	rule("allow", "file-write*", "GIT_WRITABLE", "subpath", policy.GitWritable)
	// A read-only policy has no writable parts, and Git directories of another project have none either.
	if len(policy.GitWritable) > 0 {
		rule("allow", "file-write*", "GIT_TEMPORARY", "regex", gitTemporaryRegexes(policy.GitDirectories))
	}
	// Secret files are denied after the roots that contain them. The regular expressions also match files that a command creates while it runs, and a template the built-in patterns leave visible is allowed again after them.
	if policy.Hidden.Builtin {
		rule("deny", "file-read* file-write*", "HIDDEN_BUILTIN", "regex", hiddenRegexes(policy.HiddenRoots, BuiltinHidden))
		rule("allow", "file-read* file-write*", "HIDDEN_TEMPLATE", "regex", hiddenRegexes(policy.HiddenRoots, hiddenTemplates))
	}
	rule("deny", "file-read* file-write*", "HIDDEN", "regex", hiddenRegexes(policy.HiddenRoots, policy.Hidden.Patterns))
	// Seatbelt matches resolved paths, so a hidden symlink such as .env.local -> real.secret would still let commands read its target unless the resolved target is also denied.
	rule("deny", "file-read* file-write*", "HIDDEN_LINK", "subpath", hiddenSymlinkTargets(policy))
	rule("deny", "file-read* file-write*", "CREDENTIAL", "regex", credentialRegexes(policy))
	// A later rule wins in Seatbelt, so the protected paths stay read-only although a writable root contains them.
	protections := policy.Protections()
	rule("deny", "file-write*", "PROTECTED", "subpath", protections.Paths)
	rule("deny", "file-write*", "PROTECTED_PATTERN", "regex", hiddenRegexes(policy.HiddenRoots, policy.ProtectedPatterns))
	// A literal rule covers the folder itself and not what is inside it, so Git can still write its objects and index while the folder cannot be renamed or removed.
	rule("deny", "file-write*", "PINNED", "literal", protections.Pinned)
	rule("deny", "file-write*", "MISSING", "literal", protections.Missing)
	// uio finds these folders by their path again in the next run. A link that a command put in the place of one would open whatever it leads to.
	rule("deny", "file-write-unlink file-write-create", "ROOT", "literal", rootsInPlace(policy.WriteRoots))
	rule("deny", "file-write*", "NESTED", "regex", nestedRegexes(policy.HiddenRoots, protections))
	// Allow Unix domain sockets exclusively inside the private temporary folders so test suites and headless browsers work while host sockets (/var/run/docker.sock, $SSH_AUTH_SOCK) stay blocked.
	if policy.Temporary != "" {
		parameters = append(parameters, "TMP_UNIX="+policy.Temporary)
		builder.WriteString("(allow network-bind (subpath (param \"TMP_UNIX\")))\n")
		builder.WriteString("(allow network-inbound (subpath (param \"TMP_UNIX\")))\n")
		builder.WriteString("(allow network-outbound (subpath (param \"TMP_UNIX\")))\n")
	}
	if policy.SystemTemporary != "" {
		// Some programs ignore TMPDIR, such as the Python of Apple.
		rule("allow", "network-bind network-inbound network-outbound", "SYSTEM_TEMPORARY_UNIX", "regex", []string{systemTemporary})
	}
	if policy.Network != NetworkOff {
		builder.WriteString(trustProfile)
	}
	switch policy.Network {
	case NetworkOn:
		builder.WriteString(networkProfile)
	case NetworkProxy:
		// Only the proxy's port on the loopback address is reachable; the proxy resolves host names, so commands need no name resolver either.
		parameters = append(parameters, "PROXY_PORT="+strconv.Itoa(policy.ProxyPort))
		builder.WriteString("(allow network-outbound (remote ip (string-append \"localhost:\" (param \"PROXY_PORT\"))))\n")
	}
	if policy.Network != NetworkOn && len(policy.AllowLocalhostPorts) > 0 {
		for index, port := range policy.AllowLocalhostPorts {
			name := fmt.Sprintf("LOCAL_PORT_%d", index)
			parameters = append(parameters, name+"="+strconv.Itoa(port))
			fmt.Fprintf(&builder, "(allow network-outbound (remote ip (string-append \"localhost:\" (param %q))))\n", name)
		}
	}
	return builder.String(), parameters
}

// trustProfile lets commands ask macOS to check a certificate. The service that answers runs outside the sandbox and can fetch missing certificates itself, so it is open only when commands have a network anyway. Without it, programs that use the system's own check, such as Go programs, cannot verify a certificate.
const trustProfile = `(allow mach-lookup (global-name "com.apple.trustd") (global-name "com.apple.trustd.agent"))
`

// baseProfile denies everything, then allows what any command needs apart from files and the network: starting processes, signalling and inspecting its own processes, the system settings programs read at start, terminals, and the system services that look up users and write logs. The environment of the user's other processes can hold API keys, and macOS gives it out in two ways: the procargs settings and the process information call. Either one alone is enough to read it, and the default denial does not cover process information, so both denials are needed. A terminal is open only to the program that made it: macOS gives a process the pty extension for each terminal it opens through /dev/ptmx, so the terminals of the user's other windows stay out of reach. Unix socket connections are not allowed, so local services such as the Docker socket or an SSH agent stay out of reach.
const baseProfile = `(version 1)
(deny default)
(allow process-exec)
(allow process-fork)
(allow signal (target same-sandbox))
(allow process-info* (target same-sandbox))
(allow file-read-metadata)
(allow file-read* (literal "/"))
(allow file-write-data file-ioctl (literal "/dev/null") (literal "/dev/zero") (literal "/dev/tty") (literal "/dev/dtracehelper"))
(allow file-write-data (subpath "/dev/fd"))
(allow pseudo-tty)
(allow file-read* file-write* file-ioctl (literal "/dev/ptmx") (require-all (regex #"^/dev/ttys[0-9]+$") (extension "com.apple.sandbox.pty")))
(allow sysctl-read)
(deny sysctl-read (sysctl-name-regex #"procargs"))
(deny process-info-pidinfo)
(allow process-info-pidinfo (target same-sandbox))
(allow sysctl-write (sysctl-name "kern.grade_cputype"))
(allow iokit-open (iokit-registry-entry-class "RootDomainUserClient"))
(allow ipc-posix-sem)
(allow ipc-posix-shm-read* (ipc-posix-name "apple.shm.notification_center"))
(allow system-mac-syscall (mac-policy-name "vnguard"))
(allow system-fsctl)
(allow mach-lookup
  (global-name "com.apple.system.opendirectoryd.libinfo")
  (global-name "com.apple.system.opendirectoryd.membership")
  (global-name "com.apple.system.DirectoryService.libinfo_v1")
  (global-name "com.apple.system.notification_center")
  (global-name "com.apple.system.logger")
  (global-name "com.apple.logd")
  (global-name "com.apple.diagnosticd")
  (global-name "com.apple.bsd.dirhelper")
  (global-name "com.apple.secinitd")
  (global-name "com.apple.SecurityServer")
  (global-name "com.apple.PowerManagement.control"))
(allow network-outbound (literal "/private/var/run/syslog"))
(allow mach-lookup (global-name "com.apple.FSEvents"))
`

// networkProfile allows connections over IP and name resolution. Unix sockets other than the resolver's stay closed, so turning the network on does not open local services.
const networkProfile = `(allow network-outbound (remote ip))
(allow network-inbound (local ip))
(allow network-bind (local ip))
(allow system-socket)
(allow network-outbound (literal "/private/var/run/mDNSResponder"))
(allow mach-lookup
  (global-name "com.apple.dnssd.service")
  (global-name "com.apple.networkd")
  (global-name "com.apple.ocspd")
  (global-name "com.apple.SystemConfiguration.DNSConfiguration")
  (global-name "com.apple.SystemConfiguration.configd"))
`

// rootsInPlace are the writable roots, and the folders between one root and another that contains it, which could be moved together with the root.
func rootsInPlace(roots []string) []string {
	var paths []string
	for _, root := range roots {
		for path := root; path == root || slices.ContainsFunc(roots, func(other string) bool { return Inside(path, []string{other}) }); path = filepath.Dir(path) {
			if !slices.Contains(paths, path) {
				paths = append(paths, path)
			}
			if path == filepath.Dir(path) {
				break
			}
		}
	}
	return paths
}

// hiddenRegexes is hiddenRegex for every root and pattern.
func hiddenRegexes(roots, patterns []string) []string {
	var expressions []string
	for _, root := range roots {
		for _, pattern := range patterns {
			expressions = append(expressions, hiddenRegex(root, pattern))
		}
	}
	return expressions
}

// gitTemporaryRegexes match the temporary index files that Git names after its process ID, such as index.stash.123 for git stash and next-index-123.lock for a commit of named paths, in each Git directory. Their names are not known in advance, so a fixed path cannot allow them.
func gitTemporaryRegexes(directories []string) []string {
	var expressions []string
	for _, directory := range directories {
		expressions = append(expressions, "^"+regexp.QuoteMeta(directory)+"/(index\\.stash\\.[0-9]+|next-index-[0-9]+)(\\.lock)?$")
	}
	return expressions
}

// hiddenSymlinkTargets returns the resolved targets of existing hidden symbolic links below policy.HiddenRoots so Seatbelt blocks reads through the link or directly at the target. Targets that equal or contain a sandbox root or system path are skipped so a link such as .env.self -> . cannot lock out the sandbox.
func hiddenSymlinkTargets(policy Policy) []string {
	paths := policy.HiddenPaths()
	var targets []string
	seen := map[string]bool{}
	for _, hiddenPath := range paths {
		info, err := os.Lstat(hiddenPath)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		target, err := filepath.EvalSymlinks(hiddenPath)
		if err != nil || target == "" || seen[target] {
			continue
		}
		if coversProtectedRoot(target, policy.HiddenRoots) || coversProtectedRoot(target, policy.WriteRoots) || coversProtectedRoot(target, policy.ReadRoots) || coversProtectedRoot(target, systemPaths) {
			continue
		}
		seen[target] = true
		targets = append(targets, target)
	}
	sort.Strings(targets)
	return targets
}

// coversProtectedRoot reports whether target equals or is an ancestor directory of any path in roots.
func coversProtectedRoot(target string, roots []string) bool {
	cleaned := filepath.Clean(target)
	if cleaned == "/" {
		return true
	}
	prefix := cleaned + string(filepath.Separator)
	for _, root := range roots {
		candidate := filepath.Clean(root)
		if candidate == cleaned || strings.HasPrefix(candidate, prefix) {
			return true
		}
	}
	return slices.Contains(systemPaths, cleaned)
}

// groupLimit is the length at which a group of paths becomes one regular expression, and nestedLimit the length of all groups together from which paths are matched by name instead. macOS compiles the profile for every command: one rule for each of 500 nested repositories takes seconds, a group for the same repositories about a millisecond, and the whole command line may not pass 1 MiB.
const (
	groupLimit  = 4 << 10
	nestedLimit = 256 << 10
)

// nestedGit matches, after the folder of a repository, what must stay read-only in it: the folder itself, its .git, and the hooks, configuration and pointers in there and in the Git directories of its submodules and work trees. The rest of .git stays writable for a normal workflow. Names that may not exist yet match in both cases, because the disk usually ignores case.
var nestedGit = "(/" + caselessRegex(".git") + "(/(" + caselessRegex("modules") + "/.+/|" + caselessRegex("worktrees") + "/[^/]+/)?(" +
	strings.Join([]string{caselessRegex("hooks"), caselessRegex("config"), caselessRegex("commondir"), caselessRegex("config.worktree"), caselessRegex("gitdir")}, "|") + ")(/.*)?)?"

// nestedRegexes turn the nested protections into regular expressions, grouped by root. When there are too many paths for the command line, expressions that match names anywhere below the root take over. Those also stop commands from creating new files of these names, which is stricter but never less safe.
func nestedRegexes(roots []string, protections Protections) []string {
	var expressions []string
	total := 0
	for _, group := range []struct {
		paths    []string
		end      string
		caseless bool
	}{{protections.NestedRepositories, nestedGit + ")?$", false}, {protections.NestedFiles, "(/.*)?$", true}, {protections.NestedFolders, "$", false}} {
		for _, expression := range groupedRegexes(roots, group.paths, group.end, group.caseless) {
			expressions = append(expressions, expression)
			total += len(expression)
		}
	}
	if total <= nestedLimit {
		return expressions
	}
	expressions = nil
	for _, root := range roots {
		below := "^" + regexp.QuoteMeta(root) + "/.+"
		expressions = append(expressions, below+nestedGit+")$")
		for name, paths := range nestedPaths {
			var ends []string
			for _, path := range paths {
				if _, rest, found := strings.Cut(path, "/"); found {
					ends = append(ends, "/"+caselessRegex(rest)+"(/.*)?")
				} else {
					ends = append(ends, "/.*")
				}
			}
			expressions = append(expressions, below+"/"+caselessRegex(name)+"("+strings.Join(ends, "|")+")?$")
		}
	}
	return expressions
}

// groupedRegexes match any of the paths below their roots, followed by end, with many paths in each expression. The walk read the folders from the disk, so they have the names on the disk. With caseless, the last part of a path may not exist yet and matches in both cases.
func groupedRegexes(roots, paths []string, end string, caseless bool) []string {
	byRoot := map[string][]string{}
	for _, path := range paths {
		for _, root := range roots {
			if relative, found := strings.CutPrefix(path, root+"/"); found {
				expression := regexp.QuoteMeta(relative)
				if folder, name, nested := cutLast(relative); caseless && nested {
					expression = regexp.QuoteMeta(folder) + "/" + caselessRegex(name)
				}
				byRoot[root] = append(byRoot[root], expression)
				break
			}
		}
	}
	var expressions []string
	for _, root := range roots {
		for remaining := byRoot[root]; len(remaining) > 0; {
			count, length := 0, 0
			for count < len(remaining) && (count == 0 || length+len(remaining[count]) < groupLimit) {
				length += len(remaining[count]) + 1
				count++
			}
			expressions = append(expressions, "^"+regexp.QuoteMeta(root)+"/("+strings.Join(remaining[:count], "|")+")"+end)
			remaining = remaining[count:]
		}
	}
	return expressions
}

// caselessRegex matches a text in either case, letter by letter, so a rule does not depend on how Seatbelt compares names. macOS 27 ignores case in a regular expression, but Apple does not document that.
func caselessRegex(text string) string {
	var expression strings.Builder
	for _, character := range text {
		if lower, upper := unicode.ToLower(character), unicode.ToUpper(character); lower != upper {
			expression.WriteString("[" + string(lower) + string(upper) + "]")
		} else {
			expression.WriteString(regexp.QuoteMeta(string(character)))
		}
	}
	return expression.String()
}

// hiddenRegex turns a pattern into a regular expression for Seatbelt that matches the hidden path below root, and everything inside it when it is a folder.
func hiddenRegex(root, pattern string) string {
	pattern = strings.Trim(pattern, "/")
	prefix := "^" + regexp.QuoteMeta(root) + "/"
	if !strings.Contains(pattern, "/") {
		prefix += "(.*/)?"
	}
	var expression strings.Builder
	for _, character := range pattern {
		switch character {
		case '*':
			expression.WriteString("[^/]*")
		case '?':
			expression.WriteString("[^/]")
		default:
			// A file created as .ENV is still .env to the user, so both cases match.
			expression.WriteString(caselessRegex(string(character)))
		}
	}
	return prefix + expression.String() + "(/.*)?$"
}
