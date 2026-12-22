package store

import (
	"context"
	"fmt"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// epochsWithSegments counts the epochs of a conversation that still store segments of their own.
func epochsWithSegments(t *testing.T, store *Store, conversation string) int {
	t.Helper()
	var count int
	if err := store.DB.QueryRow(`SELECT count(DISTINCT s.epoch_id) FROM request_segments s JOIN projection_epochs e ON e.id=s.epoch_id WHERE e.conversation_id=?`, conversation).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// TestSupersededEpochsLoseTheirSegments protects the size of a conversation that switches models or endpoints: each switch renders the history again, and only the latest epoch keeps its segments, in the database and in the projection cache. An epoch that a fork inherits keeps them, because the fork's requests start with them.
func TestSupersededEpochsLoseTheirSegments(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	for switches := range 10 {
		run = next(t, store, run, true, fmt.Sprintf("endpoint %d", switches))
		if _, err := store.Projection(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	if count := epochsWithSegments(t, store, conversation.ID); count != 1 {
		t.Fatalf("%d epochs keep segments after ten switches, want 1", count)
	}
	if len(store.projections) != 1 {
		t.Fatalf("the projection cache holds %d epochs, want 1", len(store.projections))
	}

	if err := store.Finish(ctx, run, finish(core.StatusCompleted, "", false, true)); err != nil {
		t.Fatal(err)
	}
	owner, _ := procinfo.Self()
	parent, _, err := store.Acquire(ctx, conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := store.Fork(ctx, parent, procinfo.Route{Key: "test"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	admission := chat(parent)
	admission.ReplayFingerprint = "after the fork"
	if parent, err = store.Admit(ctx, admission, owner, Message{Instruction: "next", Text: "next", Cwd: run.WorkDir}, true); err != nil {
		t.Fatal(err)
	}
	if count := epochsWithSegments(t, store, conversation.ID); count != 2 {
		t.Fatalf("%d epochs keep segments with a fork, want 2", count)
	}
	if err = store.Release(ctx, parent); err != nil {
		t.Fatal(err)
	}
	child, _, err := store.Acquire(ctx, fork.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	if child, err = store.Admit(ctx, chat(child), owner, Message{Instruction: "child", Text: "child", Cwd: run.WorkDir}, true); err != nil {
		t.Fatal(err)
	}
	segments, err := store.Projection(ctx, child)
	if err != nil || len(segments) < 3 || segments[0].Role != core.SegmentSystem {
		t.Fatal("the fork lost the segments it inherits", segments, err)
	}
}
