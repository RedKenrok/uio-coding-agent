package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestRestoreConflictKeepsRun makes the suggested retry prove it targets the same run in both directions.
func TestRestoreConflictKeepsRun(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n"})
	provider := delegateRecorder(t, "echo earlier > earlier.txt")
	provider.configure(fixture, "")
	fixture.runReal(0, "--trust", "first")
	provider.mutex.Lock()
	provider.command = "echo two > a.txt && echo new > b.txt"
	provider.mutex.Unlock()
	fixture.runReal(0, "second")
	for _, action := range []string{"undo", "redo"} {
		before, after := "new\n", ""
		if action == "redo" {
			before, after = after, before
		}
		writeProject(t, fixture, map[string]string{"a.txt": "mine\n"})
		_, message := fixture.run(11, action)
		expectFiles(t, fixture, map[string]string{"a.txt": "mine\n", "b.txt": before, "earlier.txt": "earlier\n"})
		_, retry, found := strings.Cut(message, "; uio "+action+" ")
		if !found {
			t.Fatal(message)
		}
		arguments, _, found := strings.Cut(retry, " --force")
		if !found || !strings.Contains(arguments, "--run ") {
			t.Fatal(message)
		}
		fixture.run(0, strings.Fields(action+" "+arguments+" --force")...)
		expectFiles(t, fixture, map[string]string{"b.txt": after, "earlier.txt": "earlier\n"})
	}
}

// pauseRestore holds a command at a known boundary so another writer can save a file without timing assumptions.
func pauseRestore(t *testing.T, command *exec.Cmd, boundary string) func() error {
	t.Helper()
	ready := filepath.Join(t.TempDir(), "ready")
	command.Env = append(command.Env, "UIO_TEST_PAUSE="+boundary, "UIO_TEST_READY="+ready)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = command.Process.Kill() })
	waitFile(t, ready)
	return func() error {
		if err := os.WriteFile(ready+".release", nil, 0600); err != nil {
			t.Fatal(err)
		}
		return command.Wait()
	}
}

// TestEditDuringUndo protects an editor save between the initial file checks and the restore.
func TestEditDuringUndo(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n"})
	delegateRecorder(t, "echo two > a.txt && echo new > b.txt").configure(fixture, "")
	fixture.runReal(0, "--trust", "edit")
	command := fixture.command("undo")
	resume := pauseRestore(t, command, "before_restore_files")
	writeProject(t, fixture, map[string]string{"a.txt": "mine\n"})
	if err := resume(); err == nil || command.ProcessState.ExitCode() != 11 {
		t.Fatalf("undo: %v", err)
	}
	expectFiles(t, fixture, map[string]string{"a.txt": "mine\n", "b.txt": "new\n"})
	var pending int
	if err := fixture.database().QueryRow(`SELECT COUNT(*) FROM file_restores WHERE pending=1`).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("refusal left %d pending restores: %v", pending, err)
	}
}

// TestOverlappingUndo holds the first conversation open until a second one has edited the same file.
func TestOverlappingUndo(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n"})
	delegateRecorder(t, "echo more >> a.txt").configure(fixture, "")
	resume := pauseRestore(t, fixture.real("--trust", "--name", "first", "edit"), "before_after_snapshot")
	fixture.key = "second-shell"
	fixture.runReal(0, "--name", "second", "edit")
	if err := resume(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first", "second"} {
		output, _ := fixture.run(11, "undo", "-c", name)
		if !strings.Contains(output, "changed the same files: a.txt") {
			t.Fatal(output)
		}
		expectFiles(t, fixture, map[string]string{"a.txt": "one\nmore\nmore\n"})
	}
}

// TestOverlapEvidenceSurvivesPurge checks that undo, its preview and diff agree about an overlapping run, and that purging the other conversation leaves the restore exactly as careful as before.
func TestOverlapEvidenceSurvivesPurge(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n"})
	delegateRecorder(t, "echo more >> a.txt").configure(fixture, "")
	resume := pauseRestore(t, fixture.real("--trust", "--name", "first", "edit"), "before_after_snapshot")
	fixture.key = "second-shell"
	fixture.runReal(0, "--name", "second", "edit")
	if err := resume(); err != nil {
		t.Fatal(err)
	}
	type preview struct {
		Uncertainty          []string `json:"uncertainty"`
		CanApplyWithoutForce bool     `json:"can_apply_without_force"`
		RunID                string   `json:"run_id"`
	}
	views := func(reason string) preview {
		t.Helper()
		var undo, diff preview
		output, _ := fixture.run(0, "undo", "-c", "first", "--dry-run", "--json")
		if err := json.Unmarshal([]byte(output), &undo); err != nil {
			t.Fatal(output, err)
		}
		output, _ = fixture.run(0, "diff", "-c", "first", "--json")
		if err := json.Unmarshal([]byte(output), &diff); err != nil {
			t.Fatal(output, err)
		}
		if !slices.Equal(undo.Uncertainty, []string{reason}) || !slices.Equal(diff.Uncertainty, undo.Uncertainty) || undo.CanApplyWithoutForce {
			t.Fatalf("the views must agree on %s: undo %+v, diff %+v", reason, undo, diff)
		}
		if _, stderr := fixture.run(0, "diff", "-c", "first"); !strings.Contains(stderr, "another conversation ran in this project") {
			t.Fatalf("the patch view must warn on stderr: %q", stderr)
		}
		return undo
	}
	views("overlapping_run")
	fixture.run(0, "delete", "second", "--purge")
	run := views("overlap_expired").RunID
	if status, _ := fixture.run(0, "status", "-c", "first", "--json"); !strings.Contains(status, `"uncertainty":["overlap_expired"]`) {
		t.Fatalf("status must give the same reason: %s", status)
	}
	output, _ := fixture.run(11, "undo", "-c", "first")
	if !strings.Contains(output, "record has since been deleted") {
		t.Fatal(output)
	}
	expectFiles(t, fixture, map[string]string{"a.txt": "one\nmore\nmore\n"})
	fixture.run(0, "undo", "-c", "first", "--run", run, "--force")
	expectFiles(t, fixture, map[string]string{"a.txt": "one\n"})
}

// TestRestoreOutOfSpace simulates a checkout failing after a short write without filling the machine's disk.
func TestRestoreOutOfSpace(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "one\n"})
	delegateRecorder(t, "echo two > a.txt && echo new > b.txt").configure(fixture, "")
	fixture.runReal(0, "--trust", "edit")
	directory := t.TempDir()
	wrapper := `#!/bin/sh
case "$1" in
checkout-index)
  printf partial > "${2#--prefix=}a.txt"
  printf 'No space left on device\n' >&2
  exit 1 ;;
esac
exec "$REAL_GIT" "$@"
`
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(directory, "git"), []byte(wrapper), 0700); err != nil {
		t.Fatal(err)
	}
	command := fixture.command("undo")
	command.Env = append(command.Env, "REAL_GIT="+git, "PATH="+directory+":"+systemPath())
	if output, err := command.CombinedOutput(); err == nil || !strings.Contains(string(output), "No space left on device") {
		t.Fatalf("%v: %s", err, output)
	}
	expectFiles(t, fixture, map[string]string{"a.txt": "two\n", "b.txt": "new\n"})
	fixture.run(0, "undo", "--dry-run")
	expectFiles(t, fixture, map[string]string{"a.txt": "two\n", "b.txt": "new\n"})
	fixture.run(0, "undo")
	expectFiles(t, fixture, map[string]string{"a.txt": "one\n", "b.txt": ""})
}

// TestSelectiveRestoreInterrupted checks that a retry names the exact group, including shell metacharacters, after one path has already changed.
func TestSelectiveRestoreInterrupted(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a": "old\n", "b's file": "before\n", "c": "initial\n"})
	provider := delegateRecorder(t, `echo one > a; echo two > "b's file"; echo three > c`)
	provider.configure(fixture, "")
	fixture.runReal(0, "--trust", "edit")
	command := fixture.command("undo", "--", "a", "b's file")
	pauseRestore(t, command, "after_first_restore_file")
	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = command.Wait()
	fixture.run(11, "undo")
	fixture.run(11, "undo", "--force", "--", "a")
	fixture.run(11, "redo", "--", "a", "b's file")
	_, message := fixture.run(11, "continue the work")
	if !strings.Contains(message, `--dry-run -- a 'b'\''s file'`) {
		t.Fatal(message)
	}
	fixture.run(0, "undo", "--dry-run", "--", "b's file", "a")
	expectFiles(t, fixture, map[string]string{"a": "old\n", "b's file": "two\n", "c": "three\n"})
	fixture.run(0, "undo", "--", "a", "b's file")
	expectFiles(t, fixture, map[string]string{"a": "old\n", "b's file": "before\n", "c": "three\n"})
	provider.mutex.Lock()
	provider.command = ""
	provider.mutex.Unlock()
	fixture.runReal(0, "--tools=off", "continue the work")
	fixture.runReal(0, "--tools=off", "again")
	var notes int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM events WHERE kind='user_message' AND json_array_length(payload_json,'$.file_restores')=1 AND json_array_length(payload_json,'$.file_restores[0].files')=2`).Scan(&notes); err != nil || notes != 1 {
		t.Fatal(notes, err)
	}
}

// TestSelectiveRestoreLayout exercises type changes, executable bits, link targets and unselected descendants.
func TestSelectiveRestoreLayout(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"item": "file\n", "mode": "data\n", "dir/child": "old\n", "other/child": "safe\n"})
	delegateRecorder(t, "rm item; mkdir item; echo inside > item/x; chmod +x mode; echo new > dir/child; ln -s mode link").configure(fixture, "")
	fixture.runReal(0, "--trust", "edit")
	fixture.run(11, "undo", "--", "item/x")
	writeProject(t, fixture, map[string]string{"item/extra": "keep\n"})
	fixture.run(11, "undo", "--force", "--", "item", "mode")
	expectFiles(t, fixture, map[string]string{"item/x": "inside\n", "item/extra": "keep\n"})
	if err := os.Remove(filepath.Join(fixture.workingDirectory, "item/extra")); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "undo", "--", "item", "mode", "link")
	expectFiles(t, fixture, map[string]string{"item": "file\n", "link": ""})
	if info, err := os.Stat(filepath.Join(fixture.workingDirectory, "mode")); err != nil || info.Mode()&0111 != 0 {
		t.Fatal(info, err)
	}
	fixture.run(0, "redo")
	expectFiles(t, fixture, map[string]string{"item/x": "inside\n"})
	if target, err := os.Readlink(filepath.Join(fixture.workingDirectory, "link")); err != nil || target != "mode" {
		t.Fatal(target, err)
	}
	if info, err := os.Stat(filepath.Join(fixture.workingDirectory, "mode")); err != nil || info.Mode()&0111 == 0 {
		t.Fatal(info, err)
	}
	directory := filepath.Join(fixture.workingDirectory, "dir")
	if err := os.Rename(directory, directory+"-saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", directory); err != nil {
		t.Fatal(err)
	}
	fixture.run(11, "undo", "--force", "--", "dir", "item")
	expectFiles(t, fixture, map[string]string{"other/child": "safe\n", "item/x": "inside\n"})
}

// TestSelectiveConflict keeps the whole selection in place on conflict and never widens the force suggestion.
func TestSelectiveConflict(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a": "old\n", "b": "before\n", "c": "untouched\n"})
	delegateRecorder(t, "echo one > a; echo two > b; echo three > c").configure(fixture, "")
	fixture.runReal(0, "--trust", "edit")
	writeProject(t, fixture, map[string]string{"a": "edited\n", "c": "other\n"})
	_, message := fixture.run(11, "undo", "--", "a", "b")
	if !strings.Contains(message, "--force -- a b ") {
		t.Fatal(message)
	}
	expectFiles(t, fixture, map[string]string{"a": "edited\n", "b": "two\n", "c": "other\n"})
	fixture.run(0, "undo", "--force", "--", "a", "b")
	expectFiles(t, fixture, map[string]string{"a": "old\n", "b": "before\n", "c": "other\n"})
	fixture.run(0, "redo", "--", "b")
	expectFiles(t, fixture, map[string]string{"a": "old\n", "b": "two\n", "c": "other\n"})
}
