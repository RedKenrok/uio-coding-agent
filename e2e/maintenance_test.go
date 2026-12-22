package e2e

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// boundary returns the key of the latest run_finished event of the fixture's conversation, for tests that fork or restore at a chosen point.
func boundary(fixture *testFixture) string {
	fixture.t.Helper()
	var key string
	if err := fixture.database().QueryRow(`SELECT key FROM events WHERE conversation_id=? AND kind='run_finished' ORDER BY id DESC LIMIT 1`, fixture.status().ID).Scan(&key); err != nil {
		fixture.t.Fatal(err)
	}
	return key
}

// TestMaintenanceRetainsLeaseWhenCleanupCannotVerifyOwner protects against taking over a conversation too early. While a paused invocation holds a conversation, maintenance commands refuse to touch it. They succeed only after the owner has been killed and its death is verified.
func TestMaintenanceRetainsLeaseWhenCleanupCannotVerifyOwner(t *testing.T) {
	for _, command := range []string{"fork", "delete", "cleanup"} {
		t.Run(command, func(t *testing.T) {
			fixture := setup(t)
			pausedCommand, _ := paused(fixture, "mid_tool", "fake:tools")
			parent := fixture.status()
			database := fixture.database()
			var processID, start int64
			if err := database.QueryRow(`SELECT supervisor_pid,supervisor_start_us FROM tool_processes`).Scan(&processID, &start); err != nil {
				t.Fatal(err)
			}
			// Cleanup may race a process that has already exited.
			_ = pausedCommand.Process.Kill()
			// These processes are deliberately stopped; their exit errors are expected.
			_ = pausedCommand.Wait()
			if _, err := database.Exec(`UPDATE tool_processes SET supervisor_pid=-1`); err != nil {
				t.Fatal(err)
			}
			arguments := []string{command}
			if command == "delete" {
				arguments = append(arguments, parent.ID)
			}
			fixture.run(1, arguments...)
			var leases, unfinished, recovered int
			if err := database.QueryRow(`SELECT count(*) FROM leases`).Scan(&leases); err != nil {
				t.Fatal(err)
			}
			if err := database.QueryRow(`SELECT count(*) FROM runs WHERE finished_at_ms IS NULL`).Scan(&unfinished); err != nil {
				t.Fatal(err)
			}
			if err := database.QueryRow(`SELECT count(*) FROM events WHERE kind='notice' AND json_extract(payload_json,'$.reason')='run_recovered'`).Scan(&recovered); err != nil {
				t.Fatal(err)
			}
			if leases != 1 || unfinished != 1 || recovered != 0 {
				t.Fatal(leases, unfinished, recovered)
			}
			if _, err := database.Exec(`UPDATE tool_processes SET supervisor_pid=?,supervisor_start_us=?`, processID, start); err != nil {
				t.Fatal(err)
			}
			fixture.run(0, arguments...)
		})
	}
}

// TestAutomaticCleanupAfterStdoutEOF protects consumers of uio output. Automatic cleanup runs after the answer has been written and standard output has reached end of file, so a reader on a pipe is never kept waiting by maintenance.
func TestAutomaticCleanupAfterStdoutEOF(t *testing.T) {
	fixture := setup(t)
	ready := filepath.Join(filepath.Dir(fixture.dataDirectory), "auto-ready")
	command := fixture.command("--trust", "hello")
	command.Env = append(command.Env, "UIO_TEST_PAUSE=after_automatic_cleanup_claim", "UIO_TEST_READY="+ready)
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if err = command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if command.ProcessState == nil {
			// Cleanup may race a process that has already exited.
			_ = command.Process.Kill()
			// These processes are deliberately stopped; their exit errors are expected.
			_ = command.Wait()
		}
	}()
	answer, err := io.ReadAll(stdout)
	if err != nil || !strings.Contains(string(answer), "hello") {
		t.Fatal(string(answer), err)
	}
	waitFile(t, ready)
	// The pause is still active after EOF, proving maintenance cannot hold a consumer's pipe open.
	if err = command.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatal("process finished before maintenance pause", err)
	}
	if err = os.WriteFile(ready+".release", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err = command.Wait(); err != nil {
		t.Fatal(err, stderr.String())
	}
}

// TestForkEmptyAndInheritedOnly protects fork semantics. An empty fork starts without events, a fork at an earlier point excludes later parent events, and an inherited-only fork copies no events but still answers with the inherited history and discovery context.
func TestForkEmptyAndInheritedOnly(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "clear")
	empty := fixture.status()
	fixture.run(0, "fork", "empty-branch")
	branch := fixture.status()
	if branch.ID == empty.ID || branch.Origin != "fork" || branch.WorkDir != "" {
		t.Fatal(branch)
	}
	fixture.run(0, "--trust", "hello")
	first := fixture.events()[1].Payload
	at := boundary(fixture)
	fixture.run(0, "later parent-only message")
	fixture.run(0, "fork", "before-later", "--at", at)
	child := fixture.status()
	fixture.run(0, "fork", "inherited-only")
	grandchild := fixture.status()
	var local int
	database := fixture.database()
	if err := database.QueryRow(`SELECT count(*) FROM events WHERE conversation_id IN (?,?)`, child.ID, grandchild.ID).Scan(&local); err != nil {
		t.Fatal(err)
	}
	if local != 0 {
		t.Fatal("fork copied events", local)
	}
	var parent string
	var selected sql.NullInt64
	if err := database.QueryRow(`SELECT parent_id,fork_event_id FROM conversations WHERE id=?`, grandchild.ID).Scan(&parent, &selected); err != nil || parent != child.ID || selected.Valid {
		t.Fatal(parent, selected, err)
	}
	output, _ := fixture.run(0, "what did I say?")
	if !strings.Contains(output, "hello") || strings.Contains(output, "later parent-only") {
		t.Fatal(output)
	}
	if !bytes.Equal(first, fixture.events()[1].Payload) {
		t.Fatal("inherited discovery changed")
	}
	fixture.run(0, "continue", branch.ID)
	fixture.run(0, "future parent-only message")
	fixture.run(0, "continue", grandchild.ID)
	output, _ = fixture.run(0, "what did I say?")
	if strings.Contains(output, "future parent-only") {
		t.Fatal(output)
	}
	fixture.run(2, "fork", "bad", "--at", "0000000000000000")
	if fixture.status().ID != grandchild.ID {
		t.Fatal("failed fork changed attachment")
	}
	fixture.run(0, "continue", child.ID)
	fixture.run(2, "fork", "wrong-parent", "--at", at)
	var leases int
	if err := database.QueryRow(`SELECT count(*) FROM leases`).Scan(&leases); err != nil {
		t.Fatal(err)
	}
	if leases != 0 {
		t.Fatal("maintenance leaked leases", leases)
	}
}

// TestForkEveryProtocolKeepsReplayAndEarlierChoice runs a fork at an earlier boundary for every provider protocol. The fork must exclude the parent's later prompt, keep the inherited request prefix byte for byte, and must not rebuild its inherited segments.
func TestForkEveryProtocolKeepsReplayAndEarlierChoice(t *testing.T) {
	for _, protocol := range []string{"openai-chat", "anthropic", "openai-responses"} {
		t.Run(protocol, func(t *testing.T) {
			fixture := setup(t)
			fakeProvider := newProtocolRecorder(t, "")
			fakeProvider.configure(fixture, protocol)
			fixture.runReal(0, "--trust", "first")
			parent := fixture.status()
			at := boundary(fixture)
			fixture.runReal(0, "later parent turn")
			before := fakeProvider.snapshot()[1]
			fixture.run(0, "fork", "branch", "--at", at)
			branch := fixture.status()
			fixture.runReal(0, "follow up")
			after := fakeProvider.snapshot()[2]
			first := requestItems(t, before)
			forked := requestItems(t, after)
			if len(first) != len(forked) {
				t.Fatal("earlier fork did not exclude the parent's later prompt")
			}
			for i := range first[:len(first)-1] {
				if !bytes.Equal(first[i], forked[i]) {
					t.Fatal("frozen prefix changed", i)
				}
			}
			if bytes.Contains(after, []byte("later parent turn")) {
				t.Fatal("later parent content leaked")
			}
			var copied, resets int
			database := fixture.database()
			if err := database.QueryRow(`SELECT count(*) FROM events WHERE conversation_id=? AND kind='projection_reset'`, branch.ID).Scan(&resets); err != nil {
				t.Fatal(err)
			}
			if err := database.QueryRow(`SELECT count(*) FROM request_segments s JOIN projection_epochs p ON p.id=s.epoch_id WHERE p.conversation_id=? AND s.source_event_id IN (SELECT id FROM events WHERE conversation_id=?)`, branch.ID, parent.ID).Scan(&copied); err != nil {
				t.Fatal(err)
			}
			if resets != 0 || copied != 0 {
				t.Fatal("fork rebuilt its inherited segments", copied, resets)
			}
			// A reset on a fork must find its inherited system and tools, then permanently discard signed reasoning.
			fakeProvider.mutex.Lock()
			fakeProvider.rejectAt = 4
			fakeProvider.mutex.Unlock()
			fixture.runReal(0, "reject reasoning")
			if len(fakeProvider.snapshot()) != 5 {
				t.Fatal(len(fakeProvider.snapshot()))
			}
			fixture.runReal(0, "next after reset")
			assertPrefix(t, fakeProvider.snapshot()[4], fakeProvider.snapshot()[5])
		})
	}
}

// TestDeleteRestoreNamesAttachmentsAndNoFallback protects deletion. A deleted conversation releases its name and shell attachments, other shells do not stay attached to the tombstone, and nothing falls back silently to another conversation. Restoring is refused while the name is taken.
func TestDeleteRestoreNamesAttachmentsAndNoFallback(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "original")
	original := fixture.status()
	fixture.run(0, "name", "reusable")
	fixture.key = "second-shell"
	fixture.run(0, "continue", original.ID)
	fixture.key = "test-shell"
	fixture.run(0, "delete", "reusable")
	fresh := fixture.status()
	if fresh.ID == original.ID || fresh.WorkDir != "" {
		t.Fatal(fresh)
	}
	fixture.key = "second-shell"
	if fixture.status().ID == original.ID {
		t.Fatal("second shell stayed on tombstone")
	}
	fixture.key = "test-shell"
	fixture.run(2, "continue", "-")
	fixture.run(2, "continue", original.ID)
	fixture.run(0, "--name", "reusable", "--trust", "new owner")
	fixture.run(2, "restore", original.ID)
	fixture.run(2, "restore", "reusable")
	fixture.run(0, "restore", original.ID, "restored")
	if fixture.status().ID != fresh.ID {
		t.Fatal("restore changed attachment")
	}
	fixture.run(0, "continue", "restored")
	output, _ := fixture.run(0, "what did I say?")
	if !strings.Contains(output, "original") || strings.Contains(output, "new owner") {
		t.Fatal(output)
	}
	fixture.run(0, "delete", "restored")
	fixture.run(0, "restore", original.ID, "")
	fixture.run(2, "name", original.ID)
	// A dead owner's tombstoned top row must never revive an older live attachment.
	database := fixture.database()
	if _, err := database.Exec(`INSERT INTO shell_attachments(shell_key,conversation_id,attached_at_ms) VALUES ('orphan',?,1)`, original.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`INSERT INTO shell_attachments(shell_key,conversation_id,owner_boot_id,shell_pid,shell_start_us,attached_at_ms) VALUES ('orphan',?,'prior-boot',999,1,1)`, fresh.ID); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "delete", fresh.ID)
	fixture.key = "orphan"
	output, _ = fixture.run(0, "status", "--json")
	if strings.TrimSpace(output) != `{"schema_version":1,"conversation":null}` {
		t.Fatal("attachment fell back", output)
	}
	fixture.run(0, "--trust", "fresh after dead owner")
	if fixture.status().ID == original.ID {
		t.Fatal("prompt fell back")
	}
}

// TestMaintenanceBusyAndStaleRecovery protects maintenance against a live owner. Fork, delete and cleanup report that the conversation is busy while an invocation holds it, and succeed once that invocation is gone and its lease is stale.
func TestMaintenanceBusyAndStaleRecovery(t *testing.T) {
	for _, command := range []string{"fork", "delete", "cleanup"} {
		t.Run(command, func(t *testing.T) {
			fixture := setup(t)
			pausedCommand, _ := paused(fixture, "after_assistant_turn", "fake:tools")
			parent := fixture.status()
			switch command {
			case "fork":
				fixture.run(3, "fork")
			case "delete":
				fixture.run(3, "delete", parent.ID)
			default:
				fixture.run(0, "cleanup")
			}
			// Cleanup may race a process that has already exited.
			_ = pausedCommand.Process.Kill()
			// These processes are deliberately stopped; their exit errors are expected.
			_ = pausedCommand.Wait()
			switch command {
			case "fork":
				fixture.run(0, "fork")
			case "delete":
				fixture.run(0, "delete", parent.ID)
			case "cleanup":
				fixture.run(0, "cleanup")
			}
			database := fixture.database()
			var unfinished, results, recovered, leases int
			if err := database.QueryRow(`SELECT count(*) FROM runs WHERE finished_at_ms IS NULL`).Scan(&unfinished); err != nil {
				t.Fatal(err)
			}
			if err := database.QueryRow(`SELECT count(*) FROM events WHERE kind='tool_result' AND json_extract(payload_json,'$.result.status')='not_run'`).Scan(&results); err != nil {
				t.Fatal(err)
			}
			if err := database.QueryRow(`SELECT count(*) FROM events WHERE kind='notice' AND json_extract(payload_json,'$.reason')='run_recovered'`).Scan(&recovered); err != nil {
				t.Fatal(err)
			}
			if err := database.QueryRow(`SELECT count(*) FROM leases`).Scan(&leases); err != nil {
				t.Fatal(err)
			}
			if unfinished != 0 || results != 2 || recovered != 1 || leases != 0 {
				t.Fatal(unfinished, results, recovered, leases)
			}
		})
	}
}

// TestContextLimitSuggestsContinuableSmallerFork protects the advice given when a single message exceeds the context window. The error suggests a fork at an earlier boundary, and following that advice gives a conversation that can continue.
func TestContextLimitSuggestsContinuableSmallerFork(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newProtocolRecorder(t, "")
	fakeProvider.configure(fixture, "openai-chat")
	fixture.runReal(0, "--trust", "small first prompt")
	at := boundary(fixture)
	configPath := filepath.Join(filepath.Dir(fixture.dataDirectory), "config/uio/config.toml")
	content, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	// The window still holds a summary request, so only the large message cannot fit and compaction, which keeps the latest message whole, cannot help. The message stays below the 128 KiB that Linux allows for a single command-line argument.
	content = bytes.ReplaceAll(content, []byte("context_window = 1000000"), []byte("context_window = 30000"))
	if err = os.WriteFile(configPath, content, 0600); err != nil {
		t.Fatal(err)
	}
	_, stderr := fixture.runReal(4, strings.Repeat("large current message ", 5000))
	match := regexp.MustCompile(`uio fork shorter --at ([0-9a-z]+)`).FindStringSubmatch(stderr)
	if len(match) != 2 || match[1] != at {
		t.Fatal("no real earlier boundary", stderr)
	}
	fixture.run(0, "fork", "shorter", "--at", match[1])
	fixture.runReal(0, "short continuation")
	if bytes.Contains(fakeProvider.snapshot()[1], []byte("large current message")) {
		t.Fatal("recommended fork retained exhausted context")
	}
}

// TestMaintenanceAndAttachmentRaces runs maintenance commands and shell attachment changes at the same time. No command may attach a shell to a deleted conversation, and the database must have no foreign-key damage afterwards.
func TestMaintenanceAndAttachmentRaces(t *testing.T) {
	for range 8 {
		fixture := setup(t)
		fixture.run(0, "--trust", "original")
		parent := fixture.status()
		commands := []*exec.Cmd{fixture.command("continue", parent.ID), fixture.command("delete", parent.ID), fixture.command("cleanup", "--dry-run")}
		var waitGroup sync.WaitGroup
		for _, command := range commands {
			waitGroup.Add(1)
			go func(command *exec.Cmd) {
				defer waitGroup.Done()
				if err := command.Run(); err != nil {
					var exit *exec.ExitError
					if !errors.As(err, &exit) || exit.ExitCode() != 2 && exit.ExitCode() != 3 {
						t.Errorf("race: %v", err)
					}
				}
			}(command)
		}
		waitGroup.Wait()
		if fixture.status().ID == parent.ID {
			t.Fatal("race attached to tombstone")
		}
		var foreign string
		if err := fixture.database().QueryRow(`PRAGMA foreign_key_check`).Scan(&foreign); err != sql.ErrNoRows {
			t.Fatal("foreign-key damage", err)
		}
	}
}

// TestCleanupReclaimsTenThousandConversations checks cleanup at scale. With ten thousand unattached conversations, a dry run reports the snapshot count without changing the database size, and the real run reclaims disk space.
func TestCleanupReclaimsTenThousandConversations(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "keep this attached conversation")
	database := fixture.database()
	transaction, err := database.Begin()
	if err != nil {
		t.Fatal(err)
	}
	statement, err := transaction.Prepare(`INSERT INTO conversations(id,origin,prompt_hash,created_at_ms,last_active_at_ms) SELECT ?,'new',prompt_hash,1,1 FROM conversations LIMIT 1`)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 10000 {
		if _, err = statement.Exec(fmt.Sprintf("f%031x", i)); err != nil {
			t.Fatal(err)
		}
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	_ = statement.Close()
	if err = transaction.Commit(); err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	_ = database.Close()
	size := func() int64 {
		var count int64
		for _, suffix := range []string{"", "-wal"} {
			if fileInfo, err := os.Stat(filepath.Join(fixture.dataDirectory, "uio.db") + suffix); err == nil {
				count += fileInfo.Size()
			}
		}
		return count
	}
	before := size()
	start := time.Now()
	output, _ := fixture.run(0, "cleanup", "--dry-run")
	if !strings.Contains(output, "Would purge 10000 conversations") {
		t.Fatal("wrong snapshot count", output[len(output)-min(len(output), 200):])
	}
	if size() != before {
		t.Fatal("dry run changed database size")
	}
	output, _ = fixture.run(0, "cleanup")
	after := size()
	if after >= before || !strings.Contains(output, "Purged 10000 conversations") {
		t.Fatal("no space reclaimed", before, after)
	}
	t.Logf("10,000 conversations: %d -> %d bytes, cleanup and dry run %s", before, after, time.Since(start))
}

// TestMaintenanceSerializesWithPromptForkRestoreAndCleanup starts prompts, forks, restores and cleanup together. They must serialize cleanly, with no failed command and no foreign-key damage.
func TestMaintenanceSerializesWithPromptForkRestoreAndCleanup(t *testing.T) {
	for range 8 {
		fixture := setup(t)
		fixture.run(0, "--trust", "original")
		parent := fixture.status()
		commands := []*exec.Cmd{fixture.command("-c", parent.ID, "concurrent prompt"), fixture.command("fork", "concurrent-branch"), fixture.command("delete", parent.ID), fixture.command("restore", parent.ID, "restored"), fixture.command("cleanup")}
		var waitGroup sync.WaitGroup
		for _, command := range commands {
			waitGroup.Add(1)
			go func(command *exec.Cmd) {
				defer waitGroup.Done()
				var stderr bytes.Buffer
				command.Stderr = &stderr
				if err := command.Run(); err != nil {
					var exit *exec.ExitError
					if !errors.As(err, &exit) || exit.ExitCode() != 2 && exit.ExitCode() != 3 {
						t.Errorf("race %q: %v: %s", command.Args, err, stderr.String())
					}
				}
			}(command)
		}
		waitGroup.Wait()
		current := fixture.status()
		database := fixture.database()
		var leases, unfinished, deleted int
		if err := database.QueryRow(`SELECT count(*) FROM leases`).Scan(&leases); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRow(`SELECT count(*) FROM runs WHERE finished_at_ms IS NULL`).Scan(&unfinished); err != nil {
			t.Fatal(err)
		}
		if err := database.QueryRow(`SELECT count(*) FROM conversations WHERE id=? AND deleted_at_ms IS NOT NULL`, current.ID).Scan(&deleted); err != nil {
			t.Fatal(err)
		}
		if leases != 0 || unfinished != 0 || deleted != 0 {
			t.Fatal(leases, unfinished, deleted)
		}
		rows, err := database.Query(`PRAGMA foreign_key_check`)
		if err != nil {
			t.Fatal(err)
		}
		if rows.Next() {
			t.Fatal("foreign-key damage after concurrent maintenance")
		}
		if err = rows.Err(); err != nil {
			t.Fatal(err)
		}
		// The operation's result is already determined; closing this handle is cleanup only.
		_ = rows.Close()
	}
}

// TestStatusShowsWhenCleanupMayRemove protects the cleanup part of uio status: the date the age rules allow automatic cleanup to remove a conversation, and what keeps it, for an attached conversation, one a fork reads from and a plain one.
func TestStatusShowsWhenCleanupMayRemove(t *testing.T) {
	fixture := setup(t)
	type cleanupView struct {
		LastActive int64 `json:"last_active_at_ms"`
		Cleanup    *struct {
			EligibleAt *int64  `json:"eligible_at_ms"`
			KeptBy     *string `json:"kept_by"`
		} `json:"cleanup"`
	}
	check := func(want string, arguments ...string) {
		t.Helper()
		output, _ := fixture.run(0, append([]string{"status", "--json"}, arguments...)...)
		var view cleanupView
		if err := member(output, "conversation", &view); err != nil || view.Cleanup == nil || view.Cleanup.EligibleAt == nil {
			t.Fatal(output, err)
		}
		keptBy := ""
		if view.Cleanup.KeptBy != nil {
			keptBy = *view.Cleanup.KeptBy
		}
		if *view.Cleanup.EligibleAt != view.LastActive+30*24*3600*1000 || keptBy != want {
			t.Fatalf("want kept by %q: %s", want, output)
		}
	}
	fixture.run(0, "--trust", "first task")
	parent := fixture.status()
	check("attached")
	fixture.run(0, "fork", "forked")
	forked := fixture.status()
	check("fork", "-c", parent.ID)
	fixture.run(0, "clear")
	attached := fixture.status()
	check("", "-c", "forked")
	if text, _ := fixture.run(0, "status", "-c", parent.ID); !strings.Contains(text, "Cleanup: may be removed from ") || !strings.Contains(text, "kept while a fork or summary reads its history") {
		t.Fatal(text)
	}
	dryRunText, _ := fixture.run(0, "cleanup", "--dry-run")
	if !strings.Contains(dryRunText, "Cleanup schedule (eligible means automatic cleanup may remove a conversation once unprotected, not that it is removed immediately):") ||
		!strings.Contains(dryRunText, parent.ID+"  eligible from ") ||
		!strings.Contains(dryRunText, "(kept: a surviving fork reads its history)") ||
		!strings.Contains(dryRunText, forked.ID+"  eligible from ") ||
		!strings.Contains(dryRunText, attached.ID+"  eligible from ") ||
		!strings.Contains(dryRunText, "(kept: attached to a running shell)") {
		t.Fatalf("unexpected cleanup --dry-run text:\n%s", dryRunText)
	}
	dryRunJSON, _ := fixture.run(0, "cleanup", "--dry-run", "--json")
	var schedule []struct {
		ID         string  `json:"conversation_id"`
		EligibleAt *int64  `json:"eligible_at_ms"`
		KeptBy     *string `json:"kept_by"`
	}
	if err := member(dryRunJSON, "schedule", &schedule); err != nil {
		t.Fatal(dryRunJSON, err)
	}
	byID := map[string]string{}
	for _, entry := range schedule {
		if entry.EligibleAt == nil {
			t.Fatalf("missing eligible_at_ms in schedule: %+v", entry)
		}
		if entry.KeptBy != nil {
			byID[entry.ID] = *entry.KeptBy
		} else {
			byID[entry.ID] = ""
		}
	}
	if byID[parent.ID] != "fork" || byID[attached.ID] != "attached" || byID[forked.ID] != "" {
		t.Fatalf("unexpected cleanup --dry-run schedule: %+v (%s)", byID, dryRunJSON)
	}
}
