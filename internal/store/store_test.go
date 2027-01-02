package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/buildinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// setup opens a store in a private directory and admits a first message with tool access, returning the store, its conversation and the admitted run. An optional first argument caps the run's steps.
func setup(t testing.TB, maxSteps ...int) (*Store, Conversation, core.Run) {
	t.Helper()
	return setupAccess(t, true, maxSteps...)
}

// setupAccess admits a first message with the given tool access.
func setupAccess(t testing.TB, tools bool, maxSteps ...int) (*Store, Conversation, core.Run) {
	t.Helper()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	store, err := Open(context.Background(), directory, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // The operation's result is already determined; closing this handle is cleanup only.
		_ = store.Close()
	})
	conversation, err := store.Select(context.Background(), procinfo.Route{Key: "test"}, Selection{}, true)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := store.Acquire(context.Background(), conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	admission := chat(run)
	if len(maxSteps) > 0 {
		admission.MaxSteps = maxSteps[0]
	}
	run, err = store.Admit(context.Background(), admission, owner, Message{Cwd: directory, Instruction: "hello", Text: "hello"}, tools)
	if err != nil {
		t.Fatal(err)
	}
	return store, conversation, run
}

// turn builds a completed assistant turn that declares one bash call per provider ID.
func turn(ids ...string) core.Turn {
	var calls []core.Call
	for _, id := range ids {
		calls = append(calls, core.Call{ProviderID: id, Name: "bash", Arguments: json.RawMessage(`{"commands":["pwd"],"timeout_seconds":null}`)})
	}
	return chatTurn("test", calls)
}

// chatTurn builds a completed openai-chat turn with the shape the fake provider records.
func chatTurn(text string, calls []core.Call) core.Turn {
	message := map[string]any{"role": "assistant", "content": text}
	if len(calls) > 0 {
		var wire []any
		for _, call := range calls {
			wire = append(wire, map[string]any{"id": call.ProviderID, "type": "function", "function": map[string]string{"name": call.Name, "arguments": string(call.Arguments)}})
		}
		message["tool_calls"] = wire
	}
	replay, _ := textutil.EncodeJSON([]any{message})
	raw, _ := textutil.EncodeJSON(map[string]any{"replay": json.RawMessage(replay)})
	return core.Turn{Protocol: core.ProtocolChat, Text: text, Calls: calls, Raw: raw, Replay: replay}
}

// chat admits run with the scripted chat model and declared tools, the settings most tests need; a test that needs other admission settings changes the returned value.
func chat(run core.Run) core.Admission {
	admission := core.Admission{Run: run, Model: "fake/echo"}
	admission.Protocol = core.ProtocolChat
	admission.ToolsDeclared = true
	return admission
}

// TestLeaseAndToolIntegrity protects the lease and declaration rules: a superseded writer, duplicate provider call IDs, mismatched declarations and results for undeclared or foreign calls are all refused, and no declared call is left without a result after the run finishes.
func TestLeaseAndToolIntegrity(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	owner, _ := procinfo.Self()
	_, _, err := store.Acquire(ctx, conversation.ID, owner)
	var busy *BusyError
	if !errors.As(err, &busy) {
		t.Fatal(err)
	}
	bad := run
	bad.Token = "old"
	if _, err = store.Assistant(ctx, bad, turn()); err == nil {
		t.Fatal("superseded writer")
	}
	if err = store.Release(ctx, bad); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := store.DB.QueryRow(`SELECT count(*) FROM leases`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatal("wrong token released lease")
	}
	if _, err = store.Assistant(ctx, run, turn("same", "same")); err == nil {
		t.Fatal("duplicate provider IDs")
	}
	malformed := turn("one")
	malformed.Calls[0].Arguments = json.RawMessage(`{"command":"different"}`)
	if _, err = store.Assistant(ctx, run, malformed); err == nil {
		t.Fatal("mismatched declaration")
	}
	first, err := store.Assistant(ctx, run, turn("same"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.Assistant(ctx, run, turn("same"))
	if err != nil {
		t.Fatal(err)
	}
	if first.Calls[0].ID == second.Calls[0].ID {
		t.Fatal("local call reused")
	}
	if err = store.ToolResult(ctx, run, core.Call{ID: "undeclared"}, core.Result{Status: "completed"}); err == nil {
		t.Fatal("undeclared result")
	}
	if err = store.ToolResult(ctx, run, first.Calls[0], core.Result{Status: "completed", Output: "kept"}); err != nil {
		t.Fatal(err)
	}
	if err = store.ToolResult(ctx, run, first.Calls[0], core.Result{Status: "completed"}); err == nil {
		t.Fatal("duplicate result")
	}
	other := run
	other.ID = "wrong-run"
	if err = store.ToolResult(ctx, other, second.Calls[0], core.Result{}); err == nil {
		t.Fatal("cross-run result")
	}
	if err = store.Finish(ctx, run, finish("cancelled", "interrupted", false, true)); err != nil {
		t.Fatal(err)
	}
	if _, err = store.Assistant(ctx, run, turn("after")); err == nil {
		t.Fatal("declaration after finish")
	}
	var pending int
	if err := store.DB.QueryRow(`SELECT count(*) FROM tool_calls t WHERE NOT EXISTS(SELECT 1 FROM events e WHERE e.run_id=t.run_id AND e.call_id=t.call_id AND e.kind='tool_result')`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatal("pending calls", pending)
	}
}

// TestImmutableGraph protects stored history with database triggers: prompts, events, segments and attachments cannot be rewritten, and fork boundaries must name a run_finished event of the immediate parent without creating cycles.
func TestImmutableGraph(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	if err := store.Finish(ctx, run, finish("completed", "", false, true)); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{`UPDATE prompts SET system_text='changed'`, `UPDATE events SET payload_json='{}'`, `UPDATE conversations SET work_dir='/elsewhere'`, `UPDATE conversations SET parent_id=id`, `UPDATE projection_epochs SET renderer_version=2`, `UPDATE request_segments SET replay_json='{}'`, `UPDATE shell_attachments SET shell_key='other'`} {
		if _, err := store.DB.Exec(statement); err == nil {
			t.Fatal("accepted", statement)
		}
	}
	var hash string
	if err := store.DB.QueryRow(`SELECT prompt_hash FROM conversations WHERE id=?`, conversation.ID).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	var boundary, user int64
	if err := store.DB.QueryRow(`SELECT id FROM events WHERE kind='run_finished'`).Scan(&boundary); err != nil {
		t.Fatal(err)
	}
	if err := store.DB.QueryRow(`SELECT id FROM events WHERE kind='user_message'`).Scan(&user); err != nil {
		t.Fatal(err)
	}
	insert := func(id, parent string, forkEvent any) error {
		_, err := store.DB.Exec(`INSERT INTO conversations(id,origin,parent_id,fork_event_id,prompt_hash,work_dir,created_at_ms,last_active_at_ms) VALUES (?,'fork',?,?,?,?,1,1)`, id, parent, forkEvent, hash, conversation.WorkDir)
		return err
	}
	if err := insert("branch", conversation.ID, boundary); err != nil {
		t.Fatal(err)
	}
	if err := insert("non-boundary", conversation.ID, user); err == nil {
		t.Fatal("non-boundary fork")
	}
	if err := insert("wrong-parent", "branch", boundary); err == nil {
		t.Fatal("wrong-parent boundary")
	}
	if err := insert("self", "self", nil); err == nil {
		t.Fatal("self cycle")
	}
	if _, err := store.DB.Exec(`UPDATE conversations SET parent_id='branch' WHERE id=?`, conversation.ID); err == nil {
		t.Fatal("parent cycle")
	}
	events, err := store.events(ctx, "branch")
	if err != nil || len(events) != 3 {
		t.Fatal(len(events), err)
	}
	if err := insert("empty-branch", conversation.ID, nil); err != nil {
		t.Fatal(err)
	}
	events, err = store.events(ctx, "empty-branch")
	if err != nil || len(events) != 0 {
		t.Fatal(len(events), err)
	}
}

// TestUnverifiableLease protects live work: a lease whose owner cannot be verified is never taken over.
func TestUnverifiableLease(t *testing.T) {
	store, conversation, run := setup(t)
	if _, err := store.DB.Exec(`UPDATE leases SET owner_pid=-1 WHERE conversation_id=?`, conversation.ID); err != nil {
		t.Fatal(err)
	}
	owner, _ := procinfo.Self()
	if _, _, err := store.Acquire(context.Background(), conversation.ID, owner); err == nil {
		t.Fatal("unverifiable lease acquired")
	}
	var token string
	if err := store.DB.QueryRow(`SELECT token FROM leases`).Scan(&token); err != nil {
		t.Fatal(err)
	}
	if token != run.Token {
		t.Fatal("lease was replaced")
	}
}

// TestInitAndPermissions checks the connection settings a fresh database has, and that Open refuses a newer schema, loose directory permissions and a symbolic link to the data directory.
func TestInitAndPermissions(t *testing.T) {
	directory, _ := filepath.EvalSymlinks(t.TempDir())
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store, err := Open(ctx, directory, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = store.Close() }()
	for _, pragma := range []struct {
		sql  string
		want any
	}{{"PRAGMA user_version", buildinfo.Schema}, {"PRAGMA auto_vacuum", 2}, {"PRAGMA page_size", pageSize}, {"PRAGMA journal_mode", "wal"}, {"PRAGMA foreign_keys", 1}, {"PRAGMA synchronous", 2}} {
		var got any
		if err = store.DB.QueryRow(pragma.sql).Scan(&got); err != nil {
			t.Fatal(err)
		}
		switch want := pragma.want.(type) {
		case int:
			if got != int64(want) {
				t.Fatal(pragma.sql, got)
			}
		case string:
			if got != want {
				t.Fatal(pragma.sql, got)
			}
		}
	}
	for _, name := range []string{"uio.db", "uio.db-wal", "uio.db-shm"} {
		info, err := os.Stat(filepath.Join(directory, name))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal(name, info, err)
		}
	}
	// A newer database that an older uio would misread names that in min_reader.
	if _, err := store.DB.Exec(`PRAGMA user_version=99`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.Exec(`UPDATE meta SET value='99' WHERE key='min_reader'`); err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	_ = store.Close()
	if database, err := Open(ctx, directory, testOptions()); err == nil {
		// The operation's result is already determined; closing this handle is cleanup only.
		_ = database.Close()
		t.Fatal("newer schema accepted")
	}
	if err := os.Chmod(directory, 0755); err != nil {
		t.Fatal(err)
	}
	if database, err := Open(ctx, directory, testOptions()); err == nil {
		// The operation's result is already determined; closing this handle is cleanup only.
		_ = database.Close()
		t.Fatal("unsafe permissions accepted")
	} else if !strings.Contains(err.Error(), "chmod 700 "+directory) {
		t.Fatalf("permission error must name the chmod remedy: %v", err)
	}
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	unsafeParent := t.TempDir()
	if err := os.Chmod(unsafeParent, 0770); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(unsafeParent, "link")
	if err := os.Symlink(directory, link); err != nil {
		t.Fatal(err)
	}
	if database, err := Open(ctx, link, testOptions()); err == nil {
		// The operation's result is already determined; closing this handle is cleanup only.
		_ = database.Close()
		t.Fatal("unsafe symlink in group-writable directory accepted")
	}
}

// BenchmarkOpenWarm measures opening an initialized database, the fixed cost every invocation pays at startup.
func BenchmarkOpenWarm(b *testing.B) {
	directory, _ := filepath.EvalSymlinks(b.TempDir())
	if err := os.Chmod(directory, 0700); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	store, err := Open(ctx, directory, testOptions())
	if err != nil {
		b.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	_ = store.Close()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		store, err := Open(ctx, directory, testOptions())
		if err != nil {
			b.Fatal(err)
		}
		// The operation's result is already determined; closing this handle is cleanup only.
		_ = store.Close()
	}
}

// TestToolTextRepairAndStartedRecovery protects stored tool output: invalid UTF-8 and terminal escape sequences are cleaned before storage, and a tool process with invalid identity metadata is refused.
func TestToolTextRepairAndStartedRecovery(t *testing.T) {
	store, _, run := setup(t)
	ctx := context.Background()
	turn, err := store.Assistant(ctx, run, turn("wire"))
	if err != nil {
		t.Fatal(err)
	}
	call := turn.Calls[0]
	if err = store.StartTool(ctx, run, core.Command{Call: call, Count: 1, Text: "pwd"}, core.Process{ProcessIdentity: core.ProcessIdentity{Boot: "bad", Start: 1}}); err == nil {
		t.Fatal("invalid process metadata")
	}
	if err = store.ToolResult(ctx, run, call, core.Result{Status: "completed", Output: "\xff\x1b[31mred\x1b[0m"}); err != nil {
		t.Fatal(err)
	}
	events, err := store.events(ctx, run.Conversation)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Result core.Result `json:"result"`
	}
	if err := json.Unmarshal(events[len(events)-1].Payload, &result); err != nil {
		t.Fatal(err)
	}
	if result.Result.Output != "" || result.Result.ModelOutput != "\ufffdred" {
		t.Fatal(result)
	}
}

// TestDeterministicReset protects prompt cache reuse: when an epoch is rebuilt, here after the provider rejected replayed reasoning, it renders the earlier segments byte for byte the same, including an interrupted response's notice, even when tool access was revoked. The conversation has no reasoning to drop, so the rebuilt epoch must equal the one it replaces.
func TestDeterministicReset(t *testing.T) {
	store, _, run := setup(t)
	ctx := context.Background()
	cancel(t, store, run)
	run = admitAfter(t, store, run, core.ProtocolResponses, true)
	if err := store.Partial(ctx, run, "partial <text>&"); err != nil {
		t.Fatal(err)
	}
	if err := store.Finish(ctx, run, finish("failed", "interrupted", true, true)); err != nil {
		t.Fatal(err)
	}
	next := admitAfter(t, store, run, core.ProtocolResponses, false)
	original, err := store.Projection(ctx, next)
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, err := store.ResetProjection(ctx, next, core.RebuildRejectedReasoning)
	if err != nil {
		t.Fatal(err)
	}
	if rebuilt.Epoch == next.Epoch {
		t.Fatal("the epoch was not rebuilt")
	}
	reset, err := store.Projection(ctx, rebuilt)
	if err != nil {
		t.Fatal(err)
	}
	var before, after []string
	// Revoked access keeps the declared tools, so the rebuilt epoch repeats every segment.
	for _, segment := range original {
		before = append(before, string(segment.JSON))
	}
	for _, segment := range reset {
		after = append(after, string(segment.JSON))
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatal(before, after)
	}
}

// TestUnknownEventKindRefusesRebuild protects history written by a newer uio: a kind this build does not know stops the rebuild with an error that asks for a newer uio, instead of dropping text the model read.
func TestUnknownEventKindRefusesRebuild(t *testing.T) {
	store, conversation, run := setup(t)
	if _, err := store.DB.Exec(`INSERT INTO events(key,conversation_id,run_id,kind,created_at_ms,payload_json) VALUES (lower(hex(randomblob(16))),?,?,'future_kind',0,'{}')`, conversation.ID, run.ID); err != nil {
		t.Fatal(err)
	}
	_, err := store.ResetProjection(context.Background(), run, core.RebuildRejectedReasoning)
	var unknown *core.UnknownEventError
	if !errors.As(err, &unknown) || unknown.Kind != "future_kind" || !strings.Contains(err.Error(), "newer uio") {
		t.Fatal(err)
	}
}

// TestRawDeclarationMismatch protects replay: a turn whose raw record disagrees with its declared calls is refused.
func TestRawDeclarationMismatch(t *testing.T) {
	store, _, run := setup(t)
	mismatch := turn("wire")
	other := turn("different")
	mismatch.Raw = other.Raw
	if _, err := store.Assistant(context.Background(), run, mismatch); err == nil {
		t.Fatal("raw declaration mismatch accepted")
	}
}

// testOptions builds the store options the tests share. The prompt package owns the real contract and imports the store, so store tests freeze an equivalent fixed one. They inspect the real host processes.
func testOptions() Options {
	return Options{Processes: procinfo.System{}, Prompt: Prompt{
		System: "Follow the harness instructions in the supplied context.",
		Tools:  `[{"name":"bash","description":"Run Bash.","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"],"additionalProperties":false}}]`,
	}}
}

// finish builds the outcome the loop records. The recovery package owns the real result for unrecorded tool calls and imports the store, so tests use an equivalent fixed one.
func finish(status core.RunStatus, reason string, recovered, release bool) core.Outcome {
	var cause core.Cause
	if status != core.StatusCompleted {
		cause = core.CauseInterrupted
	}
	return core.Outcome{Status: status, Cause: cause, Message: reason, Recovered: recovered, Release: release, Interrupted: func(started bool) core.Result {
		if started {
			return core.Result{Status: core.ToolUnknown, Output: "Interrupted"}
		}
		return core.Result{Status: core.ToolNotRun, Output: "Interrupted"}
	}}
}

// TestPromptLeaseRejectsDeletedConversation checks that a prompt cannot lease a deleted or missing conversation, while restore can still lease the tombstone it brings back.
func TestPromptLeaseRejectsDeletedConversation(t *testing.T) {
	store, _, _ := setup(t)
	seedConversation(t, store, "candidate", "new", "", "", true)
	if _, err := store.DB.Exec(`UPDATE conversations SET deleted_at_ms=1 WHERE id='candidate'`); err != nil {
		t.Fatal(err)
	}
	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"candidate", "purged"} {
		if _, _, err = store.AcquireLive(context.Background(), id, owner); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("prompt leased missing/live-deleted conversation", id, err)
		}
	}
	run, _, err := store.Acquire(context.Background(), "candidate", owner)
	if err != nil {
		t.Fatal("restore could not lease tombstone", err)
	}
	if err = store.Release(context.Background(), run); err != nil {
		t.Fatal(err)
	}
}
