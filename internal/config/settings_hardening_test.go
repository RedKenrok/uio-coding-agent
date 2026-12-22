package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/discovery"
)

// TestFormerKeysDisjointFromLiveSettings verifies that no live setting key also appears in formerKeys.
func TestFormerKeysDisjointFromLiveSettings(t *testing.T) {
	live := map[string]bool{}
	for _, entry := range scalars {
		live[entry.Key] = true
	}
	for oldKey, replacement := range formerKeys {
		if live[oldKey] {
			t.Errorf("live setting key %q must not appear in formerKeys (mapped to %q)", oldKey, replacement)
		}
		if _, err := ParseKey(oldKey); err == nil {
			t.Errorf("formerKeys entry %q unexpectedly parsed as a live setting key", oldKey)
		}
	}
}

// TestProjectPathsWalksUpToBoundary verifies that ProjectPaths walks parent directories up to paths.Boundary for .agents/uio.toml without crossing outside the boundary.
func TestProjectPathsWalksUpToBoundary(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "repo")
	nested := filepath.Join(repo, "a", "b", "c")
	for _, folder := range []string{filepath.Join(repo, ".git", "objects"), filepath.Join(repo, ".agents"), nested} {
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "config"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(repo, ".agents", "uio.toml")
	if err := os.WriteFile(want, []byte("[checks]\nattempts = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	paths, err := discovery.Locate(nested)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ProjectPaths(paths)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("ProjectPaths = %q, want %q", got, want)
	}
}
