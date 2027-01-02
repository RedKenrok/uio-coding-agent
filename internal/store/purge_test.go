package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// purgeLease takes the maintenance lease that delete --purge holds while it purges.
func purgeLease(t *testing.T, store *Store, id string) core.Run {
	t.Helper()
	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := store.Acquire(context.Background(), id, owner)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// TestPurgeGroupAndForkRefusal checks that a purge takes the root's subagents with it, refuses a root that a fork reads through and leaves the lease in place after a refusal, so the caller's release still owns it.
func TestPurgeGroupAndForkRefusal(t *testing.T) {
	store, _, _ := setup(t)
	ctx := context.Background()
	seedConversation(t, store, "root", "new", "", "", true)
	seedConversation(t, store, "child", "subagent", "root", "", true)
	seedConversation(t, store, "branch", "fork", "root", "branch", false)

	run := purgeLease(t, store, "root")
	_, err := store.Purge(ctx, run, 256)
	var forked *ForkedError
	if !errors.As(err, &forked) || len(forked.Forks) != 1 || forked.Forks[0].ID != "branch" {
		t.Fatal(err)
	}
	var leases int
	if err = store.DB.QueryRow(`SELECT count(*) FROM leases WHERE conversation_id='root' AND token=?`, run.Token).Scan(&leases); err != nil || leases != 1 {
		t.Fatal(leases, err)
	}
	if err = store.Release(ctx, run); err != nil {
		t.Fatal(err)
	}

	purged, err := store.Purge(ctx, purgeLease(t, store, "branch"), 256)
	if err != nil || purged.Parent.ID != "root" {
		t.Fatal(purged, err)
	}
	if _, err = store.Purge(ctx, purgeLease(t, store, "root"), 256); err != nil {
		t.Fatal(err)
	}
	var left int
	if err = store.DB.QueryRow(`SELECT count(*) FROM conversations WHERE id IN ('root','child','branch')`).Scan(&left); err != nil || left != 0 {
		t.Fatal(left, err)
	}
	var secure int
	if err = store.DB.QueryRow(`PRAGMA secure_delete`).Scan(&secure); err != nil || secure != 1 {
		t.Fatal("secure_delete is off, so freed content could survive on disk", secure, err)
	}
}

// BenchmarkPurgeManyCommands deletes a conversation of one run with 1,000 turns of five commands each, so it shows the lookups between events and tool calls.
func BenchmarkPurgeManyCommands(b *testing.B) {
	ctx := context.Background()
	for range b.N {
		b.StopTimer()
		store, conversation, run := setup(b)
		err := store.transaction(ctx, func(connection *sql.Conn) error {
			event := func(kind string, call any) (int64, error) {
				result, err := connection.ExecContext(ctx, `INSERT INTO events(key,conversation_id,run_id,kind,call_id,created_at_ms,payload_json) VALUES (lower(hex(randomblob(16))),?,?,?,?,0,'{}')`, conversation.ID, run.ID, kind, call)
				if err != nil {
					return 0, err
				}
				return result.LastInsertId()
			}
			for turn := range 1000 {
				assistant, err := event("assistant_turn", nil)
				if err != nil {
					return err
				}
				for ordinal := range 5 {
					call := fmt.Sprintf("bench-%d-%d", turn, ordinal)
					if _, err = connection.ExecContext(ctx, `INSERT INTO tool_calls(conversation_id,run_id,call_id,assistant_event_id,ordinal) VALUES (?,?,?,?,?)`, conversation.ID, run.ID, call, assistant, ordinal); err != nil {
						return err
					}
					for _, kind := range []string{"tool_started", "tool_result"} {
						if _, err = event(kind, call); err != nil {
							return err
						}
					}
				}
			}
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		if err := store.transaction(ctx, func(connection *sql.Conn) error {
			_, err := deleteGroup(ctx, connection, []string{conversation.ID})
			return err
		}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPurgeLargeHistory deletes a conversation with 10,000 events, each with the request segment that replays it. The automatic cleanup has a budget of about 100 ms, so one such conversation should fit in a pass.
func BenchmarkPurgeLargeHistory(b *testing.B) {
	for range b.N {
		b.StopTimer()
		store, conversation, run := setup(b)
		err := store.transaction(context.Background(), func(connection *sql.Conn) error {
			var epoch int64
			if err := connection.QueryRowContext(context.Background(), `SELECT max(id) FROM projection_epochs WHERE conversation_id=?`, conversation.ID).Scan(&epoch); err != nil {
				return err
			}
			for ordinal := range 10000 {
				result, err := connection.ExecContext(context.Background(), `INSERT INTO events(key,conversation_id,run_id,kind,created_at_ms,payload_json) VALUES (lower(hex(randomblob(16))),?,?,'notice',0,'{}')`, conversation.ID, run.ID)
				if err != nil {
					return err
				}
				event, err := result.LastInsertId()
				if err != nil {
					return err
				}
				// Ordinals above the existing segments keep the primary key unique.
				if _, err := connection.ExecContext(context.Background(), `INSERT INTO request_segments(epoch_id,ordinal,source_event_id,role,replay_json) VALUES (?,?,?,'notice','{}')`, epoch, 1000+ordinal, event); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		if err := store.transaction(context.Background(), func(connection *sql.Conn) error {
			_, err := deleteGroup(context.Background(), connection, []string{conversation.ID})
			return err
		}); err != nil {
			b.Fatal(err)
		}
	}
}
