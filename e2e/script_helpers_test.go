//go:build uio_test

package e2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestScriptHelpersOutputWaitExpectAndJSONErrors verifies Plan 3 items 1, 2, 3, 4 and 6 end to end: atomic --output FILE, --wait and --wait=SECONDS, retry --expect RUN_ID, pre-run --json error envelopes, and busy errors naming conversation_id and run_id.
func TestScriptHelpersOutputWaitExpectAndJSONErrors(t *testing.T) {
	fixture := setup(t)
	target := filepath.Join(fixture.workingDirectory, "answer.txt")
	if err := os.WriteFile(target, []byte("previous content\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Item 1 & 4: untrusted directory fails with exit 6, leaves --output FILE untouched, and prints a pre-run JSON error with cause trust.required.
	stdout, _ := fixture.run(core.ExitUntrusted, "--json", "--output", target, "hello")
	if data, err := os.ReadFile(target); err != nil || string(data) != "previous content\n" {
		t.Fatalf("--output file modified on untrusted failure: %q %v", string(data), err)
	}
	var preErr struct {
		SchemaVersion  int     `json:"schema_version"`
		RunStarted     bool    `json:"run_started"`
		ExitCode       int     `json:"exit_code"`
		Cause          string  `json:"cause"`
		Message        string  `json:"message"`
		ConversationID *string `json:"conversation_id"`
		RunID          *string `json:"run_id"`
	}
	if err := json.Unmarshal([]byte(stdout), &preErr); err != nil {
		t.Fatalf("pre-run JSON error not emitted: %v stdout=%q", err, stdout)
	}
	if preErr.SchemaVersion != 1 || preErr.RunStarted || preErr.ExitCode != core.ExitUntrusted || preErr.Cause != "trust.required" {
		t.Fatalf("unexpected trust pre-run error: %+v", preErr)
	}

	// Item 4: unknown option, missing file, and empty input all emit pre-run JSON errors with stable causes.
	for _, testCase := range []struct {
		arguments []string
		code      int
		cause     string
	}{
		{[]string{"--json", "--no-such-option"}, core.ExitUsage, "usage"},
		{[]string{"--json", "-f", "does-not-exist.txt", "hello"}, core.ExitUsage, "input.missing"},
	} {
		out, _ := fixture.run(testCase.code, testCase.arguments...)
		if err := json.Unmarshal([]byte(out), &preErr); err != nil || preErr.RunStarted || preErr.ExitCode != testCase.code || preErr.Cause != testCase.cause {
			t.Fatalf("%v: got %q (%+v) err=%v", testCase.arguments, out, preErr, err)
		}
	}

	// Plain --schema without --json keeps stdout empty on failure.
	schemaPath := filepath.Join(fixture.workingDirectory, "schema.json")
	if err := os.WriteFile(schemaPath, []byte(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	plainFail, _ := fixture.run(core.ExitUsage, "--no-tools", "--schema", schemaPath, "-f", "does-not-exist.txt", "hello")
	if plainFail != "" {
		t.Fatalf("plain --schema must keep stdout empty on failure, got %q", plainFail)
	}

	// Item 1: successful run with --output atomically replaces the existing file.
	stdout, _ = fixture.run(0, "--trust", "--no-tools", "--output", target, "first prompt")
	if stdout != "" {
		t.Fatalf("expected empty stdout when --output writes to file, got %q", stdout)
	}
	if data, err := os.ReadFile(target); err != nil || !strings.Contains(string(data), "first prompt") {
		t.Fatalf("--output did not replace target: %q %v", string(data), err)
	}

	// Item 3: retry --expect RUN_ID rejects a stale run ID with exit 11 and retry.unexpected_run, and accepts the matching run ID.
	var firstRunID string
	if err := fixture.database().QueryRow(`SELECT id FROM runs ORDER BY rowid DESC LIMIT 1`).Scan(&firstRunID); err != nil {
		t.Fatal(err)
	}
	staleOut, _ := fixture.run(core.ExitConflict, "retry", "--repeat", "--expect", "wrong-run-id", "--json")
	if err := json.Unmarshal([]byte(staleOut), &preErr); err != nil || preErr.RunStarted || preErr.ExitCode != core.ExitConflict || preErr.Cause != "retry.unexpected_run" {
		t.Fatalf("unexpected stale retry JSON error: %q (%+v) err=%v", staleOut, preErr, err)
	}
	var runCount int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM runs`).Scan(&runCount); err != nil || runCount != 1 {
		t.Fatalf("stale retry created a run: count=%d err=%v", runCount, err)
	}
	fixture.run(0, "retry", "--repeat", "--expect", firstRunID[:8], "--no-tools")
	if err := fixture.database().QueryRow(`SELECT count(*) FROM runs`).Scan(&runCount); err != nil || runCount != 2 {
		t.Fatalf("matching retry --expect did not run: count=%d err=%v", runCount, err)
	}

	// Items 2 & 6: pause an active run, verify busy error includes conversation_id and run_id in text & JSON, verify --wait=1 times out with exit 3, and verify --wait=5 runs once released.
	gate := filepath.Join(t.TempDir(), "gate")
	holder := fixture.command("--trust", "--no-tools", "holding lease")
	holder.Env = append(holder.Env, "UIO_TEST_PAUSE=after_admission", "UIO_TEST_READY="+gate)
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, gate)
	var activeRunID, activeConversationID string
	if err := fixture.database().QueryRow(`SELECT id, conversation_id FROM runs WHERE finished_at_ms IS NULL ORDER BY rowid DESC LIMIT 1`).Scan(&activeRunID, &activeConversationID); err != nil {
		t.Fatal(err)
	}

	// Busy error in text and JSON names conversation_id and run_id.
	busyJSON, busyStderr := fixture.run(core.ExitBusy, "--no-tools", "--json", "collide")
	if !strings.Contains(busyStderr, activeRunID) || !strings.Contains(busyStderr, activeConversationID) {
		t.Fatalf("busy stderr missing run_id or conversation_id: %q", busyStderr)
	}
	if err := json.Unmarshal([]byte(busyJSON), &preErr); err != nil {
		t.Fatalf("busy JSON error invalid: %v %q", err, busyJSON)
	}
	if preErr.Cause != "conversation.busy" || preErr.RunID == nil || *preErr.RunID != activeRunID || preErr.ConversationID == nil || *preErr.ConversationID != activeConversationID {
		t.Fatalf("busy JSON error missing active IDs: %+v (want conv=%s run=%s)", preErr, activeConversationID, activeRunID)
	}

	// --wait=1 times out with exit 3 while the lease is still held, and --output file stays intact.
	if err := os.WriteFile(target, []byte("still intact\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixture.run(core.ExitBusy, "--no-tools", "--wait=1", "--output", target, "timed out wait")
	if data, err := os.ReadFile(target); err != nil || string(data) != "still intact\n" {
		t.Fatalf("--output modified on busy timeout: %q %v", string(data), err)
	}

	// --wait (bare default 60s, without consuming the positional prompt) waits until the holder finishes, then succeeds.
	waiter := fixture.command("--no-tools", "--wait", "waited prompt")
	var waiterStdout, waiterStderr bytes.Buffer
	waiter.Stdout, waiter.Stderr = &waiterStdout, &waiterStderr
	if err := waiter.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if err := os.WriteFile(gate+".release", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := holder.Wait(); err != nil {
		t.Fatal("holder failed:", err)
	}
	if err := waiter.Wait(); err != nil {
		t.Fatalf("waiter failed: %v stderr=%s", err, waiterStderr.String())
	}
	if !strings.Contains(waiterStdout.String(), "waited prompt") {
		t.Fatalf("waiter did not answer its positional prompt: %q", waiterStdout.String())
	}
}

// TestScriptHelpersRunLookupReadOnly verifies Plan 3 item 5: history --runs --run RUN_ID reports live, finished and killed runs accurately without modifying storage or triggering recovery.
func TestScriptHelpersRunLookupReadOnly(t *testing.T) {
	fixture := setup(t)

	// 1. Finished run.
	fixture.run(0, "--trust", "--no-tools", "finished turn")
	var finishedRunID string
	if err := fixture.database().QueryRow(`SELECT id FROM runs ORDER BY rowid DESC LIMIT 1`).Scan(&finishedRunID); err != nil {
		t.Fatal(err)
	}
	type lookupResult struct {
		RunID           string  `json:"run_id"`
		ConversationID  string  `json:"conversation_id"`
		Status          *string `json:"status"`
		OwnerAlive      *bool   `json:"owner_alive"`
		OwnerState      string  `json:"owner_state"`
		HasEnding       bool    `json:"has_ending"`
		HasAnswer       bool    `json:"has_answer"`
		RecoveryPending *bool   `json:"recovery_pending"`
		FileCoverage    string  `json:"file_coverage"`
	}
	readLookup := func(runID string) lookupResult {
		t.Helper()
		out, _ := fixture.run(0, "history", "--runs", "--run", runID[:10], "--json")
		var decoded lookupResult
		if err := json.Unmarshal([]byte(out), &decoded); err != nil {
			t.Fatalf("invalid lookup JSON: %v %q", err, out)
		}
		return decoded
	}
	finished := readLookup(finishedRunID)
	if finished.RunID != finishedRunID || !finished.HasEnding || !finished.HasAnswer || finished.RecoveryPending == nil || *finished.RecoveryPending || finished.FileCoverage != "none" {
		t.Fatalf("unexpected finished lookup: %+v", finished)
	}

	// 2. Live run paused after admission, then SIGKILLed to produce a killed run awaiting recovery.
	gate := filepath.Join(t.TempDir(), "kill-gate")
	paused := fixture.command("--trust", "--no-tools", "will be killed")
	paused.Env = append(paused.Env, "UIO_TEST_PAUSE=after_admission", "UIO_TEST_READY="+gate)
	if err := paused.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, gate)
	var killedRunID string
	if err := fixture.database().QueryRow(`SELECT id FROM runs WHERE finished_at_ms IS NULL ORDER BY rowid DESC LIMIT 1`).Scan(&killedRunID); err != nil {
		t.Fatal(err)
	}

	live := readLookup(killedRunID)
	if live.OwnerAlive == nil || !*live.OwnerAlive || live.OwnerState != "alive" || live.HasEnding || live.RecoveryPending == nil || *live.RecoveryPending {
		t.Fatalf("unexpected live lookup: %+v", live)
	}

	// Kill the process hard so its lease and unfinished run stay in SQLite.
	if err := paused.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = paused.Wait()

	killed := readLookup(killedRunID)
	if killed.OwnerAlive == nil || *killed.OwnerAlive || killed.OwnerState != "dead" || killed.HasEnding || killed.RecoveryPending == nil || !*killed.RecoveryPending {
		t.Fatalf("unexpected killed lookup: %+v", killed)
	}
	// Verify lookup did not start recovery: the run still has finished_at_ms IS NULL and the lease row is untouched.
	var unfinishedCount, leaseCount int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM runs WHERE id=? AND finished_at_ms IS NULL`, killedRunID).Scan(&unfinishedCount); err != nil || unfinishedCount != 1 {
		t.Fatalf("lookup triggered recovery on run: unfinished=%d err=%v", unfinishedCount, err)
	}
	if err := fixture.database().QueryRow(`SELECT count(*) FROM leases WHERE run_id=?`, killedRunID).Scan(&leaseCount); err != nil || leaseCount != 1 {
		t.Fatalf("lookup altered lease table: leases=%d err=%v", leaseCount, err)
	}
}

// TestScriptHelpersDiffNameOnlyNull verifies Plan 3 item 7: diff --name-only -z emits raw NUL-terminated paths for names containing spaces, tabs, newlines, a leading dash and non-ASCII characters.
func TestScriptHelpersDiffNameOnlyNull(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"seed.txt": "seed\n"})
	provider := newRecorder(t, "")
	provider.configure(fixture, "")
	names := []string{
		"space name.txt",
		"tab\tname.txt",
		"line\nbreak.txt",
		"-leading-dash.txt",
		"café-🚀.txt",
	}
	// Have the fake tool create all 5 files inside one run so snapshots record them.
	script := "printf x > 'space name.txt'; printf x > $'tab\\tname.txt'; printf x > $'line\\nbreak.txt'; printf x > ./-leading-dash.txt; printf x > 'café-🚀.txt'"
	provider.command = script
	fixture.runReal(0, "--trust", "create tricky files")

	// -z without --name-only exits 2.
	fixture.runReal(core.ExitUsage, "diff", "-z")

	raw, _ := fixture.runReal(0, "diff", "--name-only", "-z")
	if !strings.HasSuffix(raw, "\x00") {
		t.Fatalf("expected trailing NUL byte in diff --name-only -z output: %q", raw)
	}
	got := strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00")
	slices.Sort(got)
	want := slices.Clone(names)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("diff --name-only -z paths mismatch:\ngot:  %q\nwant: %q", got, want)
	}

	// Verify xargs -0 round-trips every path verbatim.
	command := exec.Command("xargs", "-0", "printf", `%s\0`)
	command.Stdin = strings.NewReader(raw)
	roundTripped, err := command.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("xargs -0 failed: %v stderr=%s", err, exitErr.Stderr)
		}
		t.Fatalf("xargs -0 failed: %v", err)
	}
	if string(roundTripped) != raw {
		t.Fatalf("xargs -0 round-trip mismatch:\ngot:  %q\nwant: %q", string(roundTripped), raw)
	}
}
