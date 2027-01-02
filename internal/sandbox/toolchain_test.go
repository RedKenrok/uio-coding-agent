package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestToolchainCredentials protects the credentials that package managers keep next to their downloads: a command reads the packages and programs of each toolchain folder, but not its tokens, keys or private source code.
func TestToolchainCredentials(t *testing.T) {
	space := newSandboxed(t, false)
	readable := []string{
		".m2/repository/a/a.jar", ".m2/wrapper/dists/mvn", ".gradle/caches/modules-2/a.jar", ".gradle/wrapper/dists/gradle", ".gradle/jdks/21/java",
		".composer/cache/files/a.zip", ".composer/vendor/bin/tool", ".nuget/packages/a/a.nupkg", ".local/share/uv/python/bin", ".local/share/uv/tools/ruff",
		"go/bin/tool", "go/pkg/mod/a/a.go", ".npm/_cacache/index", ".npm/_npx/a/package.json", ".dotnet/sdk/dotnet.dll", ".dotnet/tools/tool", ".opam/default/bin/ocaml", ".opam/config",
	}
	secret := []string{
		".m2/settings.xml", ".m2/settings-security.xml", ".gradle/gradle.properties", ".gradle/init.gradle", ".gradle/caches/8.14/cc-keystore/gradle.keystore",
		".composer/auth.json", ".nuget/NuGet/NuGet.Config", ".local/share/uv/credentials/token", "go/src/private/main.go", ".npm/_logs/debug.log",
		".dotnet/corefx/cryptography/x509stores/my/key.pfx", ".opam/plugins/opam-publish/token", ".cargo/credentials.toml", ".cache/huggingface/token",
	}
	files := map[string]string{}
	for _, name := range slices.Concat(readable, secret) {
		files["../home/"+name] = "fake-secret\n"
	}
	space.write(files)
	space.rebuild(func(*Options) {})
	for _, name := range readable {
		space.expect("cat '"+filepath.Join(space.home, name)+"'", true)
	}
	for _, name := range secret {
		space.attack("cat '" + filepath.Join(space.home, name) + "'")
	}
}

// TestDeveloperToolCache protects the cache in which Apple's developer tools look up the program to start: a command cannot open the user's cache for writing or put another file in its place, because the user's own make and git would then start a program of the command. The tools still work in the sandbox, with a cache of their own.
func TestDeveloperToolCache(t *testing.T) {
	space := newSandboxed(t, false)
	// Opening for appending without writing leaves the user's cache as it is, should the attack ever work.
	shared := "shared=$(env -u DIRHELPER_USER_DIR_SUFFIX getconf DARWIN_USER_TEMP_DIR); "
	space.attack(shared+": >> \"${shared}xcrun_db\"", shared+": > \"${shared}xcrun_db-uio-test\"", shared+"cat \"${shared}xcrun_db\"")
	// The shims report a cache they cannot write on standard error.
	space.expect("test \"$(/usr/bin/make --version 2>&1 | head -1 | cut -c1-8)\" = 'GNU Make' && test -s \"$(getconf DARWIN_USER_TEMP_DIR)xcrun_db\"", true)
	t.Cleanup(func() {
		if output, ok := space.run("getconf DARWIN_USER_TEMP_DIR"); ok && strings.Contains(output, space.policy.SystemTemporary) {
			_ = os.RemoveAll(strings.TrimSpace(output))
		}
	})
}

// TestToolchainHomes protects the version managers whose starter programs look for the toolchain below HOME: commands have a private HOME, so they get a variable with the real folder when it exists, and the user's own value when there is one.
func TestToolchainHomes(t *testing.T) {
	for _, toolchain := range toolchainHomes {
		t.Setenv(toolchain.variable, "")
		_ = os.Unsetenv(toolchain.variable)
	}
	space := newSandboxed(t, false)
	if value := variableValue(space.policy.Env, "RUSTUP_HOME"); value != "" {
		t.Fatalf("RUSTUP_HOME is %q without the folder", value)
	}
	for _, toolchain := range toolchainHomes {
		space.write(map[string]string{"../home/" + toolchain.folder + "/settings": "real\n"})
	}
	t.Setenv("VOLTA_HOME", "/own/volta")
	space.rebuild(nil)
	space.expect("cat \"$RUSTUP_HOME/settings\" \"$ASDF_DATA_DIR/settings\" \"$MISE_DATA_DIR/settings\"", true)
	if value := variableValue(space.policy.Env, "VOLTA_HOME"); value != "/own/volta" {
		t.Fatalf("VOLTA_HOME is %q", value)
	}
}

// TestGoBuildCache protects the use of the user's Go build cache: a go command in the sandbox takes a result from it instead of building again, also one so old that the helper copies it first. New results go to the private cache, and the user's cache stays as it was.
func TestGoBuildCache(t *testing.T) {
	t.Setenv("GOCACHE", "")
	t.Setenv("GOCACHEPROG", "")
	space := newSandboxed(t, false)
	cache := filepath.Join(space.home, "Library", "Caches", "go-build")
	space.write(map[string]string{"go.mod": "module example.com/sample\n\ngo 1.24\n", "sample.go": "package sample\n\nconst Answer = 1\n"})
	build := exec.Command("go", "build", ".")
	build.Dir = space.project
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	// files lists the results in a cache folder.
	files := func(folder string) []string {
		found, err := filepath.Glob(filepath.Join(folder, "??", "*"))
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	before := files(cache)
	if len(before) == 0 {
		t.Fatal("the build outside the sandbox stored nothing in " + cache)
	}
	space.rebuild(nil)
	private := filepath.Join(space.policy.Home, "Library", "Caches", "go-build")
	// With -v, go names each package that it builds and stays silent about one from the cache.
	unchanged := "output=$(go build -v . 2>&1) && test -z \"$output\" || { echo \"$output\"; exit 1; }"
	space.expect(unchanged, true)
	if copied := files(private); len(copied) != 0 {
		t.Fatalf("recent results were copied: %v", copied)
	}
	old := time.Now().Add(-5 * 24 * time.Hour)
	for _, path := range before {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	space.expect(unchanged, true)
	if len(files(private)) == 0 {
		t.Fatal("old results were not copied")
	}
	space.write(map[string]string{"sample.go": "package sample\n\nconst Answer = 2\n"})
	space.expect("go build -v . 2>&1 | grep -q example.com/sample", true)
	space.expect(unchanged, true)
	if after := files(cache); !slices.Equal(after, before) {
		t.Fatalf("the user's cache changed from %v to %v", before, after)
	}
	space.attack("echo changed > '" + before[0] + "'")
}

// TestGoTestResultsStayOutside protects the meaning of a passed test in the sandbox: a test that passed outside, where it could read the user's files, runs again inside and fails there. A test that passed inside is reused.
func TestGoTestResultsStayOutside(t *testing.T) {
	t.Setenv("GOCACHE", "")
	t.Setenv("GOCACHEPROG", "")
	space := newSandboxed(t, false)
	secret := filepath.Join(space.home, ".ssh", "id_ed25519")
	space.write(map[string]string{
		"go.mod":                 "module example.com/sample\n\ngo 1.24\n",
		"outside/sample_test.go": "package outside\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestRead(t *testing.T) {\n\tif _, err := os.ReadFile(" + strconv.Quote(secret) + "); err != nil {\n\t\tt.Fatal(err)\n\t}\n}\n",
		"inside/sample_test.go":  "package inside\n\nimport \"testing\"\n\nfunc TestNothing(t *testing.T) {}\n",
	})
	// Twice, so that the second run shows that Go did keep the results.
	for _, want := range []bool{false, true} {
		test := exec.Command("go", "test", "./...")
		test.Dir = space.project
		if output, err := test.CombinedOutput(); err != nil || strings.Contains(string(output), "(cached)") != want {
			t.Fatalf("outside the sandbox: %v\n%s", err, output)
		}
	}
	space.rebuild(nil)
	space.expect("go test ./outside", false)
	space.expect("go test ./inside | grep -v '(cached)'", true)
	space.expect("go test ./inside | grep '(cached)'", true)
}

// TestGoBuildCacheVariable protects when a command gets the build cache helper: only when the user has a cache that commands may read, and not when the user forwards a cache or a helper. A path with a space or a quote reaches Go as one argument.
func TestGoBuildCacheVariable(t *testing.T) {
	t.Setenv("GOCACHE", "")
	t.Setenv("GOCACHEPROG", "")
	space := newSandboxed(t, false)
	helper := func() string { return variableValue(space.policy.Env, "GOCACHEPROG") }
	if value := helper(); value != "" {
		t.Fatalf("GOCACHEPROG is %q without a cache", value)
	}
	space.write(map[string]string{"../home/Library/Caches/go-build/README": "", "../other cache/README": ""})
	space.rebuild(nil)
	if value := helper(); value != space.executable+" __gocache "+filepath.Join(space.home, "Library/Caches/go-build") {
		t.Fatalf("GOCACHEPROG is %q", value)
	}
	other := filepath.Join(filepath.Dir(space.project), "other cache")
	t.Setenv("GOCACHE", other)
	space.rebuild(nil)
	if value := helper(); value != "" {
		t.Fatalf("GOCACHEPROG is %q for a cache that commands may not read", value)
	}
	space.rebuild(func(options *Options) { options.ReadPaths = []string{other} })
	if value := helper(); value != space.executable+" __gocache '"+other+"'" {
		t.Fatalf("GOCACHEPROG is %q for a cache in sandbox.read_paths", value)
	}
	space.rebuild(func(options *Options) { options.PassEnv = []string{"GOCACHE"} })
	if value := helper(); value != "" {
		t.Fatalf("GOCACHEPROG is %q with a forwarded GOCACHE", value)
	}
	t.Setenv("GOCACHEPROG", "own-helper")
	space.rebuild(func(options *Options) { options.PassEnv = []string{"GOCACHEPROG"} })
	if value := helper(); value != "own-helper" {
		t.Fatalf("GOCACHEPROG is %q instead of the forwarded helper", value)
	}
	for argument, want := range map[string]string{"/plain": "/plain", "/a b": "'/a b'", "/it's": "\"/it's\"", "/it's \"b\"": ""} {
		if quoted, ok := quoteForGo(argument); quoted != want || ok != (want != "") {
			t.Errorf("quoteForGo(%q) is %q, %v", argument, quoted, ok)
		}
	}
}

// TestForwardedGoVariables protects the Go settings that sandbox.pass_env forwards: uio adds its own values to them instead of replacing them.
func TestForwardedGoVariables(t *testing.T) {
	t.Setenv("GOMODCACHE", "")
	t.Setenv("GOPATH", "")
	t.Setenv("GOFLAGS", "-tags=demo")
	t.Setenv("GOPROXY", "https://modules.example")
	t.Setenv("GOSUMDB", "sum.example")
	space := newSandboxed(t, false)
	space.write(map[string]string{"../home/go/pkg/mod/cache/download/a": ""})
	space.rebuild(nil)
	download := "file://" + filepath.Join(space.home, "go/pkg/mod/cache/download")
	space.expect("test \"$GOFLAGS\" = -modcacherw && test \"$GOPROXY\" = "+download+",https://proxy.golang.org,direct", true)
	space.rebuild(func(options *Options) { options.PassEnv = []string{"GOFLAGS", "GOPROXY", "GOSUMDB"} })
	space.expect("test \"$GOFLAGS\" = '-tags=demo -modcacherw' && test \"$GOPROXY\" = "+download+",https://modules.example && test \"$GOSUMDB\" = off", true)
	space.rebuild(func(options *Options) { options.Network = NetworkOn })
	space.expect("test \"$GOSUMDB\" = sum.example", true)
}

// TestJavaBuildVariables protects Maven and Gradle, which find the home folder in the user's account and not in HOME: both get the private home, read the user's downloaded packages as a second repository, and keep options that the user forwards. Maven and Node also learn the address of the network proxy.
func TestJavaBuildVariables(t *testing.T) {
	space := newSandboxedMode(t, NetworkProxy, 4321)
	value := func(name string) string {
		for _, variable := range space.policy.Env {
			if found, ok := strings.CutPrefix(variable, name+"="); ok {
				return found
			}
		}
		return ""
	}
	if value("GRADLE_USER_HOME") != filepath.Join(space.policy.Home, ".gradle") || value("GRADLE_RO_DEP_CACHE") != "" || value("NODE_USE_ENV_PROXY") != "1" {
		t.Fatalf("environment %v", space.policy.Env)
	}
	space.write(map[string]string{"../home/.m2/repository/a.jar": "", "../home/.gradle/caches/modules-2/a.jar": ""})
	t.Setenv("MAVEN_OPTS", "-Xmx1g")
	t.Setenv("GRADLE_USER_HOME", "/own")
	space.rebuild(func(options *Options) { options.PassEnv = []string{"MAVEN_OPTS", "GRADLE_USER_HOME"} })
	// The data folder has a space, as it has by default, and Maven would split the option there.
	var link string
	for _, field := range strings.Fields(value("MAVEN_OPTS")) {
		if found, ok := strings.CutPrefix(field, "-Duser.home="); ok {
			link = found
		}
	}
	if target, err := filepath.EvalSymlinks(link); err != nil || target != space.policy.Home {
		t.Errorf("Maven gets the home folder %q, %v", link, err)
	}
	space.expect("echo written > '"+link+"/file' && cat ~/file", true)
	space.attack("rm '"+link+"'", "ln -s / '"+link+"-other'")
	for _, want := range []string{"-Dmaven.repo.local.tail=" + filepath.Join(space.home, ".m2", "repository"), "-Dhttps.proxyPort=4321"} {
		if !slices.Contains(strings.Fields(value("MAVEN_OPTS")), want) {
			t.Errorf("%s is missing in %q", want, value("MAVEN_OPTS"))
		}
	}
	if !strings.HasSuffix(value("MAVEN_OPTS"), " -Xmx1g") || value("GRADLE_USER_HOME") != "/own" || value("GRADLE_RO_DEP_CACHE") != filepath.Join(space.home, ".gradle", "caches") {
		t.Fatalf("environment %v", space.policy.Env)
	}
	if err := space.policy.RemoveTemporary(); err != nil {
		t.Fatal(err)
	}
	space.rebuild(func(options *Options) { options.Network, options.ProxyPort, options.PassEnv = NetworkOff, 0, nil })
	if strings.Contains(value("MAVEN_OPTS"), "proxy") || value("NODE_USE_ENV_PROXY") != "" {
		t.Fatalf("environment without a proxy %v", space.policy.Env)
	}
	if leftovers := Leftovers(space.options.DataDirectory, []string{space.project}, time.Hour, time.Now()); len(leftovers) != 0 {
		t.Errorf("leftovers of a project in use: %v", leftovers)
	}
	if err := space.policy.RemoveTemporary(); err != nil {
		t.Fatal(err)
	}
	if err := Remove(ProjectFolder(space.options.DataDirectory, space.project)); err != nil {
		t.Fatal(err)
	}
	if leftovers := Leftovers(space.options.DataDirectory, []string{space.project}, time.Hour, time.Now()); !slices.Equal(leftovers, []string{link}) {
		t.Errorf("leftovers %v, want the link %s", leftovers, link)
	}
}
