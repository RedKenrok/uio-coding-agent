package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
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

// TestSegmentsReferToTheResponse protects the size of the database and the prompt cache: a response is stored only in its event, every request still carries its exact bytes, and a response whose bytes differ from those in the event keeps its own copy. A rebuilt epoch replays the bytes of the events, as it does for every other segment.
func TestSegmentsReferToTheResponse(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	// The line separator and the HTML characters are the ones that a JSON encoder may escape.
	plain := chatTurn("line <b>&</b> 1.0 "+string(rune(0x2028)), nil)
	spaced := chatTurn("spaced", nil)
	spaced.Replay = json.RawMessage(strings.Replace(string(spaced.Replay), "[{", "[ {", 1))
	spaced.Raw = json.RawMessage(`{"replay":` + string(spaced.Replay) + `}`)
	// responses returns what the next request replays of the two responses, read by a store that has no projection in memory.
	responses := func(run core.Run) []string {
		t.Helper()
		store.projections = nil
		segments, err := store.Projection(ctx, run)
		if err != nil {
			t.Fatal(err)
		}
		var replays []string
		for _, segment := range segments {
			if segment.Role == core.SegmentAssistant {
				replays = append(replays, string(segment.JSON))
			}
		}
		return replays
	}
	// copies counts the responses that the segments of the conversation hold themselves.
	copies := func() int {
		t.Helper()
		var count int
		if err := store.DB.QueryRow(`SELECT count(*) FROM request_segments s JOIN projection_epochs e ON e.id=s.epoch_id WHERE e.conversation_id=? AND s.role='assistant' AND s.replay_json<>''`, conversation.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	for _, response := range []core.Turn{plain, spaced} {
		if _, err := store.Assistant(ctx, run, response); err != nil {
			t.Fatal(err)
		}
	}
	if got := responses(run); len(got) != 2 || got[0] != string(plain.Replay) || got[1] != string(spaced.Replay) || copies() != 1 {
		t.Fatalf("%q with %d copies", got, copies())
	}
	rebuilt := responses(next(t, store, run, true, "another endpoint"))
	if len(rebuilt) != 2 || rebuilt[0] != string(plain.Replay) || rebuilt[1] != string(chatTurn("spaced", nil).Replay) || copies() != 0 {
		t.Fatalf("%q with %d copies after a rebuild", rebuilt, copies())
	}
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
