package store

import (
	"context"
	"database/sql"
	"slices"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// admitIn starts a run in a new conversation of store, routed by key.
func admitIn(t *testing.T, store *Store, key string) core.Run {
	t.Helper()
	ctx := context.Background()
	conversation, err := store.Select(ctx, procinfo.Route{Key: key}, Selection{}, true)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := store.Acquire(ctx, conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	run, err = store.Admit(ctx, chat(run), owner, Message{Cwd: t.TempDir(), Instruction: "hello", Text: "hello"}, true)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// recordFiles writes a file record for run in root over the span from started to finished, in milliseconds; a zero finished leaves the run unfinished.
func recordFiles(t *testing.T, store *Store, run core.Run, root string, started, finished int64) {
	t.Helper()
	ctx := context.Background()
	if err := store.OpenFiles(ctx, run, root, time.UnixMilli(started)); err != nil {
		t.Fatal(err)
	}
	if err := store.BeginFiles(ctx, run.ID, "before", "", nil); err != nil {
		t.Fatal(err)
	}
	if finished != 0 {
		if err := store.FinishFiles(ctx, run.ID, time.UnixMilli(finished), "after", "", []FileChange{{Path: "a.txt", Status: "modified"}}, nil); err != nil {
			t.Fatal(err)
		}
	}
}

// assess returns the reasons the store gives for the finished run of conversation.
func assess(t *testing.T, store *Store, conversation string) []string {
	t.Helper()
	ctx := context.Background()
	runs, err := store.FileRuns(ctx, conversation)
	if err != nil || len(runs) != 1 {
		t.Fatal(runs, err)
	}
	assessment, err := store.AssessRun(ctx, runs[0])
	if err != nil {
		t.Fatal(err)
	}
	return assessment.Reasons()
}

// purge removes the conversation of run the way cleanup and uio delete --purge do.
func purge(t *testing.T, store *Store, run core.Run) {
	t.Helper()
	err := store.transaction(context.Background(), func(connection *sql.Conn) error {
		_, err := deleteGroup(context.Background(), connection, []string{run.Conversation})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestOverlapEvidenceSurvivesPurge checks that deleting the records of an overlapping run leaves the restore decision of the surviving run as careful as before, for a finished and an unfinished peer, and that runs in another folder or at another time never count.
func TestOverlapEvidenceSurvivesPurge(t *testing.T) {
	store, _, target := setup(t)
	peer := admitIn(t, store, "peer")
	elsewhere := admitIn(t, store, "elsewhere")
	later := admitIn(t, store, "later")
	live := admitIn(t, store, "live")

	recordFiles(t, store, target, "/project", 1000, 2000)
	recordFiles(t, store, peer, "/project", 1500, 2500)
	recordFiles(t, store, elsewhere, "/other", 1500, 2500)
	recordFiles(t, store, later, "/project", 3000, 4000)
	if got := assess(t, store, target.Conversation); !slices.Equal(got, []string{ReasonOverlappingRun}) {
		t.Fatal("an overlapping peer must be found", got)
	}
	if got := assess(t, store, later.Conversation); len(got) != 0 {
		t.Fatal("a run at another time must not count", got)
	}

	purge(t, store, peer)
	if got := assess(t, store, target.Conversation); !slices.Equal(got, []string{ReasonOverlapExpired}) {
		t.Fatal("the purge must leave the overlap evidence", got)
	}
	purge(t, store, elsewhere)
	if got := assess(t, store, later.Conversation); len(got) != 0 {
		t.Fatal("removing another folder's records must not block a safe restore", got)
	}

	// A peer whose run is still open overlaps until now, and its purge leaves the evidence too.
	recordFiles(t, store, live, "/project", 3500, 0)
	if got := assess(t, store, later.Conversation); !slices.Equal(got, []string{ReasonOverlappingRun}) {
		t.Fatal("an unfinished peer must be found", got)
	}
	purge(t, store, live)
	if got := assess(t, store, later.Conversation); !slices.Equal(got, []string{ReasonOverlapExpired}) {
		t.Fatal("the purge of an unfinished peer must leave the overlap evidence", got)
	}
}
