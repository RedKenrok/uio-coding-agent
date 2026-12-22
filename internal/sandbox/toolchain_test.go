package sandbox

import (
	"os"
	"path/filepath"
	"slices"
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
	space.rebuild(func(options *Options) { options.Network, options.ProxyPort, options.PassEnv = NetworkOff, 0, nil })
	if strings.Contains(value("MAVEN_OPTS"), "proxy") || value("NODE_USE_ENV_PROXY") != "" {
		t.Fatalf("environment without a proxy %v", space.policy.Env)
	}
	if leftovers := Leftovers(space.options.DataDirectory, []string{space.project}, time.Hour, time.Now()); len(leftovers) != 0 {
		t.Errorf("leftovers of a project in use: %v", leftovers)
	}
	if err := Remove(ProjectFolder(space.options.DataDirectory, space.project)); err != nil {
		t.Fatal(err)
	}
	if leftovers := Leftovers(space.options.DataDirectory, []string{space.project}, time.Hour, time.Now()); !slices.Equal(leftovers, []string{link}) {
		t.Errorf("leftovers %v, want the link %s", leftovers, link)
	}
}
