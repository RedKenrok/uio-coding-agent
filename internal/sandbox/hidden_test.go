package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestHiddenMatch protects which paths the hidden patterns cover: .env files in any folder and in any case, but not the example files, and the user's name and path patterns, including what lies inside a hidden folder.
func TestHiddenMatch(t *testing.T) {
	hidden := Hidden{Builtin: true, Patterns: []string{"secrets", "config/*.key"}}
	for path, want := range map[string]bool{
		".env": true, "app/.env": true, ".env.local": true, "app/.ENV.Production": true,
		".env.example": false, "app/.env.sample": false, ".envrc": false, "env": false, "main.go": false,
		"secrets": true, "deep/secrets/token": true, "config/server.key": true, "config/sub/server.key": false, "other/config/server.key": false,
	} {
		if got := hidden.Match(path); got != want {
			t.Errorf("%s: %v, want %v", path, got, want)
		}
	}
	if (Hidden{Patterns: []string{".env.example"}}).Match(".env.example") != true {
		t.Error("a template the user hides on purpose must be hidden")
	}
	if (Hidden{}).Match(".env") {
		t.Error("without the built-in patterns .env is visible")
	}
}

// TestCheckHiddenPattern protects the patterns the settings accept: names and paths inside the project with * and ?, nothing that leaves the project or needs other wildcards.
func TestCheckHiddenPattern(t *testing.T) {
	for _, pattern := range []string{"secrets.json", "config/*.key", "?.pem", "/certs/"} {
		if err := CheckHiddenPattern(pattern); err != nil {
			t.Errorf("%s: %v", pattern, err)
		}
	}
	for _, pattern := range []string{"", "/", "../outside", "a/../b", "~/keys", "[ab].key", "a\\b"} {
		if CheckHiddenPattern(pattern) == nil {
			t.Errorf("%q must be refused", pattern)
		}
	}
}

// TestIgnoreRulesMatchLikeTheSandbox protects the snapshot store from copying hidden files: Git, comparing case as on a case-sensitive file system, ignores exactly the paths that Match hides.
func TestIgnoreRulesMatchLikeTheSandbox(t *testing.T) {
	hidden := Hidden{Builtin: true, Patterns: []string{"Secrets", "config/*.key"}}
	folder := t.TempDir()
	if output, err := exec.Command("git", "init", "-q", folder).CombinedOutput(); err != nil {
		t.Fatal(err, string(output))
	}
	exclude := filepath.Join(folder, ".git", "info", "exclude")
	if err := os.WriteFile(exclude, []byte(strings.Join(hidden.IgnoreRules(), "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{".env", ".ENV", ".Env.local", "app/.ENV.Production", ".env.example", ".ENV.Example", ".envrc", "SECRETS", "deep/secrets/token", "CONFIG/server.KEY", "config/sub/server.key", "main.go"} {
		command := exec.Command("git", "-c", "core.ignoreCase=false", "check-ignore", "-q", "--no-index", path)
		command.Dir = folder
		ignored := command.Run() == nil
		if ignored != hidden.Match(path) {
			t.Errorf("%s: ignored %v, hidden %v", path, ignored, hidden.Match(path))
		}
	}
}

// TestFindHiddenSkipsBuildAndTestCaches protects Plan 5 item 3: FindHidden skips common build and test cache directories while Hidden.Match still hides secret files inside them.
func TestFindHiddenSkipsBuildAndTestCaches(t *testing.T) {
	root := t.TempDir()
	caches := []string{".tox", ".mypy_cache", ".pytest_cache", ".next", ".nuxt", ".turbo", ".zig-cache", "Pods"}
	topSecret := filepath.Join(root, ".env")
	if err := os.WriteFile(topSecret, []byte("TOP=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hidden := Hidden{Builtin: true}
	for _, folder := range caches {
		dir := filepath.Join(root, folder)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("CACHE=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if !hidden.Match(folder + "/.env") {
			t.Fatalf("Hidden.Match must still hide %s/.env", folder)
		}
	}
	found := FindHidden([]string{root}, hidden)
	if len(found) != 1 || found[0] != topSecret {
		t.Fatalf("FindHidden entered a skipped cache directory: got %v, want [%s]", found, topSecret)
	}
}
