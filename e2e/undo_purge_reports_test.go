//go:build uio_test

package e2e

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/snapshot"
)

// pausedReal starts a real-provider command paused at point and returns the running command and the go-file path that resumes it.
func pausedReal(fixture *testFixture, point string, arguments ...string) (*exec.Cmd, string) {
	fixture.t.Helper()
	ready := filepath.Join(fixture.t.TempDir(), "ready-"+point)
	goFile := ready + ".release"
	command := fixture.real(arguments...)
	command.Env = append(command.Env, "UIO_TEST_PAUSE="+point, "UIO_TEST_READY="+ready)
	if err := command.Start(); err != nil {
		fixture.t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(ready); err == nil {
			return command, goFile
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = command.Process.Kill()
	_ = command.Wait()
	fixture.t.Fatalf("pause was not reached %s", ready)
	return nil, ""
}

// TestUndoDryRunSummaryReportsPathsRemovalsExclusionsAndRecovery verifies that undo --dry-run reports path count, new files to remove, coverage exclusions and recovery status on stderr and in JSON for both an editor save during a run and a crash-recovered run.
func TestUndoDryRunSummaryReportsPathsRemovalsExclusionsAndRecovery(t *testing.T) {
	fixture := setup(t)
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "existing.txt"), []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, ".env"), []byte("SECRET=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	provider := newRecorder(t, "")
	provider.configure(fixture, "")

	// Seed the conversation with a trusted turn.
	fixture.runReal(0, "--trust", "seed conversation")

	// Pause mid-run and simulate an editor creating a new file while the agent edits existing.txt.
	provider.mutex.Lock()
	provider.requests = nil
	provider.command = "printf edited > existing.txt"
	provider.mutex.Unlock()
	command, goFile := pausedReal(fixture, "after_tool_result", "edit existing")
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "editor-note.txt"), []byte("saved in editor\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err != nil {
		t.Fatal(err)
	}

	stdout, stderr := fixture.runReal(0, "undo", "--dry-run")
	for _, want := range []string{"2 paths", "1 new file will be removed", "coverage exclusions: .env", "recovered final snapshot: no"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("undo --dry-run stderr missing %q:\nstderr=%s\nstdout=%s", want, stderr, stdout)
		}
	}

	jsonOut, _ := fixture.runReal(0, "undo", "--dry-run", "--json")
	var preview struct {
		PathCount              int      `json:"path_count"`
		RemoveCount            int      `json:"remove_count"`
		CoverageExclusions     []string `json:"coverage_exclusions"`
		RecoveredFinalSnapshot bool     `json:"recovered_final_snapshot"`
		CanApplyWithoutForce   bool     `json:"can_apply_without_force"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &preview); err != nil {
		t.Fatal(err, jsonOut)
	}
	if preview.PathCount != 2 || preview.RemoveCount != 1 || preview.RecoveredFinalSnapshot || !preview.CanApplyWithoutForce {
		t.Fatalf("unexpected editor-save preview: %+v (%s)", preview, jsonOut)
	}
	if !slices.Contains(preview.CoverageExclusions, ".env") {
		t.Fatalf("expected .env in coverage_exclusions: %+v", preview.CoverageExclusions)
	}

	// Kill a second run before its final snapshot so recovery supplies the final snapshot.
	provider.mutex.Lock()
	provider.requests = nil
	provider.command = "printf created > created.txt"
	provider.mutex.Unlock()
	killed, _ := pausedReal(fixture, "after_tool_result", "create file")
	if err := killed.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = killed.Wait()
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "after-crash.txt"), []byte("later\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr = fixture.runReal(0, "undo", "--dry-run")
	for _, want := range []string{"2 paths", "2 new files will be removed", "coverage exclusions: .env", "recovered final snapshot: yes"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("recovered undo --dry-run stderr missing %q:\nstderr=%s\nstdout=%s", want, stderr, stdout)
		}
	}

	jsonOut, _ = fixture.runReal(0, "undo", "--dry-run", "--json")
	if err := json.Unmarshal([]byte(jsonOut), &preview); err != nil {
		t.Fatal(err, jsonOut)
	}
	if preview.PathCount != 2 || preview.RemoveCount != 2 || !preview.RecoveredFinalSnapshot || preview.CanApplyWithoutForce {
		t.Fatalf("unexpected recovered preview: %+v (%s)", preview, jsonOut)
	}
	if !slices.Contains(preview.CoverageExclusions, ".env") {
		t.Fatalf("expected .env in recovered coverage_exclusions: %+v", preview.CoverageExclusions)
	}
}

// snapshotHasLatest checks whether refs/uio/latest exists in the project's private snapshot store.
func snapshotHasLatest(t *testing.T, dataDirectory, projectRoot string) bool {
	t.Helper()
	resolvedRoot, err := filepath.EvalSymlinks(projectRoot)
	if err != nil {
		resolvedRoot = projectRoot
	}
	storeDir := snapshot.StoreOf(context.Background(), dataDirectory, resolvedRoot).Directory()
	cmd := exec.Command("git", "--git-dir", storeDir, "show-ref", "--verify", "--quiet", "refs/uio/latest")
	return cmd.Run() == nil
}

// TestPurgeSnapshotCacheAndRemainingReport verifies that purging one of two conversations keeps refs/uio/latest and says so, while purging the last conversation drops refs/uio/latest and reports what remains.
func TestPurgeSnapshotCacheAndRemainingReport(t *testing.T) {
	fixture := setup(t)
	provider := newRecorder(t, "printf one > a.txt")
	provider.configure(fixture, "")
	fixture.runReal(0, "--name", "first", "--trust", "write a")

	provider.mutex.Lock()
	provider.requests = nil
	provider.command = "printf two > b.txt"
	provider.mutex.Unlock()
	fixture.runReal(0, "--name", "second", "--trust", "write b")

	var secondID string
	if err := fixture.database().QueryRow(`SELECT id FROM conversations WHERE name='second'`).Scan(&secondID); err != nil {
		t.Fatal(err)
	}
	if !snapshotHasLatest(t, fixture.dataDirectory, fixture.workingDirectory) {
		t.Fatal("expected refs/uio/latest to exist before purge")
	}

	// Purging one of two conversations keeps the snapshot cache and reports when it was taken and how to remove the rest for this project.
	textOut, _ := fixture.runReal(0, "delete", "--purge", "first")
	if !snapshotHasLatest(t, fixture.dataDirectory, fixture.workingDirectory) {
		t.Fatal("purging one of two conversations dropped refs/uio/latest")
	}
	for _, want := range []string{
		"Purged first",
		"The project snapshot cache stays (taken ",
		"accounting",
		"To remove the rest for this project: uio delete --purge " + secondID[:12] + " && uio cleanup",
	} {
		if !strings.Contains(textOut, want) {
			t.Fatalf("purge output missing %q:\n%s", want, textOut)
		}
	}

	// Purging the last conversation drops refs/uio/latest and reports what remains in JSON.
	jsonOut, _ := fixture.runReal(0, "delete", "--purge", "second", "--json")
	if snapshotHasLatest(t, fixture.dataDirectory, fixture.workingDirectory) {
		t.Fatal("purging the last conversation left refs/uio/latest behind")
	}
	var result struct {
		Purged        bool `json:"purged"`
		UsageRequests int  `json:"usage_requests"`
		SnapshotCache struct {
			Kept      bool   `json:"kept"`
			Dropped   bool   `json:"dropped"`
			TakenAtMS *int64 `json:"taken_at_ms"`
		} `json:"snapshot_cache"`
		NextCommand *string `json:"next_command"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &result); err != nil {
		t.Fatal(err, jsonOut)
	}
	if !result.Purged || result.SnapshotCache.Kept || !result.SnapshotCache.Dropped || result.SnapshotCache.TakenAtMS != nil {
		t.Fatalf("unexpected last-conversation purge cache state: %+v (%s)", result, jsonOut)
	}
	if result.UsageRequests == 0 {
		t.Fatalf("expected remaining usage_requests > 0: %s", jsonOut)
	}
	if result.NextCommand == nil || *result.NextCommand != "uio cleanup" {
		t.Fatalf("expected next_command uio cleanup, got %v (%s)", result.NextCommand, jsonOut)
	}

	// Verify text output when purging the sole conversation of a project.
	single := setup(t)
	singleProvider := newRecorder(t, "printf solo > solo.txt")
	singleProvider.configure(single, "")
	single.runReal(0, "--name", "only", "--trust", "write solo")
	soloOut, _ := single.runReal(0, "delete", "--purge", "only")
	if snapshotHasLatest(t, single.dataDirectory, single.workingDirectory) {
		t.Fatal("purging the sole conversation left refs/uio/latest behind")
	}
	for _, want := range []string{
		"Purged only",
		"Dropped the project snapshot cache (last conversation of this project).",
		"accounting",
		"To remove the rest for this project: uio cleanup",
	} {
		if !strings.Contains(soloOut, want) {
			t.Fatalf("single-conversation purge output missing %q:\n%s", want, soloOut)
		}
	}
}
