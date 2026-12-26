package retention

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// These tests run retention against a real store, so planning and the store's primitives agree on what each row means.

// setup opens a store in a private directory with one leased conversation.
func setup(t *testing.T) *store.Store {
	t.Helper()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	testStore, err := store.Open(context.Background(), directory, store.Options{Processes: procinfo.System{}, Prompt: store.Prompt{System: "system", Tools: "[]"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testStore.Close() })
	// A leased conversation that every test keeps, like the conversation of a running prompt.
	conversation, err := testStore.Select(context.Background(), procinfo.Route{Key: "test"}, store.Selection{}, true)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = testStore.Acquire(context.Background(), conversation.ID, owner); err != nil {
		t.Fatal(err)
	}
	return testStore
}

// now is the current time in milliseconds, the unit of stored timestamps.
func now() int64 { return time.Now().UnixMilli() }

// collectOnce runs one pass on a fresh maintenance connection, as uio cleanup does.
func collectOnce(ctx context.Context, testStore *store.Store, policy Policy, dryRun bool) (Report, error) {
	maintenance, err := testStore.Maintenance(ctx)
	if err != nil {
		return Report{}, err
	}
	defer func() { _ = maintenance.Close() }()
	return Collect(ctx, maintenance, procinfo.Alive, policy, dryRun)
}

// seedConversation inserts a conversation row, and with user a finished run holding one user message, so tests can build exact ancestry without running prompts.
func seedConversation(t *testing.T, testStore *store.Store, id, origin, parent, name string, user bool) {
	t.Helper()
	var parentID, conversationName any
	if parent != "" {
		parentID = parent
	}
	if name != "" {
		conversationName = name
	}
	scope := ""
	if origin == "subagent" {
		scope = parent
	}
	if _, err := testStore.DB.Exec(`INSERT INTO conversations(id,origin,parent_id,name,name_scope,created_at_ms,last_active_at_ms) VALUES (?,?,?,?,?,1,1)`, id, origin, parentID, conversationName, scope); err != nil {
		t.Fatal(err)
	}
	if user {
		if _, err := testStore.DB.Exec(`INSERT INTO runs(id,conversation_id,role,owner_boot_id,owner_pid,owner_start_us,provider,model,finished_at_ms,status) VALUES (?,?,'primary','prior-boot',42,1,'fake','echo',1,'completed')`, id+"-run", id); err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"run_started", "user_message", "run_finished"} {
			if _, err := testStore.DB.Exec(`INSERT INTO events(key,conversation_id,run_id,kind,created_at_ms,payload_json) VALUES (lower(hex(randomblob(16))),?,?,?,1,'{"instruction":"seed","text":"seed","cwd":"/tmp"}')`, id, id+"-run", kind); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// exists reports whether a conversation row is still stored.
func exists(t *testing.T, testStore *store.Store, id string) bool {
	t.Helper()
	var count int
	if err := testStore.DB.QueryRow(`SELECT count(*) FROM conversations WHERE id=?`, id).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count == 1
}

// TestCleanupRetentionAndAttachmentOwners checks the age rules and shell attachment handling on real rows: stopped and reused shell owners release their conversations, a live shell keeps its two newest rows, and an unknown or unverifiable owner keeps everything.
func TestCleanupRetentionAndAttachmentOwners(t *testing.T) {
	testStore := setup(t)
	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"empty", "expired", "named", "recent", "deleted", "dead", "reuse", "live", "unknown", "unverifiable", "live-old", "live-previous"} {
		name := ""
		if id == "named" || id == "deleted" {
			name = id
		}
		seedConversation(t, testStore, id, "new", "", name, id != "empty" && id != "live-previous")
	}
	if _, err := testStore.DB.Exec(`UPDATE conversations SET last_active_at_ms=? WHERE id='recent'`, now()); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.DB.Exec(`UPDATE conversations SET deleted_at_ms=1 WHERE id='deleted'`); err != nil {
		t.Fatal(err)
	}
	attachRow := func(key, id string, boot any, pid, start any) {
		t.Helper()
		if _, err := testStore.DB.Exec(`INSERT INTO shell_attachments(shell_key,conversation_id,owner_boot_id,shell_pid,shell_start_us,attached_at_ms) VALUES (?,?,?,?,?,1)`, key, id, boot, pid, start); err != nil {
			t.Fatal(err)
		}
	}
	attachRow("dead", "dead", "prior-boot", owner.PID, owner.Start)
	attachRow("reuse", "reuse", owner.Boot, owner.PID, owner.Start+1)
	attachRow("unknown", "unknown", nil, nil, nil)
	attachRow("unverifiable", "unverifiable", owner.Boot, -1, 1)
	for _, id := range []string{"live-old", "live-previous", "live"} {
		attachRow("live", id, owner.Boot, owner.PID, owner.Start)
	}
	policy := Policy{InactiveHours: 30 * 24, DeletedHours: 7 * 24}
	dry, err := collectOnce(context.Background(), testStore, policy, true)
	if err != nil {
		t.Fatal(err)
	}
	if !exists(t, testStore, "expired") {
		t.Fatal("dry run purged data")
	}
	report, err := collectOnce(context.Background(), testStore, policy, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(dry.Conversations) != len(report.Conversations) {
		t.Fatal(dry, report)
	}
	if dry.Attachments != report.Attachments {
		t.Fatal("attachment report differs from snapshot", dry, report)
	}
	for _, id := range []string{"empty", "expired", "named", "deleted", "dead", "reuse", "live-old"} {
		if exists(t, testStore, id) {
			t.Errorf("eligible conversation kept: %s", id)
		}
	}
	for _, id := range []string{"recent", "live", "live-previous", "unknown", "unverifiable"} {
		if !exists(t, testStore, id) {
			t.Errorf("protected conversation purged: %s", id)
		}
	}
	var rows int
	if err := testStore.DB.QueryRow(`SELECT count(*) FROM shell_attachments WHERE shell_key='live'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Fatal("live shell did not retain two rows", rows)
	}
	for _, key := range []string{"unknown", "unverifiable"} {
		if err := testStore.DB.QueryRow(`SELECT count(*) FROM shell_attachments WHERE shell_key=?`, key).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != 1 {
			t.Fatal("unknown owner lost attachment", key)
		}
	}
}

// TestCleanupInheritedHistoryIsNonempty checks that a fork without local messages counts as used when it inherits a user message, so it expires by age instead of at once.
func TestCleanupInheritedHistoryIsNonempty(t *testing.T) {
	testStore := setup(t)
	seedConversation(t, testStore, "parent", "new", "", "parent", true)
	if _, err := testStore.DB.Exec(`INSERT INTO conversations(id,origin,parent_id,fork_event_id,created_at_ms,last_active_at_ms) VALUES ('child','fork','parent',(SELECT max(id) FROM events WHERE conversation_id='parent'),?,?)`, now(), now()); err != nil {
		t.Fatal(err)
	}
	seedConversation(t, testStore, "grandchild", "fork", "child", "", false)
	if _, err := testStore.DB.Exec(`UPDATE conversations SET last_active_at_ms=? WHERE id IN ('grandchild','parent')`, now()); err != nil {
		t.Fatal(err)
	}
	policy := Policy{InactiveHours: 30 * 24, DeletedHours: 7 * 24}
	for _, dry := range []bool{true, false} {
		report, err := collectOnce(context.Background(), testStore, policy, dry)
		if err != nil || len(report.Conversations) != 0 {
			t.Fatal(report, err)
		}
	}
	if _, err := testStore.DB.Exec(`UPDATE conversations SET last_active_at_ms=1 WHERE id IN ('child','grandchild')`); err != nil {
		t.Fatal(err)
	}
	report, err := collectOnce(context.Background(), testStore, policy, false)
	if err != nil || len(report.Conversations) != 2 || !exists(t, testStore, "parent") {
		t.Fatal(report, err)
	}
}

// TestCleanupForkAncestorsAndNestedGroups checks that a fork keeps its ancestors, that a subagent never goes without its root, and that all of them go in one pass once the fork expires.
func TestCleanupForkAncestorsAndNestedGroups(t *testing.T) {
	testStore := setup(t)
	ctx := context.Background()
	seedConversation(t, testStore, "parent", "new", "", "", true)
	seedConversation(t, testStore, "child", "subagent", "parent", "scoped-name", true)
	seedConversation(t, testStore, "grand", "fork", "child", "surviving-fork", false)
	seedConversation(t, testStore, "independent-parent", "new", "", "named-parent", true)
	seedConversation(t, testStore, "independent-child", "subagent", "independent-parent", "", true)
	// A completed subagent references its root operationally, even though neither is active anymore.
	if _, err := testStore.DB.Exec(`UPDATE runs SET role='subagent',root_run_id='parent-run' WHERE id='child-run'`); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.DB.Exec(`UPDATE conversations SET deleted_at_ms=1 WHERE id='parent'`); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.DB.Exec(`UPDATE conversations SET last_active_at_ms=? WHERE id IN ('grand','independent-parent')`, now()); err != nil {
		t.Fatal(err)
	}
	policy := Policy{InactiveHours: 30 * 24, DeletedHours: 7 * 24}
	if _, err := collectOnce(ctx, testStore, policy, false); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"parent", "child", "grand", "independent-child"} {
		if !exists(t, testStore, id) {
			t.Fatal("fork ancestor or nested child purged independently", id)
		}
	}
	if _, err := testStore.DB.Exec(`UPDATE conversations SET deleted_at_ms=1 WHERE id='grand'`); err != nil {
		t.Fatal(err)
	}
	report, err := collectOnce(ctx, testStore, policy, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Conversations) != 3 || exists(t, testStore, "parent") || exists(t, testStore, "child") || exists(t, testStore, "grand") {
		t.Fatal(report)
	}
	var invalid string
	if err = testStore.DB.QueryRow(`PRAGMA foreign_key_check`).Scan(&invalid); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
}

// TestCleanupKeepsActiveBudgetTreesAndLeases checks that an unfinished budget tree and a leased conversation survive, and that cleanup leaves even a stale lease for recovery to handle.
func TestCleanupKeepsActiveBudgetTreesAndLeases(t *testing.T) {
	testStore := setup(t)
	seedConversation(t, testStore, "active-root", "new", "", "", true)
	seedConversation(t, testStore, "active-child", "subagent", "active-root", "", true)
	if _, err := testStore.DB.Exec(`UPDATE runs SET finished_at_ms=NULL,status=NULL WHERE id='active-root-run'`); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.DB.Exec(`UPDATE runs SET role='subagent',root_run_id='active-root-run' WHERE id='active-child-run'`); err != nil {
		t.Fatal(err)
	}
	seedConversation(t, testStore, "leased", "new", "", "", true)
	if _, err := testStore.DB.Exec(`INSERT INTO leases(conversation_id,token,owner_boot_id,owner_pid,owner_start_us,acquired_at_ms) VALUES ('leased','stale-token','prior-boot',42,1,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := collectOnce(context.Background(), testStore, Policy{Automatic: true}, false); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"active-root", "active-child", "leased"} {
		if !exists(t, testStore, id) {
			t.Fatal("active tree or leased conversation removed", id)
		}
	}
	var token string
	if err := testStore.DB.QueryRow(`SELECT token FROM leases WHERE conversation_id='leased'`).Scan(&token); err != nil || token != "stale-token" {
		t.Fatal("cleanup deleted a stale lease", token, err)
	}
}

// TestAutomaticCleanupDefersLarge checks that an automatic pass removes an expired conversation of 2 MiB, leaves one above the size limit for an explicit pass and reports its size, and that the explicit pass then removes it.
func TestAutomaticCleanupDefersLarge(t *testing.T) {
	testStore := setup(t)
	grow := func(id string, events, eventBytes int) {
		seedConversation(t, testStore, id, "new", "", "", true)
		payload, _ := textutil.EncodeJSON(map[string]string{"text": strings.Repeat("x", eventBytes), "instruction": id})
		if _, err := testStore.DB.Exec(`DELETE FROM events WHERE conversation_id=? AND kind='run_finished'`, id); err != nil {
			t.Fatal(err)
		}
		for range events {
			if _, err := testStore.DB.Exec(`INSERT INTO events(key,conversation_id,run_id,kind,created_at_ms,payload_json) VALUES (lower(hex(randomblob(16))),?,?,'notice',1,?)`, id, id+"-run", string(payload)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := testStore.DB.Exec(`INSERT INTO events(key,conversation_id,run_id,kind,created_at_ms,payload_json) VALUES (lower(hex(randomblob(16))),?,?,'run_finished',1,'{}')`, id, id+"-run"); err != nil {
			t.Fatal(err)
		}
	}
	grow("large", 1, largeBytes+(1<<20))
	grow("medium", 1000, 2<<10)
	// Use an unbounded context here so parallel test I/O never flakes on wall-clock time; this test checks size deferral and explicit purge.
	report, err := collectOnce(context.Background(), testStore, Policy{Automatic: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	if report.Deferred != 1 || report.DeferredBytes <= largeBytes || !exists(t, testStore, "large") {
		t.Fatal("automatic cleanup attempted a large deletion", report)
	}
	if exists(t, testStore, "medium") {
		t.Fatal("automatic cleanup did not remove a conversation of 2 MiB")
	}
	if _, err = collectOnce(context.Background(), testStore, Policy{}, false); err != nil {
		t.Fatal(err)
	}
	if exists(t, testStore, "large") {
		t.Fatal("explicit cleanup did not purge deferred data")
	}
}

// TestAutomaticCleanupStopsWhenBudgetExpires verifies that an automatic pass with an already-expired context stops without purging conversations.
func TestAutomaticCleanupStopsWhenBudgetExpires(t *testing.T) {
	testStore := setup(t)
	seedConversation(t, testStore, "expired", "new", "", "", true)
	expired, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	if _, err := collectOnce(expired, testStore, Policy{Automatic: true}, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got error %v, want context.DeadlineExceeded", err)
	}
	if !exists(t, testStore, "expired") {
		t.Fatal("automatic cleanup removed a conversation after its context expired")
	}
}

// TestCleanupSnapshotIsNotPurgeAuthority checks that each change made after planning (a lease, a fork or an unfinished run) stops the removal that the snapshot planned.
func TestCleanupSnapshotIsNotPurgeAuthority(t *testing.T) {
	testStore := setup(t)
	seedConversation(t, testStore, "candidate", "new", "", "", true)
	ctx := context.Background()
	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"lease", "fork", "active"} {
		t.Run(change, func(t *testing.T) {
			if _, err := testStore.DB.Exec(`DELETE FROM leases WHERE conversation_id='candidate'`); err != nil {
				t.Fatal(err)
			}
			if _, err := testStore.DB.Exec(`UPDATE runs SET finished_at_ms=1 WHERE conversation_id='candidate'`); err != nil {
				t.Fatal(err)
			}
			if _, err := testStore.DB.Exec(`DELETE FROM conversations WHERE id='new-fork'`); err != nil {
				t.Fatal(err)
			}
			report, err := collectOnce(ctx, testStore, Policy{}, true)
			if err != nil || len(report.Conversations) == 0 {
				t.Fatal(report, err)
			}
			switch change {
			case "lease":
				if _, err := testStore.DB.Exec(`INSERT INTO leases(conversation_id,token,owner_boot_id,owner_pid,owner_start_us,acquired_at_ms) VALUES ('candidate','fresh',?,?,?,1)`, owner.Boot, owner.PID, owner.Start); err != nil {
					t.Fatal(err)
				}
			case "fork":
				seedConversation(t, testStore, "new-fork", "fork", "candidate", "protected", false)
			case "active":
				if _, err := testStore.DB.Exec(`UPDATE runs SET finished_at_ms=NULL,status=NULL WHERE conversation_id='candidate'`); err != nil {
					t.Fatal(err)
				}
			}
			maintenance, err := testStore.Maintenance(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = maintenance.Close() }()
			err = maintenance.Write(ctx, func(writer store.RetentionWriter) error {
				removed, _, err := removeGroup(ctx, writer, "candidate", Policy{}, now(), procinfo.Alive)
				if len(removed) != 0 {
					return fmt.Errorf("purged protected candidate: %v", removed)
				}
				return err
			})
			if err != nil || !exists(t, testStore, "candidate") {
				t.Fatal(err)
			}
		})
	}
	// An empty unnamed conversation expires after a minute, but a name given after planning makes it wait for the inactivity period like any other.
	t.Run("name", func(t *testing.T) {
		seedConversation(t, testStore, "empty", "new", "", "", false)
		if _, err := testStore.DB.Exec(`UPDATE conversations SET last_active_at_ms=? WHERE id='empty'`, now()-emptyGrace); err != nil {
			t.Fatal(err)
		}
		policy := Policy{InactiveHours: 30 * 24, DeletedHours: 7 * 24}
		report, err := collectOnce(ctx, testStore, policy, true)
		if err != nil || !slices.Contains(report.Conversations, "empty") {
			t.Fatal(report, err)
		}
		if _, err := testStore.DB.Exec(`UPDATE conversations SET name='now-named' WHERE id='empty'`); err != nil {
			t.Fatal(err)
		}
		maintenance, err := testStore.Maintenance(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = maintenance.Close() }()
		err = maintenance.Write(ctx, func(writer store.RetentionWriter) error {
			removed, _, err := removeGroup(ctx, writer, "empty", policy, now(), procinfo.Alive)
			if len(removed) != 0 {
				return fmt.Errorf("purged a conversation named after planning: %v", removed)
			}
			return err
		})
		if err != nil || !exists(t, testStore, "empty") {
			t.Fatal(err)
		}
	})
}

// TestReadAndRenameKeepAge checks that reading a conversation and renaming it leave its age unchanged, so only a new turn extends its life and a renamed conversation still expires.
func TestReadAndRenameKeepAge(t *testing.T) {
	testStore := setup(t)
	ctx := context.Background()
	seedConversation(t, testStore, "inactive", "new", "", "", true)
	if _, err := testStore.Select(ctx, procinfo.Route{}, store.Selection{Ref: "inactive"}, false); err != nil {
		t.Fatal(err)
	}
	if err := testStore.Name(ctx, "inactive", "renamed"); err != nil {
		t.Fatal(err)
	}
	var lastActive int64
	if err := testStore.DB.QueryRow(`SELECT last_active_at_ms FROM conversations WHERE id='inactive'`).Scan(&lastActive); err != nil || lastActive != 1 {
		t.Fatal("reading or renaming changed the age", lastActive, err)
	}
	report, err := collectOnce(ctx, testStore, Policy{InactiveHours: 30 * 24, DeletedHours: 7 * 24}, false)
	if err != nil || fmt.Sprint(report.Conversations) != "[inactive]" {
		t.Fatal("a read and renamed conversation did not expire", report, err)
	}
}

// seedLarge inserts an old conversation holding about one MiB of text, so removing it frees many pages.
func seedLarge(t *testing.T, testStore *store.Store) {
	t.Helper()
	seedConversation(t, testStore, "large", "new", "", "", true)
	payload, _ := textutil.EncodeJSON(map[string]string{"text": strings.Repeat("x", 1<<20), "instruction": "large"})
	// A finished run accepts no more events, so the run is reopened for the large event and finished again.
	for _, statement := range []string{`DELETE FROM events WHERE conversation_id='large' AND kind='run_finished'`, `INSERT INTO events(key,conversation_id,run_id,kind,created_at_ms,payload_json) VALUES (lower(hex(randomblob(16))),'large','large-run','notice',1,?)`, `INSERT INTO events(key,conversation_id,run_id,kind,created_at_ms,payload_json) VALUES (lower(hex(randomblob(16))),'large','large-run','run_finished',1,'{}')`} {
		arguments := []any{}
		if strings.Contains(statement, "?") {
			arguments = append(arguments, string(payload))
		}
		if _, err := testStore.DB.Exec(statement, arguments...); err != nil {
			t.Fatal(err)
		}
	}
}

// TestSizeReportsReclaimedSpace checks that a pass reports the database size before and after, and that vacuuming the whole free list makes the size after smaller once a large conversation is gone.
func TestSizeReportsReclaimedSpace(t *testing.T) {
	testStore := setup(t)
	seedLarge(t, testStore)
	dry, err := collectOnce(context.Background(), testStore, Policy{ReclaimAll: true}, true)
	if err != nil || dry.BytesBefore == 0 || dry.BytesBefore != dry.BytesAfter {
		t.Fatal("a dry run must report the current size twice", dry, err)
	}
	report, err := collectOnce(context.Background(), testStore, Policy{ReclaimAll: true}, false)
	if err != nil || report.BytesBefore != dry.BytesBefore || report.BytesAfter > report.BytesBefore-(1<<19) {
		t.Fatal("removed space was not returned", report, err)
	}
	if report.WALPending {
		t.Fatal("a pass without other readers left the write-ahead log in place")
	}
}

// TestReaderLeavesWALPending checks that a pass reports wal_pending while another connection holds a read snapshot, because the database file cannot shrink to the reported size until that reader ends.
func TestReaderLeavesWALPending(t *testing.T) {
	testStore := setup(t)
	seedLarge(t, testStore)
	ctx := context.Background()
	// The reader needs a connection of its own, because the store's main pool has a single connection that the pass also needs.
	reader, err := testStore.Maintenance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	// A read inside an open transaction holds its snapshot until the transaction ends, like another uio reading history.
	reading, release, readerDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		readerDone <- reader.Read(ctx, func(snapshot store.RetentionReader) error {
			_, err := snapshot.Conversations(ctx)
			close(reading)
			<-release
			return err
		})
	}()
	<-reading
	report, err := collectOnce(ctx, testStore, Policy{ReclaimAll: true}, false)
	close(release)
	if readError := <-readerDone; readError != nil {
		t.Fatal(readError)
	}
	if err != nil || !report.WALPending || !slices.Contains(report.Conversations, "large") {
		t.Fatal("a pass under a reader did not report the pending write-ahead log", report, err)
	}
	if report, err = collectOnce(ctx, testStore, Policy{}, false); err != nil || report.WALPending {
		t.Fatal("a pass after the reader ended left the write-ahead log in place", report, err)
	}
}
