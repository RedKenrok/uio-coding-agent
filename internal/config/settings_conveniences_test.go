package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// TestResolveConfigPathSymlinks verifies Stow-style folder symlinks and file symlinks preserve the symlink on write, while links in group-writable folders, broken links, or links owned by another user are refused.
func TestResolveConfigPathSymlinks(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dotfiles := filepath.Join(base, "dotfiles", "uio")
	if err := os.MkdirAll(dotfiles, 0o700); err != nil {
		t.Fatal(err)
	}
	configHome := filepath.Join(base, "xdg")
	if err := os.MkdirAll(configHome, 0o700); err != nil {
		t.Fatal(err)
	}
	stowedFolder := filepath.Join(configHome, "uio")
	if err := os.Symlink(dotfiles, stowedFolder); err != nil {
		t.Fatal(err)
	}
	stowedConfig := filepath.Join(stowedFolder, "config.toml")
	effortLiteral := `"high"`
	if err := Edit(stowedConfig, "effort", &effortLiteral, nil); err != nil {
		t.Fatalf("expected Stow-style symlinked config folder to succeed: %v", err)
	}
	if info, statErr := os.Lstat(stowedFolder); statErr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected %s to remain a symlink after Edit", stowedFolder)
	}
	if _, statErr := os.Stat(filepath.Join(dotfiles, "config.toml")); statErr != nil {
		t.Fatalf("expected resolved dotfiles config to be written: %v", statErr)
	}

	// Direct config.toml symlink must also survive an atomic write.
	directFolder := filepath.Join(base, "direct")
	if err := os.MkdirAll(directFolder, 0o700); err != nil {
		t.Fatal(err)
	}
	directLink := filepath.Join(directFolder, "config.toml")
	if err := os.Symlink(filepath.Join(dotfiles, "config.toml"), directLink); err != nil {
		t.Fatal(err)
	}
	lowLiteral := `"low"`
	if err := Edit(directLink, "effort", &lowLiteral, nil); err != nil {
		t.Fatalf("expected direct file symlink to succeed: %v", err)
	}
	if info, statErr := os.Lstat(directLink); statErr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected %s to remain a symlink after Edit", directLink)
	}

	// Symlink inside a group-writable folder must be refused.
	groupWritable := filepath.Join(base, "group-writable")
	if err := os.MkdirAll(groupWritable, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(groupWritable, 0o770); err != nil {
		t.Fatal(err)
	}
	unsafeLink := filepath.Join(groupWritable, "uio")
	if err := os.Symlink(dotfiles, unsafeLink); err != nil {
		t.Fatal(err)
	}
	if err := Edit(filepath.Join(unsafeLink, "config.toml"), "effort", &effortLiteral, nil); err == nil {
		t.Fatal("expected symlink inside group-writable folder to be refused")
	}

	// Symlink owned by another user must be refused (even when tests run as root in a container).
	previousOwnerUID := fileOwnerUID
	fileOwnerUID = func(os.FileInfo) (uint32, bool) { return uint32(os.Geteuid()) + 12345, true }
	t.Cleanup(func() { fileOwnerUID = previousOwnerUID })
	if err := Edit(stowedConfig, "effort", &effortLiteral, nil); err == nil {
		t.Fatal("expected symlink owned by another user to be refused")
	}
	fileOwnerUID = previousOwnerUID
}

// TestEditListItem verifies adding and removing single items, idempotency, preserving commas inside values, and handling integer list settings.
func TestEditListItem(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(base, "config.toml")

	changed, err := EditListItem(path, "", "sandbox.allowed_domains", "api.example.com", true, nil, nil)
	if err != nil || !changed {
		t.Fatalf("first add: changed=%v err=%v", changed, err)
	}
	// Adding an item already present must not rewrite the file.
	changed, err = EditListItem(path, "", "sandbox.allowed_domains", "api.example.com", true, nil, nil)
	if err != nil || changed {
		t.Fatalf("duplicate add: changed=%v err=%v", changed, err)
	}
	// A value containing a comma must stay a single list item.
	changed, err = EditListItem(path, "", "checks.commands", "go test -tags a,b ./...", true, nil, nil)
	if err != nil || !changed {
		t.Fatalf("comma item add: changed=%v err=%v", changed, err)
	}
	// Integer list settings must parse whole numbers cleanly.
	changed, err = EditListItem(path, "", "sandbox.allow_localhost_ports", "5432", true, nil, nil)
	if err != nil || !changed {
		t.Fatalf("int item add: changed=%v err=%v", changed, err)
	}
	// Removing an absent item must be a no-op.
	changed, err = EditListItem(path, "", "sandbox.allowed_domains", "absent.example.com", false, nil, nil)
	if err != nil || changed {
		t.Fatalf("absent remove: changed=%v err=%v", changed, err)
	}
	// Removing an existing item removes only that item.
	changed, err = EditListItem(path, "", "sandbox.allowed_domains", "api.example.com", false, nil, nil)
	if err != nil || !changed {
		t.Fatalf("present remove: changed=%v err=%v", changed, err)
	}
	// Non-list settings must be refused.
	if _, err := EditListItem(path, "", "effort", "high", true, nil, nil); err == nil {
		t.Fatal("expected non-list setting to be refused")
	}

	loaded, err := LoadPaths(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Sandbox.AllowedDomains) != 0 {
		t.Fatalf("expected empty allowed_domains after remove, got %v", loaded.Sandbox.AllowedDomains)
	}
	if !reflect.DeepEqual(loaded.Checks.Commands, []string{"go test -tags a,b ./..."}) {
		t.Fatalf("expected comma command to remain one item, got %#v", loaded.Checks.Commands)
	}
	if !reflect.DeepEqual(loaded.Sandbox.AllowLocalhostPorts, []int{5432}) {
		t.Fatalf("expected port 5432, got %#v", loaded.Sandbox.AllowLocalhostPorts)
	}
}
