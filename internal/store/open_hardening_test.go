package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestOpenAllowsSafeSymlinksAndRefusesUnsafeSymlinks verifies that symlinks owned by the user or root whose parent and resolved folders are not writable by group or others open cleanly (leaving the symlink intact), while symlinks in group-writable folders, pointing to group-writable folders, broken symlinks, or symlinks owned by another user are refused.
func TestOpenAllowsSafeSymlinksAndRefusesUnsafeSymlinks(t *testing.T) {
	ctx := context.Background()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "real-data")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	// User-owned symlink in a private folder pointing to a private folder opens cleanly and stays a symlink.
	linkDir := filepath.Join(base, "link-data")
	if err := os.Symlink(target, linkDir); err != nil {
		t.Fatal(err)
	}
	opened, err := Open(ctx, linkDir, Options{})
	if err != nil {
		t.Fatalf("expected safe symlinked data directory to open: %v", err)
	}
	_ = opened.Close()
	if info, statErr := os.Lstat(linkDir); statErr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected %s to remain a symlink after Open", linkDir)
	}
	// Nested data folder under a safe ancestor symlink also opens cleanly.
	nestedUnderLink := filepath.Join(linkDir, "sub")
	openedNested, err := Open(ctx, nestedUnderLink, Options{})
	if err != nil {
		t.Fatalf("expected data directory under safe ancestor symlink to open: %v", err)
	}
	_ = openedNested.Close()

	// Symlink inside a group-writable parent folder must be refused.
	groupWritableParent := filepath.Join(base, "group-writable-parent")
	if err := os.MkdirAll(groupWritableParent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(groupWritableParent, 0o770); err != nil {
		t.Fatal(err)
	}
	unsafeParentLink := filepath.Join(groupWritableParent, "data-link")
	if err := os.Symlink(target, unsafeParentLink); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, unsafeParentLink, Options{}); err == nil {
		t.Fatal("expected symlink inside group-writable folder to be refused")
	}

	// Symlink pointing through a group-writable target parent must be refused.
	groupWritableTargetParent := filepath.Join(base, "group-writable-target-parent")
	targetInsideUnsafe := filepath.Join(groupWritableTargetParent, "data")
	if err := os.MkdirAll(targetInsideUnsafe, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(groupWritableTargetParent, 0o770); err != nil {
		t.Fatal(err)
	}
	unsafeTargetLink := filepath.Join(base, "to-unsafe-target")
	if err := os.Symlink(targetInsideUnsafe, unsafeTargetLink); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, unsafeTargetLink, Options{}); err == nil {
		t.Fatal("expected symlink resolving through group-writable folder to be refused")
	}

	// Broken symlink must be refused.
	brokenLink := filepath.Join(base, "broken-link")
	if err := os.Symlink(filepath.Join(base, "does-not-exist"), brokenLink); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, brokenLink, Options{}); err == nil {
		t.Fatal("expected broken symlink to be refused")
	}

	// Symlink owned by another user must be refused (even when tests run as root in a container).
	previousOwnerUID := fileOwnerUID
	fileOwnerUID = func(os.FileInfo) (uint32, bool) { return uint32(os.Geteuid()) + 12345, true }
	t.Cleanup(func() { fileOwnerUID = previousOwnerUID })
	if _, err := Open(ctx, linkDir, Options{}); err == nil {
		t.Fatal("expected symlink owned by another user to be refused")
	}
	fileOwnerUID = previousOwnerUID

	// /tmp is a verified root-owned system symlink to /private/tmp and must open cleanly.
	if info, err := os.Lstat("/tmp"); err == nil && info.Mode()&os.ModeSymlink != 0 {
		tmpSub, err := os.MkdirTemp("/tmp", "uio-open-test-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmpSub) })
		dataDir := filepath.Join(tmpSub, "data")
		tmpOpened, err := Open(ctx, dataDir, Options{})
		if err != nil {
			t.Fatalf("expected /tmp data directory to open safely on macOS: %v", err)
		}
		_ = tmpOpened.Close()
	}
}
