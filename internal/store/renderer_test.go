package store

import (
	"context"
	"database/sql"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// TestRendererVersionIsBound checks that every stored renderer version comes from rendererVersion. A literal in SQL would make every admission rebuild the epoch the previous admission created once the renderer changes.
func TestRendererVersionIsBound(t *testing.T) {
	previous := rendererVersion
	rendererVersion = previous + 1
	t.Cleanup(func() { rendererVersion = previous })
	t.Run("admission and reset", TestDeterministicReset)
	t.Run("compaction", TestCompactEpochStartsAtTheMarker)
	t.Run("compacted rebuild and forks", TestRebuildAndForksRespectTheMarker)

	store, conversation, run := setup(t)
	ctx := context.Background()
	route := procinfo.Route{Key: "test"}
	run, err := store.ResetProjection(ctx, run, core.RebuildRejectedReasoning)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Finish(ctx, run, finish(core.StatusCompleted, "", false, true)); err != nil {
		t.Fatal(err)
	}
	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	run, _, err = store.Acquire(ctx, conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := store.Fork(ctx, run, route, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Release(ctx, run); err != nil {
		t.Fatal(err)
	}
	child, _, err := store.Acquire(ctx, fork.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	child, err = store.Admit(ctx, chat(child), owner, Message{Cwd: run.WorkDir, Instruction: "child", Text: "child"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Projection(ctx, child); err != nil {
		t.Fatal(err)
	}
	var epochs, stale int
	if err = store.DB.QueryRow(`SELECT count(*), count(*) FILTER (WHERE renderer_version<>?) FROM projection_epochs`, rendererVersion).Scan(&epochs, &stale); err != nil {
		t.Fatal(err)
	}
	if epochs < 3 || stale != 0 {
		t.Fatalf("%d of %d epochs did not record renderer %d", stale, epochs, rendererVersion)
	}
}

// requireRebuiltForRenderer checks that the run's epoch was rebuilt from history for the current renderer version: it records that version and the renderer cause, and every segment a request sends from it is its own, none inherited from an epoch rendered differently.
func requireRebuiltForRenderer(t *testing.T, store *Store, run core.Run) {
	t.Helper()
	var renderer, own int
	var inherited bool
	var cause sql.NullString
	if err := store.DB.QueryRow(`SELECT p.renderer_version,p.inherit_epoch_id IS NOT NULL,json_extract(e.payload_json,'$.cause'),(SELECT count(*) FROM request_segments WHERE epoch_id=p.id) FROM projection_epochs p LEFT JOIN events e ON e.id=p.reset_event_id WHERE p.id=?`, run.Epoch).Scan(&renderer, &inherited, &cause, &own); err != nil {
		t.Fatal(err)
	}
	if renderer != rendererVersion || inherited || cause.String != core.RebuildRenderer {
		t.Fatalf("epoch %d: renderer %d, inherited %v, cause %q", run.Epoch, renderer, inherited, cause.String)
	}
	segments, err := store.Projection(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	if len(segments) == 0 || len(segments) != own {
		t.Fatalf("request has %d segments, epoch %d stores %d", len(segments), run.Epoch, own)
	}
}

// TestCompactionAdmissionRebuildsOlderRenderer checks that an explicit compaction, which admits through its own path, rebuilds a conversation rendered by another version too, or the summary request would send the older bytes.
func TestCompactionAdmissionRebuildsOlderRenderer(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	if err := store.Finish(ctx, run, finish(core.StatusCompleted, "", false, true)); err != nil {
		t.Fatal(err)
	}
	previous := rendererVersion
	rendererVersion = previous + 1
	t.Cleanup(func() { rendererVersion = previous })
	owner, _ := procinfo.Self()
	admitted, _, err := store.Acquire(ctx, conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	if admitted, err = store.AdmitCompaction(ctx, chat(admitted), owner); err != nil {
		t.Fatal(err)
	}
	requireRebuiltForRenderer(t, store, admitted)
}

// TestRendererMismatchRebuilds checks that a conversation rendered by another renderer version continues: its next admission rebuilds the epoch from history, and the cache miss of the first rebuilt request names the renderer as its cause.
func TestRendererMismatchRebuilds(t *testing.T) {
	store, _, run := setup(t)
	cacheTurn(t, store, run, 2000, 0)
	previous := rendererVersion
	rendererVersion = previous + 1
	t.Cleanup(func() { rendererVersion = previous })

	stale := run.Epoch
	run = next(t, store, run, true, "")
	if run.Epoch == stale {
		t.Fatal("admission extended an epoch rendered by another version")
	}
	requireRebuiltForRenderer(t, store, run)
	reason, cause := cacheTurn(t, store, run, 3000, 0)
	want(t, reason, cause, core.MissRebuilt, core.RebuildRenderer)

	rebuilt := run.Epoch
	if run = next(t, store, run, true, ""); run.Epoch != rebuilt {
		t.Fatal("a rebuilt epoch was rebuilt again")
	}
}

// TestForkOfOlderRendererRebuildsOnAdmission checks that a fork of a parent rendered by another version inherits the parent's epoch unchanged, so it can still read the parent's bytes, and that its own first admission rebuilds.
func TestForkOfOlderRendererRebuildsOnAdmission(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	if err := store.Finish(ctx, run, finish(core.StatusCompleted, "", false, true)); err != nil {
		t.Fatal(err)
	}
	previous := rendererVersion
	rendererVersion = previous + 1
	t.Cleanup(func() { rendererVersion = previous })

	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	run, _, err = store.Acquire(ctx, conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := store.Fork(ctx, run, procinfo.Route{Key: "test"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Release(ctx, run); err != nil {
		t.Fatal(err)
	}
	var inherited int
	if err = store.DB.QueryRow(`SELECT renderer_version FROM projection_epochs WHERE conversation_id=? AND inherit_epoch_id IS NOT NULL`, fork.ID).Scan(&inherited); err != nil {
		t.Fatal(err)
	}
	if inherited != previous {
		t.Fatalf("fork recorded renderer %d, want the parent's %d", inherited, previous)
	}
	child, _, err := store.Acquire(ctx, fork.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	child, err = store.Admit(ctx, chat(child), owner, Message{Cwd: run.WorkDir, Instruction: "child", Text: "child"}, true)
	if err != nil {
		t.Fatal(err)
	}
	requireRebuiltForRenderer(t, store, child)
}
