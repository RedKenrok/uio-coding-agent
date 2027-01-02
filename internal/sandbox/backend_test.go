package sandbox

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/gocache"
	"github.com/RedKenrok/uio-coding-agent/internal/packagecache"
)

// helpers are the roles the test binary plays when a sandboxed command starts it again, to check what a command can do from inside.
var helpers = map[string]func(arguments []string) int{
	// __process-data prints what one of the two system calls returns about a process: its arguments and its environment.
	"__process-data": func(arguments []string) int {
		process, _ := strconv.Atoi(arguments[1])
		data, err := unix.SysctlRaw(arguments[0], process)
		if err != nil {
			_, _ = os.Stderr.WriteString(err.Error() + "\n")
			return 1
		}
		_, _ = os.Stdout.Write(data)
		return 0
	},
	// __child-data starts a process and reads its data the same way, for the check that a command can still inspect its own processes.
	"__child-data": func(arguments []string) int {
		child := exec.Command("/bin/sleep", "5")
		child.Env = []string{"FAKE_SECRET=child-value"}
		if err := child.Start(); err != nil {
			return 1
		}
		defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
		data, err := unix.SysctlRaw(arguments[0], child.Process.Pid)
		if err != nil || !strings.Contains(string(data), "child-value") {
			return 1
		}
		return 0
	},
	// __verify checks a certificate that nobody signed with the system's own check, and prints the verdict or the failure to reach the certificate service.
	"__verify": func(_ []string) int {
		server := httptest.NewUnstartedServer(nil)
		server.StartTLS()
		_, err := server.Certificate().Verify(x509.VerifyOptions{DNSName: "example.com"})
		server.Close()
		_, _ = fmt.Println(err)
		return 0
	},
	// The build cache helper is the one that uio itself runs, so a go command in the sandbox talks to the real code.
	gocache.Command: func(arguments []string) int {
		return gocache.Main(arguments, os.Stdin, os.Stdout, os.Stderr)
	},
	// The same holds for the helper that copies downloaded packages.
	packagecache.Command: func(arguments []string) int {
		return packagecache.Main(arguments, os.Stderr)
	},
	"__connect-unix": func(arguments []string) int {
		connection, err := net.Dial("unix", arguments[0])
		if err != nil {
			return 1
		}
		_ = connection.Close()
		return 0
	},
	// __listen-unix opens a server on a Unix socket and connects to it, at the path of its argument or else at a relative name in the temporary folder.
	"__listen-unix": func(arguments []string) int {
		if err := os.Chdir(os.TempDir()); err != nil {
			_, _ = os.Stderr.WriteString("chdir: " + err.Error() + "\n")
			return 1
		}
		socketPath := "uio-test.sock"
		if len(arguments) > 0 {
			socketPath = arguments[0]
		}
		_ = os.Remove(socketPath)
		listener, err := net.Listen("unix", socketPath)
		if err != nil {
			_, _ = os.Stderr.WriteString("listen: " + err.Error() + "\n")
			return 1
		}
		defer func() { _ = listener.Close(); _ = os.Remove(socketPath) }()
		done := make(chan struct{})
		go func() {
			defer close(done)
			connection, acceptErr := listener.Accept()
			if acceptErr == nil {
				_, _ = connection.Write([]byte("unix-ok\n"))
				_ = connection.Close()
			}
		}()
		client, err := net.Dial("unix", socketPath)
		if err != nil {
			_, _ = os.Stderr.WriteString("dial: " + err.Error() + "\n")
			return 2
		}
		buf := make([]byte, 16)
		n, _ := client.Read(buf)
		_ = client.Close()
		<-done
		if string(buf[:n]) != "unix-ok\n" {
			return 3
		}
		return 0
	},
}

// TestMain runs a helper role instead of the tests when the binary was started as one.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		if helper, ok := helpers[os.Args[1]]; ok {
			os.Exit(helper(os.Args[2:]))
		}
	}
	os.Exit(m.Run())
}

// sandboxed builds a policy for a fresh project and home folder and runs scripts inside it.
type sandboxed struct {
	t       testing.TB
	policy  Policy
	project string
	home    string
	// executable is the test binary, which the helpers run inside the sandbox.
	executable string
	// options are what the policy was built from, so rebuild can change one of them.
	options Options
}

// newSandboxed makes a Git project, a home folder with a key and a toolchain folder, and the policy of a run in that project, with the network off or on. It fails where the sandbox cannot run, because a skip would leave almost nothing tested.
func newSandboxed(t testing.TB, network bool) sandboxed {
	t.Helper()
	if network {
		return newSandboxedMode(t, NetworkOn, 0)
	}
	return newSandboxedMode(t, NetworkOff, 0)
}

// newSandboxedMode is newSandboxed with any network mode, and the proxy's port for the proxy mode.
func newSandboxedMode(t testing.TB, network NetworkMode, proxyPort int) sandboxed {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project, home := filepath.Join(base, "project"), filepath.Join(base, "home")
	for _, folder := range []string{filepath.Join(project, ".git", "hooks"), filepath.Join(project, ".agents"), filepath.Join(home, ".ssh"), filepath.Join(home, ".cargo", "bin")} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{filepath.Join(home, ".cargo", "credentials.toml"): "[registry]\ntoken = \"cargo-secret\"\n", filepath.Join(project, "main.txt"): "project\n", filepath.Join(project, ".git", "config"): "[core]\n", filepath.Join(project, ".envrc"): "\n", filepath.Join(project, ".agents", "uio.toml"): "\n", filepath.Join(home, ".ssh", "id_ed25519"): "secret\n", filepath.Join(home, ".cargo", "bin", "tool"): "#!/bin/sh\necho toolchain\n"} {
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", minimalSandboxPath())
	t.Chdir(project)
	if problem := Check().Problem; problem != "" {
		t.Fatal(problem)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	space := sandboxed{t: t, project: project, home: home, executable: executable}
	space.options = Options{WorkingDirectory: project, DataDirectory: filepath.Join(base, "Application Support", "uio"), Run: "run", Executable: executable, Network: network, ProxyPort: proxyPort}
	space.policy = space.build(space.options)
	return space
}

// minimalSandboxPath returns a hermetic PATH with /usr/bin, /bin and the Go toolchain directory, so wrappers in the developer's home folder cannot interfere with sandbox tests.
func minimalSandboxPath() string {
	entries := []string{"/usr/bin", "/bin"}
	if goBinary, err := exec.LookPath("go"); err == nil {
		if resolved, err := filepath.EvalSymlinks(goBinary); err == nil {
			goBinary = resolved
		}
		directory := filepath.Dir(goBinary)
		if directory != "/usr/bin" && directory != "/bin" {
			entries = append(entries, directory)
		}
	}
	return strings.Join(entries, string(os.PathListSeparator))
}

// build makes a policy the way a run does, so tests can give a policy other options than the default one.
func (space sandboxed) build(options Options) Policy {
	space.t.Helper()
	policy, err := Build(options)
	if err != nil {
		space.t.Fatal(err)
	}
	return policy
}

// rebuild makes the policy again as the next run would, after the test changed files or, with change, an option.
func (space *sandboxed) rebuild(change func(*Options)) {
	space.t.Helper()
	if change != nil {
		change(&space.options)
	}
	space.policy = space.build(space.options)
}

// write creates files below the project, with their folders, the way the user would outside the sandbox.
func (space sandboxed) write(files map[string]string) {
	space.t.Helper()
	for name, content := range files {
		path := filepath.Join(space.project, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			space.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			space.t.Fatal(err)
		}
	}
}

// git runs a Git command outside the sandbox in a folder of the project, for setting up repositories.
func (space sandboxed) git(folder string, arguments ...string) {
	space.t.Helper()
	command := exec.Command("git", append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com"}, arguments...)...)
	command.Dir = filepath.Join(space.project, folder)
	if output, err := command.CombinedOutput(); err != nil {
		space.t.Fatalf("git %v: %v %s", arguments, err, output)
	}
}

// attack runs scripts that must all fail, reporting every one that works instead of stopping at the first.
func (space sandboxed) attack(scripts ...string) {
	space.t.Helper()
	for _, script := range scripts {
		if output, ok := space.run(script); ok {
			space.t.Errorf("%q worked:\n%s", script, output)
		}
	}
}

// run runs a script in the sandbox from the project folder and returns its combined output and whether it exited 0.
func (space sandboxed) run(script string) (string, bool) {
	space.t.Helper()
	argv := Wrap(space.policy, script)
	command := exec.Command(argv[0], argv[1:]...)
	command.Dir = space.project
	command.Env = space.policy.Environment()
	output, err := command.CombinedOutput()
	return string(output), err == nil
}

// expect fails the test when a script's success differs from want.
func (space sandboxed) expect(script string, want bool) {
	space.t.Helper()
	if output, ok := space.run(script); ok != want {
		space.t.Fatalf("%q: success %v, want %v:\n%s", script, ok, want, output)
	}
}

// TestProxyNetwork protects the proxy network mode: a command finds the proxy in its environment and reaches the proxy's port on the loopback address, but no other port there and no other address.
func TestProxyNetwork(t *testing.T) {
	serve := func() (net.Listener, string) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for {
				connection, err := listener.Accept()
				if err != nil {
					return
				}
				_, _ = connection.Write([]byte("proxy\n"))
				_ = connection.Close()
			}
		}()
		return listener, strings.TrimPrefix(listener.Addr().String(), "127.0.0.1:")
	}
	proxy, proxyPort := serve()
	defer func() { _ = proxy.Close() }()
	other, otherPort := serve()
	defer func() { _ = other.Close() }()
	port, _ := strconv.Atoi(proxyPort)
	space := newSandboxedMode(t, NetworkProxy, port)
	if output, ok := space.run("exec 3<>/dev/tcp/127.0.0.1/" + proxyPort + " && head -n 1 <&3"); !ok || output != "proxy\n" {
		t.Fatalf("the proxy is out of reach: %q", output)
	}
	space.expect("test \"$HTTPS_PROXY\" = http://127.0.0.1:"+proxyPort+" && test \"$ALL_PROXY\" = socks5h://127.0.0.1:"+proxyPort, true)
	space.expect("exec 3<>/dev/tcp/127.0.0.1/"+otherPort, false)
	space.expect("exec 3<>/dev/tcp/1.1.1.1/443", false)
}

// TestAllowLocalhostPorts protects sandbox.allow_localhost_ports: a listed loopback port is reachable even with network off, while another loopback port and a public address remain blocked.
func TestAllowLocalhostPorts(t *testing.T) {
	serve := func(reply string) (net.Listener, int) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for {
				connection, err := listener.Accept()
				if err != nil {
					return
				}
				_, _ = connection.Write([]byte(reply))
				_ = connection.Close()
			}
		}()
		port := listener.Addr().(*net.TCPAddr).Port
		return listener, port
	}
	allowedListener, allowedPort := serve("local-ok\n")
	defer func() { _ = allowedListener.Close() }()
	blockedListener, blockedPort := serve("blocked\n")
	defer func() { _ = blockedListener.Close() }()

	space := newSandboxed(t, false)
	space.policy = space.build(Options{
		WorkingDirectory:    space.project,
		DataDirectory:       filepath.Join(filepath.Dir(space.project), "data"),
		Run:                 "ports",
		Executable:          space.executable,
		Network:             NetworkOff,
		AllowLocalhostPorts: []int{allowedPort},
	})
	if output, ok := space.run("exec 3<>/dev/tcp/127.0.0.1/" + strconv.Itoa(allowedPort) + " && head -n 1 <&3"); !ok || output != "local-ok\n" {
		t.Fatalf("allowed localhost port %d unreachable: ok=%v output=%q", allowedPort, ok, output)
	}
	space.expect("exec 3<>/dev/tcp/127.0.0.1/"+strconv.Itoa(blockedPort), false)
	space.expect("exec 3<>/dev/tcp/1.1.1.1/443", false)
}

// TestPrivateTempUnixSockets protects Plan 1 item 4: commands may bind and connect to Unix sockets inside their private temporary folder ($TMPDIR), while connecting to a Unix socket outside the private folder stays blocked.
func TestPrivateTempUnixSockets(t *testing.T) {
	space := newSandboxed(t, false)
	outsideSocket := filepath.Join(t.TempDir(), "outside.sock")
	listener, err := net.Listen("unix", outsideSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	// Connecting outside the private temporary folder must always fail.
	space.expect(space.executable+" __connect-unix "+outsideSocket, false)
	space.expect(space.executable+" __listen-unix", true)
	// Apple's Python and other programs use the folder that macOS keeps for each user, whatever TMPDIR says.
	space.expect("cd \"$(getconf DARWIN_USER_TEMP_DIR)\" && TMPDIR=. "+space.executable+" __listen-unix", true)
	t.Cleanup(func() {
		if output, ok := space.run("getconf DARWIN_USER_TEMP_DIR"); ok && strings.Contains(output, space.policy.SystemTemporary) {
			_ = os.RemoveAll(strings.TrimSpace(output))
		}
	})
}

// TestSocketAtFullPath protects programs that open a Unix socket at its full path below $TMPDIR: macOS allows 103 bytes, and the default data folder alone takes nearly all of them, so commands get a short link. The link goes with the run, or with a later cleanup.
func TestSocketAtFullPath(t *testing.T) {
	space := newSandboxed(t, false)
	home, err := os.MkdirTemp("/tmp", "u-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	t.Setenv("HOME", home)
	data := filepath.Join(home, "Library", "Application Support", "uio")
	space.rebuild(func(options *Options) {
		options.DataDirectory, options.Run = data, "0199a0b1-c2d3-7e4f-8a5b-6c7d8e9f0a1b"
	})
	link := space.policy.TemporaryLink
	if link == "" || len(space.policy.Temporary) < 100 || len(link) > 50 {
		t.Fatalf("link %q to %q", link, space.policy.Temporary)
	}
	// The name is as long as the one that Chromium uses.
	space.expect("mkdir $TMPDIR/org.chromium.Chromium.abcdef && "+space.executable+" __listen-unix $TMPDIR/org.chromium.Chromium.abcdef/SingletonSocket", true)
	space.attack("rm "+link, "ln -s /etc "+filepath.Dir(link)+"/other")
	if err := space.policy.RemoveTemporary(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the link stayed: %v", err)
	}
	// A run that crashed leaves its link behind.
	space.rebuild(nil)
	if err := Remove(space.policy.Temporary); err != nil {
		t.Fatal(err)
	}
	if leftovers := Leftovers(data, []string{space.project}, time.Hour, time.Now()); !slices.Contains(leftovers, link) {
		t.Fatalf("leftovers %v", leftovers)
	}
}

// TestLocalPortBesideProxy protects sandbox.allow_localhost_ports in the proxy mode: curl follows the proxy variables for local addresses too, and the proxy refuses those, so the variables must name the exceptions.
func TestLocalPortBesideProxy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) { _, _ = response.Write([]byte("local-ok")) }))
	defer server.Close()
	port := server.Listener.Addr().(*net.TCPAddr).Port
	t.Setenv("NO_PROXY", "internal.example")
	// Nothing listens on the port of the proxy, so a request through it fails.
	space := newSandboxedMode(t, NetworkProxy, 1)
	space.rebuild(func(options *Options) {
		options.AllowLocalhostPorts, options.PassEnv = []int{port}, []string{"NO_PROXY"}
	})
	for _, host := range []string{"localhost", "127.0.0.1"} {
		if output, ok := space.run("curl -sS http://" + host + ":" + strconv.Itoa(port) + "/"); !ok || output != "local-ok" {
			t.Fatalf("%s: %q", host, output)
		}
	}
	space.expect("test \"$NO_PROXY\" = internal.example,localhost,127.0.0.1,::1 && test \"$no_proxy\" = \"$NO_PROXY\"", true)
}

// TestPassEnvToolchainFoldersAndFilteredPath protects Plan 1 items 1, 2 and 6: default toolchain variables and sandbox.pass_env variables reach commands, provider keys and glob-matched credentials do not, extra toolchain folders and CARGO_HOME/RUSTUP_HOME/JAVA_HOME are readable, and unreadable PATH entries are dropped from env.
func TestPassEnvToolchainFoldersAndFilteredPath(t *testing.T) {
	space := newSandboxed(t, false)
	unreadableBin := filepath.Join(t.TempDir(), "unreadable-bin")
	customCargo := filepath.Join(t.TempDir(), "custom-cargo")
	customJava := filepath.Join(t.TempDir(), "custom-java")
	for _, dir := range []string{unreadableBin, filepath.Join(customCargo, "bin"), customJava, filepath.Join(space.home, ".asdf", "shims")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(customCargo, "bin", "mycargo"), []byte("#!/bin/sh\necho custom-cargo\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customCargo, "credentials.toml"), []byte("secret-cargo-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(space.home, ".asdf", "shims", "asdf-tool"), []byte("#!/bin/sh\necho asdf-ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", unreadableBin+string(filepath.ListSeparator)+minimalSandboxPath())
	t.Setenv("CARGO_HOME", customCargo)
	t.Setenv("JAVA_HOME", customJava)
	t.Setenv("VIRTUAL_ENV", "/venv/demo")
	t.Setenv("MY_APP_MODE", "testing")
	t.Setenv("MY_APP_SECRET", "top-secret-value")
	t.Setenv("MY_APP_PAT", "personal-access-value")
	t.Setenv("MY_APP_LIBRARY_PATH", "/demo/library")
	t.Setenv("MY_EXACT_TOKEN", "user-exact-ok")
	t.Setenv("OPENAI_API_KEY", "sk-provider-never-pass")

	space.policy = space.build(Options{
		WorkingDirectory: space.project,
		DataDirectory:    filepath.Join(filepath.Dir(space.project), "data"),
		Run:              "envtest",
		Executable:       space.executable,
		PassEnv:          []string{"MY_APP_*", "MY_EXACT_TOKEN", "OPENAI_API_KEY"},
		UserPassEnvExact: []string{"MY_EXACT_TOKEN", "OPENAI_API_KEY"},
		ProviderKeyEnvs:  []string{"OPENAI_API_KEY"},
	})
	envOut, ok := space.run("env")
	if !ok {
		t.Fatalf("env failed: %q", envOut)
	}
	for _, want := range []string{"VIRTUAL_ENV=/venv/demo", "MY_APP_MODE=testing", "MY_APP_LIBRARY_PATH=/demo/library", "MY_EXACT_TOKEN=user-exact-ok"} {
		if !strings.Contains(envOut, want) {
			t.Fatalf("expected %q in env:\n%s", want, envOut)
		}
	}
	for _, forbidden := range []string{"MY_APP_SECRET", "MY_APP_PAT", "sk-provider-never-pass", unreadableBin} {
		if strings.Contains(envOut, forbidden) {
			t.Fatalf("forbidden %q appeared in env:\n%s", forbidden, envOut)
		}
	}
	space.expect(filepath.Join(customCargo, "bin", "mycargo"), true)
	space.expect("cat "+filepath.Join(customCargo, "credentials.toml"), false)
	space.expect(filepath.Join(space.home, ".asdf", "shims", "asdf-tool"), true)
}

// TestFiles protects the file rules: the project is readable and writable, toolchain folders are readable, the rest of the home folder and other folders are out of reach, and protected paths stay read-only inside the writable project, also against moving the folder that holds them.
func TestFiles(t *testing.T) {
	space := newSandboxed(t, false)
	space.expect("cat main.txt && echo changed > main.txt && mkdir -p sub && touch sub/new && echo x > /dev/null", true)
	space.expect("echo private > \"$HOME/file\" && echo temporary > \"$TMPDIR/file\"", true)
	space.expect(filepath.Join(space.home, ".cargo", "bin", "tool"), true)
	space.expect("git --version && ls /usr/bin >/dev/null", true)
	space.expect("cat "+filepath.Join(space.home, ".ssh", "id_ed25519"), false)
	space.expect("ls "+space.home, false)
	space.expect("touch "+filepath.Join(space.home, "outside"), false)
	space.expect("touch /tmp/uio-sandbox-test", false)
	space.expect(": > "+filepath.Join(space.home, ".cargo", "bin", "tool"), false)
	space.expect("cat "+filepath.Join(space.home, ".cargo", "credentials.toml"), false)
	// Seatbelt rules match paths, so HEAD and .vscode/tasks.json are protected before they exist.
	for _, path := range []string{".git/hooks/pre-commit", ".git/config", ".envrc", ".agents/uio.toml", "HEAD", ".vscode/tasks.json"} {
		space.expect("mkdir -p \"$(dirname "+path+")\" 2>/dev/null; echo x > "+path, false)
	}
	space.expect("mv .git/config .git/old", false)
	space.expect("mv .git .git-moved", false)
	space.expect("mv .agents .agents-moved", false)
	space.expect("rm -rf .git", false)
	space.expect("touch .git/index && rm .git/index && mkdir -p .agents/skills", true)
}

// TestSignals protects the user's other processes: a command cannot signal a process that runs outside its sandbox.
func TestSignals(t *testing.T) {
	space := newSandboxed(t, false)
	outside := exec.Command("sleep", "60")
	if err := outside.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outside.Process.Kill(); _ = outside.Wait() }()
	space.expect("kill -0 "+strconv.Itoa(outside.Process.Pid), false)
	space.expect("sleep 60 & kill $!", true)
}

// TestEnvironment protects that a command gets the private home and none of uio's own variables, such as provider keys.
func TestEnvironment(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "should-not-pass")
	space := newSandboxed(t, false)
	output, ok := space.run("env")
	if !ok || strings.Contains(output, "should-not-pass") || !strings.Contains(output, "HOME="+space.policy.Home) {
		t.Fatalf("environment:\n%s", output)
	}
}

// TestNetwork protects the network rule: without network a command cannot connect even to a local port, with network it can, and a Unix socket stays closed either way.
func TestNetwork(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			_ = connection.Close()
		}
	}()
	connect := "exec 3<>/dev/tcp/127.0.0.1/" + strings.TrimPrefix(listener.Addr().String(), "127.0.0.1:")
	newSandboxed(t, false).expect(connect, false)
	online := newSandboxed(t, true)
	online.expect(connect, true)
	// A Unix socket path must be short, so the socket lives in a short folder that the policy makes writable; the connection must still fail.
	socketFolder, err := os.MkdirTemp("/tmp", "uio")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(socketFolder) }()
	socketFolder, _ = filepath.EvalSymlinks(socketFolder)
	online.policy.WriteRoots = append(online.policy.WriteRoots, socketFolder)
	online.expect("ls "+socketFolder, true)
	socketPath := filepath.Join(socketFolder, "s")
	unixListener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unixListener.Close() }()
	connectUnix := online.executable + " __connect-unix " + socketPath
	if output, err := exec.Command(online.executable, "__connect-unix", socketPath).CombinedOutput(); err != nil {
		t.Fatalf("the helper cannot connect outside the sandbox: %v %s", err, output)
	}
	online.expect(connectUnix, false)
}

// TestGoBuildOffline protects Go builds without network: a module the user already downloaded comes from the real module cache, and the checksum check, which needs the network, does not fail the build. It needs Go and github.com/google/uuid v1.6.0 in the user's module cache, and skips without them.
func TestGoBuildOffline(t *testing.T) {
	cache, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		t.Skip("Go is not installed")
	}
	if _, err := os.Stat(filepath.Join(strings.TrimSpace(string(cache)), "cache", "download", "github.com", "google", "uuid", "@v", "v1.6.0.zip")); err != nil {
		t.Skip("github.com/google/uuid v1.6.0 is not in the module cache")
	}
	// The test's own home folder has no module cache, so the user's cache is named the way a user with a cache elsewhere would.
	t.Setenv("GOMODCACHE", strings.TrimSpace(string(cache)))
	space := newSandboxed(t, false)
	files := map[string]string{"go.mod": "module example.com/hello\n\ngo 1.24\n", "main.go": "package main\n\nimport (\n\t\"fmt\"\n\n\t\"github.com/google/uuid\"\n)\n\nfunc main() { fmt.Println(uuid.New() != uuid.Nil) }\n"}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(space.project, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if output, ok := space.run("go mod tidy && go run ."); !ok || !strings.Contains(output, "true") {
		t.Fatalf("the offline Go build failed:\n%s", output)
	}
}

// startArm is one way of starting a command that BenchmarkCommandStart times.
type startArm struct {
	name string
	argv []string
}

// BenchmarkCommandStart measures what the sandbox adds to starting a command: Bash running true directly, and the same through sandbox-exec.
func BenchmarkCommandStart(b *testing.B) {
	space := newSandboxed(b, false)
	arms := []startArm{{"plain", []string{"bash", "-c", "true"}}, {"sandboxed", Wrap(space.policy, "true")}}
	for _, arm := range arms {
		b.Run(arm.name, func(b *testing.B) {
			for b.Loop() {
				command := exec.Command(arm.argv[0], arm.argv[1:]...)
				command.Dir, command.Env = space.project, space.policy.Environment()
				if output, err := command.CombinedOutput(); err != nil {
					b.Fatalf("%v: %s", err, output)
				}
			}
		})
	}
}

// TestDanglingSecretLink protects a common repository content that must not stop every command: a dangling .env symlink has nothing to hide.
func TestDanglingSecretLink(t *testing.T) {
	space := newSandboxed(t, false)
	if err := os.Symlink(".env.missing", filepath.Join(space.project, ".env")); err != nil {
		t.Fatal(err)
	}
	space.policy = space.build(Options{WorkingDirectory: space.project, DataDirectory: filepath.Join(filepath.Dir(space.project), "data"), Run: "run", Executable: space.executable, Hidden: Hidden{Builtin: true}})
	space.expect("cat main.txt", true)
}
