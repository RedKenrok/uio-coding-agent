package store

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// openEmpty opens a store in a private directory without any conversation.
func openEmpty(t *testing.T) *Store {
	t.Helper()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := Open(context.Background(), directory, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// TestConversationsOfTheSameMillisecondHaveDistinctShortIDs protects identifiers that are created on several machines and merged later: an ID is random rather than derived from the clock, so two conversations started in the same millisecond still get different short IDs.
func TestConversationsOfTheSameMillisecondHaveDistinctShortIDs(t *testing.T) {
	store := openEmpty(t)
	ctx := context.Background()
	clock := now
	now = func() int64 { return 1_800_000_000_000 }
	t.Cleanup(func() { now = clock })
	var ids, short []string
	for _, key := range []string{"first shell", "second shell"} {
		conversation, err := store.Select(ctx, procinfo.Route{Key: key}, Selection{}, true)
		if err != nil {
			t.Fatal(err)
		}
		prefix, err := store.ShortConversationID(ctx, conversation.ID)
		if err != nil {
			t.Fatal(err)
		}
		ids, short = append(ids, conversation.ID), append(short, prefix)
	}
	if ids[0] == ids[1] || short[0] == short[1] || len(short[0]) < ShortIDLength {
		t.Fatal("conversations of the same millisecond share an ID", ids, short)
	}
}

// copyConversation copies every row the history of a conversation reads into another database, with each event numbered offset higher, as an import into a database that already holds other events would number them.
func copyConversation(t *testing.T, source, target *Store, offset int64) {
	t.Helper()
	for _, table := range []string{"prompts", "settings_snapshots", "conversations", "runs", "events"} {
		rows, err := source.DB.Query(`SELECT * FROM ` + table + ` ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		var records [][]any
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for index := range values {
				pointers[index] = &values[index]
			}
			if err = rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			if table == "events" {
				values[0] = values[0].(int64) + offset
			}
			records = append(records, values)
		}
		if err = rows.Close(); err != nil {
			t.Fatal(err)
		}
		statement := fmt.Sprintf(`INSERT INTO %s(%s) VALUES (%s)`, table, strings.Join(columns, ","), strings.TrimSuffix(strings.Repeat("?,", len(columns)), ","))
		for _, values := range records {
			if _, err = target.DB.Exec(statement, values...); err != nil {
				t.Fatal(table, err)
			}
		}
	}
}

// TestCopiedConversationReplaysUnchanged protects conversations moved between machines: payloads point at other events by key, so a copy whose events have other local numbers replays the same history. The history holds a readable compaction that keeps events from before it verbatim, and a later encrypted one whose checkpoint the provider rejected, so the replay depends on both the tail_from and the checkpoint_event references.
func TestCopiedConversationReplaysUnchanged(t *testing.T) {
	ctx := context.Background()
	source := openEmpty(t)
	conversation, err := source.Select(ctx, procinfo.Route{Key: "test"}, Selection{}, true)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := source.Acquire(ctx, conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	// Only the Responses and Messages renderers replay a checkpoint.
	admission := core.Admission{Run: run, Model: "openai/gpt-6-sol"}
	admission.Protocol, admission.ToolsDeclared = core.ProtocolResponses, true
	if run, err = source.Admit(ctx, admission, owner, Message{Cwd: t.TempDir(), Instruction: "hello", Text: "hello"}, true); err != nil {
		t.Fatal(err)
	}
	var message string
	if err = source.DB.QueryRow(`SELECT key FROM events WHERE kind='user_message'`).Scan(&message); err != nil {
		t.Fatal(err)
	}
	for _, compacted := range []Compacted{
		{Text: "readable start", Document: json.RawMessage(`{}`), TailFrom: message},
		{Document: json.RawMessage(`{}`), Checkpoint: json.RawMessage(`[{"type":"compaction","encrypted_content":"opaque"}]`)},
	} {
		compactionHistory, err := source.CompactionHistory(ctx, run, false)
		if err != nil {
			t.Fatal(err)
		}
		run.Intent = core.IntentCompaction
		if run.RequestID, _, err = source.BeginRequestAttempt(ctx, run, 1); err != nil {
			t.Fatal(err)
		}
		if run, _, err = source.CompactEpoch(ctx, run, compacted, compactionHistory.Boundary, core.Turn{Usage: core.Usage{Input: 100, Output: 10}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = source.ResetProjection(ctx, run, core.RebuildRejectedCheckpoint); err != nil {
		t.Fatal(err)
	}
	original, err := history(ctx, source.DB, conversation.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(original) < 2 || !strings.Contains(string(original[0].Payload), "readable start") || original[1].Kind != core.EventUserMessage {
		t.Fatal("the rejected checkpoint must give way to the readable compaction and its kept events", original)
	}
	target := openEmpty(t)
	copyConversation(t, source, target, 1000)
	copied, err := history(ctx, target.DB, conversation.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	type replayed struct {
		Key     string
		Kind    core.EventKind
		Payload string
	}
	shape := func(events []core.Event) []replayed {
		var shaped []replayed
		for _, event := range events {
			shaped = append(shaped, replayed{event.Key, event.Kind, string(event.Payload)})
		}
		return shaped
	}
	if !reflect.DeepEqual(shape(original), shape(copied)) || original[0].ID == copied[0].ID {
		t.Fatal("the copy replays another history", shape(original), shape(copied))
	}
}
