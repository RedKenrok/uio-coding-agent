//go:build uio_test

package e2e

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLazyFileTrackingAndLargeGitLimit verifies Plan 5 items 1 and 2: an answer-only prompt with tools on skips snapshots and writes no file_changes row, a run with a command records snapshots and supports undo, and a Git repository above the file limit skips snapshots and shows its notice once.
func TestLazyFileTrackingAndLargeGitLimit(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{
		"a.txt": "alpha\n",
		"b.txt": "beta\n",
	})
	provider := newRecorder(t, "")
	provider.configure(fixture, "")

	// Item 1: answer-only prompt with tools on writes no file_changes row and creates no snapshots folder.
	fixture.runReal(0, "--trust", "just answer without running tools")
	var fileChangesCount int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM file_changes`).Scan(&fileChangesCount); err != nil {
		t.Fatal(err)
	}
	if fileChangesCount != 0 {
		t.Fatalf("answer-only run with tools on wrote %d file_changes rows, want 0", fileChangesCount)
	}
	matches, _ := filepath.Glob(filepath.Join(fixture.dataDirectory, "sandbox", "*", "snapshots"))
	if len(matches) != 0 {
		t.Fatalf("answer-only run with tools on created snapshot store: %v", matches)
	}

	// Item 1: once a run executes a command, file tracking runs before the command and uio undo restores its edit.
	provider.mutex.Lock()
	provider.requests = nil
	provider.command = "echo changed > a.txt"
	provider.mutex.Unlock()
	fixture.runReal(0, "edit a.txt")
	if err := fixture.database().QueryRow(`SELECT count(*) FROM file_changes`).Scan(&fileChangesCount); err != nil {
		t.Fatal(err)
	}
	if fileChangesCount != 1 {
		t.Fatalf("run with command wrote %d file_changes rows, want 1", fileChangesCount)
	}
	if data, err := os.ReadFile(filepath.Join(fixture.workingDirectory, "a.txt")); err != nil || string(data) != "changed\n" {
		t.Fatalf("expected command edit in a.txt, got %q %v", string(data), err)
	}
	fixture.runReal(0, "undo")
	if data, err := os.ReadFile(filepath.Join(fixture.workingDirectory, "a.txt")); err != nil || string(data) != "alpha\n" {
		t.Fatalf("undo did not restore a.txt after lazy snapshot: %q %v", string(data), err)
	}

	// Item 2: a Git repository above the Git file limit skips snapshots and prints its notice once per project.
	largeFixture := setup(t)
	gitProject(t, largeFixture, map[string]string{
		"f1.txt": "1\n",
		"f2.txt": "2\n",
		"f3.txt": "3\n",
		"f4.txt": "4\n",
	})
	largeProvider := newRecorder(t, "")
	largeProvider.configure(largeFixture, "")
	largeProvider.command = "echo edited > f1.txt"
	runWithLimit := func(arguments ...string) string {
		t.Helper()
		command := largeFixture.real(arguments...)
		command.Env = append(command.Env, "UIO_TEST_MAX_GIT_FILES=2")
		var stdout, stderr bytes.Buffer
		command.Stdout, command.Stderr = &stdout, &stderr
		if err := command.Run(); err != nil {
			t.Fatalf("%v failed: %v stderr=%s", arguments, err, stderr.String())
		}
		return stderr.String()
	}

	firstStderr := runWithLimit("--trust", "first edit in large repo")
	if !strings.Contains(firstStderr, "holds more than 2 files, so undo is off for this repository") {
		t.Fatalf("expected one-time large Git repo notice on first run, got stderr:\n%s", firstStderr)
	}
	if err := largeFixture.database().QueryRow(`SELECT count(*) FROM file_changes`).Scan(&fileChangesCount); err != nil {
		t.Fatal(err)
	}
	if fileChangesCount != 0 {
		t.Fatalf("large Git repo wrote %d file_changes rows, want 0", fileChangesCount)
	}

	largeProvider.mutex.Lock()
	largeProvider.requests = nil
	largeProvider.mutex.Unlock()
	secondStderr := runWithLimit("second edit in large repo")
	if strings.Contains(secondStderr, "holds more than 2 files") || strings.Contains(secondStderr, "cannot be undone") {
		t.Fatalf("expected large Git repo notice only once, got second stderr:\n%s", secondStderr)
	}
}
