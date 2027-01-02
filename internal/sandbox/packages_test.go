package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// exists reports whether there is something at a path.
func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// TestPreparePackages protects the copy of downloaded packages: the private home gets those of the package managers that a file in the project names, also in a subfolder, and none of the others. A command can change its copy and not the original.
func TestPreparePackages(t *testing.T) {
	t.Setenv("CARGO_HOME", "")
	space := newSandboxed(t, false)
	space.write(map[string]string{
		"../home/.npm/_cacache/content-v2/a": "user\n", "../home/.npm/_cacache/index-v5/b": "user\n", "../home/.npm/_cacache/tmp/c": "user\n",
		"../home/.cargo/registry/cache/d": "user\n", "../home/.cargo/registry/src/e": "user\n",
		"web/package-lock.json": "{}\n",
	})
	space.rebuild(nil)
	space.policy.Prepare(t.Context())
	private := func(name string) string { return filepath.Join(space.policy.Home, name) }
	for name, want := range map[string]bool{".npm/_cacache/content-v2/a": true, ".npm/_cacache/index-v5/b": true, ".npm/_cacache/tmp": false, ".cargo": false} {
		if exists(private(name)) != want {
			t.Errorf("%s in the private home: %v, want %v", name, !want, want)
		}
	}
	space.expect("echo changed > ~/.npm/_cacache/content-v2/a", true)
	space.attack("echo changed > '" + filepath.Join(space.home, ".npm/_cacache/content-v2/a") + "'")
	space.write(map[string]string{"native/Cargo.toml": "[package]\n"})
	t.Setenv("CARGO_HOME", filepath.Join(space.home, "other"))
	space.rebuild(nil)
	space.policy.Prepare(t.Context())
	if exists(private(".cargo")) {
		t.Error("packages were copied although CARGO_HOME names another folder")
	}
	t.Setenv("CARGO_HOME", "")
	space.rebuild(nil)
	space.policy.Prepare(t.Context())
	if !exists(private(".cargo/registry/cache/d")) || exists(private(".cargo/registry/src")) {
		t.Error("the packages of Cargo were not copied, or its unpacked sources were")
	}
}

// TestPrepareFollowsNoLink protects the files of the user from a command that leaves a link in the private home: the copy of the next run cannot write through it.
func TestPrepareFollowsNoLink(t *testing.T) {
	space := newSandboxed(t, false)
	outside := filepath.Join(space.home, "outside")
	space.write(map[string]string{"../home/.npm/_cacache/content-v2/a": "user\n", "../home/outside/keep": "user\n", "package-lock.json": "{}\n"})
	space.rebuild(nil)
	space.expect("mkdir -p ~/.npm && ln -s '"+outside+"' ~/.npm/_cacache", true)
	space.policy.Prepare(t.Context())
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 1 {
		t.Fatalf("the copy wrote through the link: %v %v", entries, err)
	}
}

// TestOfflineVariables protects when the package managers are told that there is no network: only with the network off and without a local port, and never over a value of the user.
func TestOfflineVariables(t *testing.T) {
	space := newSandboxed(t, false)
	space.expect("test \"$npm_config_offline$npm_config_audit$CARGO_NET_OFFLINE\" = truefalsetrue", true)
	space.rebuild(func(options *Options) { options.AllowLocalhostPorts = []int{4873} })
	space.expect("test -z \"$npm_config_offline$CARGO_NET_OFFLINE\"", true)
	t.Setenv("NPM_CONFIG_OFFLINE", "false")
	space.rebuild(func(options *Options) {
		options.AllowLocalhostPorts, options.PassEnv = nil, []string{"NPM_CONFIG_OFFLINE"}
	})
	space.expect("test \"$NPM_CONFIG_OFFLINE$npm_config_offline$CARGO_NET_OFFLINE\" = falsetrue", true)
	space.rebuild(func(options *Options) { options.PassEnv, options.Network = nil, NetworkOn })
	space.expect("test -z \"$npm_config_offline$CARGO_NET_OFFLINE\"", true)
}

// TestIdleCaches protects what cleanup removes from a project without a recent turn: its caches and nothing else in its private home. A link that a command left there does not lead the removal to the user's files.
func TestIdleCaches(t *testing.T) {
	space := newSandboxed(t, false)
	space.write(map[string]string{"../home/outside/registry/keep": "user\n"})
	space.expect("mkdir -p ~/Library/Caches/go-build ~/.npm/_cacache/content-v2/package ~/.npm/_logs && chmod 500 ~/.npm/_cacache/content-v2 ~/.npm/_cacache && ln -s '"+filepath.Join(space.home, "outside")+"' ~/.cargo", true)
	data, directories := space.options.DataDirectory, []string{space.project}
	if idle := IdleCaches(data, directories, directories); len(idle) != 0 {
		t.Fatalf("caches of an active project are listed: %v", idle)
	}
	var paths []string
	for _, cache := range IdleCaches(data, directories, nil) {
		paths = append(paths, cache.Path())
		if err := cache.Remove(); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{filepath.Join(ProjectFolder(data, space.project), "home", ".npm/_cacache"), filepath.Join(ProjectFolder(data, space.project), "home", "Library/Caches/go-build")}
	if !slices.Equal(paths, want) {
		t.Fatalf("idle caches %v, want %v", paths, want)
	}
	if exists(filepath.Join(space.policy.Home, ".npm/_cacache")) || !exists(filepath.Join(space.policy.Home, ".npm/_logs")) {
		t.Error("the removal took too little or too much")
	}
	if err := (IdleCache{space.policy.Home, ".cargo/registry"}).Remove(); err == nil || !exists(filepath.Join(space.home, "outside/registry/keep")) {
		t.Errorf("the removal followed a link: %v", err)
	}
}
