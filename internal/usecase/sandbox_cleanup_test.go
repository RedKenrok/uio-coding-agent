package usecase

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestSandboxCleanupRemovesReadOnlyFolders protects the end of a run: tools such as Go's module cache leave read-only folders in the run's temporary folder, and the cleanup must still remove it, or every run leaves a folder behind until the next uio cleanup.
func TestSandboxCleanupRemovesReadOnlyFolders(t *testing.T) {
	dependencies, _ := testDependencies(t)
	dependencies.DataDirectory = t.TempDir()
	catalog := dependencies.Catalog
	catalog.Tools.Enabled, catalog.Sandbox.Enabled = true, true
	shell, cleanup := shellSandbox(dependencies, catalog, core.Run{ID: "run", WorkDir: t.TempDir()}, t.TempDir(), "")
	if shell == nil || shell.Problem != "" {
		t.Skip("the shell sandbox cannot run here")
	}
	locked := filepath.Join(shell.Policy.Temporary, "module")
	if err := os.MkdirAll(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "file"), []byte("x"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	// The test's own cleanup must be able to remove the folder whatever happens below.
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	cleanup()
	if _, err := os.Lstat(shell.Policy.Temporary); !os.IsNotExist(err) {
		t.Fatal("the run's temporary folder is still there", err)
	}
}
