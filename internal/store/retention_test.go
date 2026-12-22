package store

import (
	"context"
	"fmt"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// seedConversation inserts a conversation row, and with user a finished run holding one user message, so retention tests can build exact ancestry without running prompts.
func seedConversation(t *testing.T, store *Store, id, origin, parent, name string, user bool) {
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
	if _, err := store.DB.Exec(`INSERT INTO conversations(id,origin,parent_id,name,name_scope,prompt_hash,created_at_ms,last_active_at_ms) SELECT ?,?,?,?,?,hash,1,1 FROM prompts LIMIT 1`, id, origin, parentID, conversationName, scope); err != nil {
		t.Fatal(err)
	}
	if user {
		if _, err := store.DB.Exec(`INSERT INTO runs(id,conversation_id,role,owner_boot_id,owner_pid,owner_start_us,provider,model,finished_at_ms,status) VALUES (?,?,'primary','prior-boot',42,1,'fake','echo',1,'completed')`, id+"-run", id); err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"run_started", "user_message", "run_finished"} {
			if _, err := store.DB.Exec(`INSERT INTO events(key,conversation_id,run_id,kind,created_at_ms,payload_json) VALUES (lower(hex(randomblob(16))),?,?,?,1,'{"instruction":"seed","text":"seed","cwd":"/tmp"}')`, id, id+"-run", kind); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// candidate rereads a removal root under the maintenance connection's write lock.
func candidate(t *testing.T, store *Store, root string) RetentionCandidate {
	t.Helper()
	maintenance, err := store.Maintenance(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = maintenance.Close() }()
	var reread RetentionCandidate
	err = maintenance.Write(context.Background(), func(writer RetentionWriter) error {
		var found bool
		var err error
		reread, found, err = writer.Candidate(context.Background(), root)
		if err == nil && !found {
			err = fmt.Errorf("candidate %s not found", root)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return reread
}

// purgeAll removes conversations through the retention primitives and sweeps what they referenced, so other store tests can check that removal leaves no dangling rows.
func purgeAll(t *testing.T, store *Store, roots ...string) {
	t.Helper()
	ctx := context.Background()
	maintenance, err := store.Maintenance(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = maintenance.Close() }()
	err = maintenance.Write(ctx, func(writer RetentionWriter) error {
		for _, root := range roots {
			reread, found, err := writer.Candidate(ctx, root)
			if err != nil || !found {
				return fmt.Errorf("candidate %s: %w", root, err)
			}
			if _, err = writer.DeleteGroup(ctx, reread.Group); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = maintenance.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestRetentionCandidateReportsProtection checks that the recheck under the write lock sees each kind of protection that appears after planning, because that recheck is the only authority retention has to delete.
func TestRetentionCandidateReportsProtection(t *testing.T) {
	store, _, _ := setup(t)
	seedConversation(t, store, "candidate", "new", "", "", true)
	seedConversation(t, store, "child", "subagent", "candidate", "", true)
	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	if reread := candidate(t, store, "candidate"); reread.Protected || !reread.Conversation.HasUserMessage || len(reread.Group) != 2 || reread.Group[0] != "child" {
		t.Fatal(reread)
	}
	for _, change := range []string{"lease", "fork", "active"} {
		t.Run(change, func(t *testing.T) {
			var undo string
			switch change {
			case "lease":
				if _, err := store.DB.Exec(`INSERT INTO leases(conversation_id,token,owner_boot_id,owner_pid,owner_start_us,acquired_at_ms) VALUES ('candidate','fresh',?,?,?,1)`, owner.Boot, owner.PID, owner.Start); err != nil {
					t.Fatal(err)
				}
				undo = `DELETE FROM leases WHERE conversation_id='candidate'`
			case "fork":
				seedConversation(t, store, "new-fork", "fork", "candidate", "protected", false)
				undo = `DELETE FROM conversations WHERE id='new-fork'`
			case "active":
				if _, err := store.DB.Exec(`UPDATE runs SET finished_at_ms=NULL,status=NULL WHERE conversation_id='child'`); err != nil {
					t.Fatal(err)
				}
				undo = `UPDATE runs SET finished_at_ms=1,status='completed' WHERE conversation_id='child'`
			}
			if reread := candidate(t, store, "candidate"); !reread.Protected {
				t.Fatal("protection not reported", change, reread)
			}
			if _, err := store.DB.Exec(undo); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestRetentionSnapshotInheritsUserMessages checks that the snapshot and the recheck agree on which forks hold inherited user messages: a fork taken after its parent's first message, and a fork of that fork, inherit it; a fork taken before it does not.
func TestRetentionSnapshotInheritsUserMessages(t *testing.T) {
	store, _, _ := setup(t)
	// The parent's first run finishes without a user message, so a fork at its end inherits none.
	seedConversation(t, store, "parent", "new", "", "", false)
	if _, err := store.DB.Exec(`INSERT INTO runs(id,conversation_id,role,owner_boot_id,owner_pid,owner_start_us,provider,model,finished_at_ms,status) VALUES ('parent-first','parent','primary','prior-boot',42,1,'fake','echo',1,'completed'),('parent-run','parent','primary','prior-boot',42,1,'fake','echo',1,'completed')`); err != nil {
		t.Fatal(err)
	}
	for _, event := range [][2]string{{"parent-first", "run_started"}, {"parent-first", "run_finished"}, {"parent-run", "run_started"}, {"parent-run", "user_message"}, {"parent-run", "run_finished"}} {
		if _, err := store.DB.Exec(`INSERT INTO events(key,conversation_id,run_id,kind,created_at_ms,payload_json) VALUES (lower(hex(randomblob(16))),'parent',?,?,1,'{"instruction":"seed","text":"seed","cwd":"/tmp"}')`, event[0], event[1]); err != nil {
			t.Fatal(err)
		}
	}
	// The fork boundaries are fixed at insert, because the schema forbids changing them later.
	for _, fork := range []struct{ id, boundary string }{
		{"early", `SELECT id FROM events WHERE run_id='parent-first' AND kind='run_finished'`},
		{"late", `SELECT id FROM events WHERE run_id='parent-run' AND kind='run_finished'`},
	} {
		if _, err := store.DB.Exec(`INSERT INTO conversations(id,origin,parent_id,fork_event_id,prompt_hash,created_at_ms,last_active_at_ms) SELECT ?,'fork','parent',(`+fork.boundary+`),hash,1,1 FROM prompts LIMIT 1`, fork.id); err != nil {
			t.Fatal(err)
		}
	}
	seedConversation(t, store, "grandchild", "fork", "late", "", false)
	maintenance, err := store.Maintenance(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = maintenance.Close() }()
	snapshot := map[string]bool{}
	err = maintenance.Read(context.Background(), func(reader RetentionReader) error {
		conversations, err := reader.Conversations(context.Background())
		for _, conversation := range conversations {
			snapshot[conversation.ID] = conversation.HasUserMessage
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"parent": true, "early": false, "late": true, "grandchild": true}
	for id, expected := range want {
		if snapshot[id] != expected {
			t.Errorf("snapshot: %s has user message %v, want %v", id, snapshot[id], expected)
		}
		if reread := candidate(t, store, id); reread.Conversation.HasUserMessage != expected {
			t.Errorf("recheck: %s has user message %v, want %v", id, reread.Conversation.HasUserMessage, expected)
		}
	}
}
