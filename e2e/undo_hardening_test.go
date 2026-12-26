package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/snapshot"
)

// TestUndoUnignoringExistingFilesLeavesThemUntouched verifies that editing root or nested .gitignore files to unignore existing untracked files or ignored folders leaves them untouched across diff, --dry-run, undo, and redo while genuinely new files remain undoable.
func TestUndoUnignoringExistingFilesLeavesThemUntouched(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{
		".gitignore":     "existing.txt\nignored_dir/\n",
		"sub/.gitignore": "nested.txt\n",
		"tracked.txt":    "before\n",
	})
	writeProject(t, fixture, map[string]string{
		"existing.txt":      "keep me\n",
		"ignored_dir/a.txt": "keep dir\n",
		"sub/nested.txt":    "keep nested\n",
	})
	delegateRecorder(t, "printf '' > .gitignore && printf '' > sub/.gitignore && echo genuinely_new > created.txt && echo after > tracked.txt").configure(fixture, "")
	fixture.runReal(0, "--trust", "unignore and edit")

	diffJSON, _ := fixture.run(0, "diff", "--json")
	var diffResult struct {
		Files []struct{ Path string } `json:"files"`
		Patch string                  `json:"patch"`
	}
	if err := json.Unmarshal([]byte(diffJSON), &diffResult); err != nil {
		t.Fatal(diffJSON, err)
	}
	for _, forbidden := range []string{"existing.txt", "ignored_dir/a.txt", "sub/nested.txt"} {
		for _, file := range diffResult.Files {
			if file.Path == forbidden {
				t.Fatalf("diff files must not include previously ignored file %s: %s", forbidden, diffJSON)
			}
		}
		if strings.Contains(diffResult.Patch, "diff --git a/"+forbidden+" ") {
			t.Fatalf("diff patch must not include previously ignored file %s: %s", forbidden, diffResult.Patch)
		}
	}

	dryJSON, _ := fixture.run(0, "undo", "--dry-run", "--json")
	var dryResult struct {
		Files []struct {
			Path string `json:"path"`
		} `json:"files"`
	}
	if err := json.Unmarshal([]byte(dryJSON), &dryResult); err != nil {
		t.Fatal(dryJSON, err)
	}
	for _, forbidden := range []string{"existing.txt", "ignored_dir/a.txt", "sub/nested.txt"} {
		for _, file := range dryResult.Files {
			if file.Path == forbidden {
				t.Fatalf("undo --dry-run must not touch previously ignored file %s: %s", forbidden, dryJSON)
			}
		}
	}
	fixture.run(2, "undo", "--force", "--", "existing.txt")

	fixture.run(0, "undo")
	expectFiles(t, fixture, map[string]string{
		"existing.txt":      "keep me\n",
		"ignored_dir/a.txt": "keep dir\n",
		"sub/nested.txt":    "keep nested\n",
		"created.txt":       "",
		"tracked.txt":       "before\n",
	})

	fixture.run(0, "redo")
	expectFiles(t, fixture, map[string]string{
		"existing.txt":      "keep me\n",
		"ignored_dir/a.txt": "keep dir\n",
		"sub/nested.txt":    "keep nested\n",
		"created.txt":       "genuinely_new\n",
		"tracked.txt":       "after\n",
	})
}

// TestUndoCrossingTenMiBBoundaryNeverDeletesOrStoresOversizedContent verifies that growing a file past 10 MiB or shrinking one below 10 MiB never deletes the file on undo/redo and never stores >10 MiB content in the private snapshot store.
func TestUndoCrossingTenMiBBoundaryNeverDeletesOrStoresOversizedContent(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"note.txt": "v1\n"})
	growPath := filepath.Join(fixture.workingDirectory, "grow.bin")
	shrinkPath := filepath.Join(fixture.workingDirectory, "shrink.bin")
	if err := os.WriteFile(growPath, bytes.Repeat([]byte("a"), 1024), 0o644); err != nil {
		t.Fatal(err)
	}
	oversized := bytes.Repeat([]byte("b"), snapshot.LargeFile+4096)
	if err := os.WriteFile(shrinkPath, oversized, 0o644); err != nil {
		t.Fatal(err)
	}
	// Grow grow.bin past 10 MiB and shrink shrink.bin below 10 MiB while also editing note.txt.
	script := "dd if=/dev/zero bs=1048576 count=11 of=grow.bin 2>/dev/null && printf 'small' > shrink.bin && echo v2 > note.txt"
	delegateRecorder(t, script).configure(fixture, "")
	fixture.runReal(0, "--trust", "resize files")

	dryJSON, _ := fixture.run(0, "undo", "--dry-run", "--json")
	var dryResult struct {
		Files     []struct{ Path string } `json:"files"`
		Uncovered []string                `json:"uncovered"`
	}
	if err := json.Unmarshal([]byte(dryJSON), &dryResult); err != nil {
		t.Fatal(dryJSON, err)
	}
	for _, file := range dryResult.Files {
		if file.Path == "grow.bin" || file.Path == "shrink.bin" {
			t.Fatalf("oversized crossing file %s must not appear in restore files: %s", file.Path, dryJSON)
		}
	}
	snapshotDirectory := filepath.Join(sandbox.ProjectFolder(fixture.dataDirectory, fixture.workingDirectory), "snapshots")
	storeSize := snapshot.StoreOf(context.Background(), fixture.dataDirectory, fixture.workingDirectory).Size()
	if storeSize >= snapshot.LargeFile {
		t.Fatalf("snapshot store %s stored oversized content: %d bytes", snapshotDirectory, storeSize)
	}

	fixture.run(0, "undo")
	if info, err := os.Stat(growPath); err != nil || info.Size() <= snapshot.LargeFile {
		t.Fatalf("grow.bin must remain untouched after undo: %v %v", info, err)
	}
	if content, err := os.ReadFile(shrinkPath); err != nil || string(content) != "small" {
		t.Fatalf("shrink.bin must remain untouched after undo: %q %v", content, err)
	}
	expectFiles(t, fixture, map[string]string{"note.txt": "v1\n"})
}

// TestUndoPreservesPermissionsUnderUmasksAndDetectsModeConflicts verifies that 0600 and 0700 permissions survive undo and redo of edits and deletions under umasks 022 and 077, and that a later mode change stops with exit 11.
func TestUndoPreservesPermissionsUnderUmasksAndDetectsModeConflicts(t *testing.T) {
	for _, mask := range []string{"022", "077"} {
		t.Run("umask_"+mask, func(t *testing.T) {
			fixture := setup(t)
			gitProject(t, fixture, map[string]string{"private.txt": "v1\n", "tool.sh": "#!/bin/sh\necho 1\n", "deleted.txt": "gone\n"})
			if err := os.Chmod(filepath.Join(fixture.workingDirectory, "private.txt"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(fixture.workingDirectory, "tool.sh"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(fixture.workingDirectory, "deleted.txt"), 0o600); err != nil {
				t.Fatal(err)
			}
			delegateRecorder(t, "echo v2 > private.txt && chmod 0600 private.txt && echo '#!/bin/sh' > tool.sh && chmod 0700 tool.sh && rm deleted.txt").configure(fixture, "")
			fixture.runReal(0, "--trust", "edit private files")

			// A later permission widening must be detected as a conflict (exit 11).
			if err := os.Chmod(filepath.Join(fixture.workingDirectory, "private.txt"), 0o644); err != nil {
				t.Fatal(err)
			}
			fixture.run(11, "undo")
			if err := os.Chmod(filepath.Join(fixture.workingDirectory, "private.txt"), 0o600); err != nil {
				t.Fatal(err)
			}

			runWithUmask(t, fixture, mask, "undo")
			expectMode(t, filepath.Join(fixture.workingDirectory, "private.txt"), 0o600)
			expectMode(t, filepath.Join(fixture.workingDirectory, "tool.sh"), 0o700)
			expectMode(t, filepath.Join(fixture.workingDirectory, "deleted.txt"), 0o600)

			runWithUmask(t, fixture, mask, "redo")
			expectMode(t, filepath.Join(fixture.workingDirectory, "private.txt"), 0o600)
			expectMode(t, filepath.Join(fixture.workingDirectory, "tool.sh"), 0o700)
			if _, err := os.Stat(filepath.Join(fixture.workingDirectory, "deleted.txt")); !os.IsNotExist(err) {
				t.Fatalf("deleted.txt should be removed after redo: %v", err)
			}
		})
	}
}

// TestUndoWithGitAttributesPreservesRawBytesAndDetectsLineEndingConflicts verifies that files covered by .gitattributes (text eol=lf) stop with exit 11 after a line-ending edit and restore exact original CRLF bytes otherwise.
func TestUndoWithGitAttributesPreservesRawBytesAndDetectsLineEndingConflicts(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{
		".gitattributes": "* text eol=lf\n",
		"crlf.txt":       "line1\r\nline2\r\n",
	})
	// Rewrite crlf.txt on disk with CRLF after git commit so its raw bytes differ from Git's normalized blob.
	crlfPath := filepath.Join(fixture.workingDirectory, "crlf.txt")
	if err := os.WriteFile(crlfPath, []byte("line1\r\nline2\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	delegateRecorder(t, "printf 'line1\\r\\nchanged\\r\\n' > crlf.txt").configure(fixture, "")
	fixture.runReal(0, "--trust", "edit crlf file")

	// Changing only line endings after the run must conflict (exit 11).
	if err := os.WriteFile(crlfPath, []byte("line1\nchanged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixture.run(11, "undo")

	// Restore exact post-run CRLF bytes, then undo and verify exact original CRLF bytes come back.
	if err := os.WriteFile(crlfPath, []byte("line1\r\nchanged\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "undo")
	raw, err := os.ReadFile(crlfPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "line1\r\nline2\r\n" {
		t.Fatalf("expected exact CRLF bytes, got %q", string(raw))
	}
}

// TestUndoLegacyRecordRefusesDestructiveRestoreAndPreservesStricterMode verifies that older records lacking coverage metadata refuse destructive removals and preserve stricter permissions when overwriting or use 0600 when recreating.
func TestUndoLegacyRecordRefusesDestructiveRestoreAndPreservesStricterMode(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"keep.txt": "v1\n"})
	delegateRecorder(t, "echo v2 > keep.txt && echo added > extra.txt").configure(fixture, "")
	fixture.runReal(0, "--trust", "edit and add")

	// Strip metadata refs and downgrade changes_json to Version 0 to simulate an older snapshot record.
	var runID string
	if err := fixture.database().QueryRow(`SELECT run_id FROM file_changes`).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.database().Exec(`UPDATE file_changes SET changes_json = '[{"path":"extra.txt","status":"added"},{"path":"keep.txt","status":"modified"}]' WHERE run_id = ?`, runID); err != nil {
		t.Fatal(err)
	}
	snapshotDirectory := filepath.Join(sandbox.ProjectFolder(fixture.dataDirectory, fixture.workingDirectory), "snapshots")
	for _, side := range []string{"before-meta", "after-meta"} {
		_ = os.Remove(filepath.Join(snapshotDirectory, "refs", "uio", "runs", runID, side))
	}

	// Destructive undo of extra.txt must be refused (even with --force) and name extra.txt.
	_, stderr := fixture.run(5, "undo", "--force", "--", "extra.txt")
	if !strings.Contains(stderr, "extra.txt") {
		t.Fatalf("expected refusal naming extra.txt, got %q", stderr)
	}
	expectFiles(t, fixture, map[string]string{"extra.txt": "added\n"})

	// Non-destructive undo of keep.txt must succeed and preserve stricter 0600 permissions.
	keepPath := filepath.Join(fixture.workingDirectory, "keep.txt")
	if err := os.Chmod(keepPath, 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "undo", "--", "keep.txt")
	expectFiles(t, fixture, map[string]string{"keep.txt": "v1\n"})
	expectMode(t, keepPath, 0o600)
}

// runWithUmask runs uio through sh with the requested umask so file mode preservation is tested under both 022 and 077.
func runWithUmask(t *testing.T, fixture *testFixture, mask string, arguments ...string) {
	t.Helper()
	command := fixture.command(arguments...)
	shellCommand := "umask " + mask + ` && exec "$0" "$@"`
	shellArguments := append([]string{"-c", shellCommand, command.Path}, command.Args[1:]...)
	command.Path = "/bin/sh"
	command.Args = append([]string{"/bin/sh"}, shellArguments...)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("umask %s uio %v: %v\n%s", mask, arguments, err, output)
	}
}

// expectMode asserts that path has exact POSIX permission bits.
func expectMode(t *testing.T, fullPath string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(fullPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != want {
		t.Fatalf("%s mode = %04o, want %04o", fullPath, info.Mode().Perm(), want)
	}
}
