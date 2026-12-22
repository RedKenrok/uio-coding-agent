package store

import (
	"context"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestTimingsJoinRequestsToTheirTurns checks that stored timings join each completed request to the turn it produced, leave out requests that produced no turn, and report a run's finish time only once it has finished.
func TestTimingsJoinRequestsToTheirTurns(t *testing.T) {
	clock := int64(1_000_000)
	previous := now
	now = func() int64 { return clock }
	t.Cleanup(func() { now = previous })

	store, conversation, run := setup(t)
	ctx := context.Background()
	// The first request streams output 300 ms after it started and ends 700 ms later.
	request, attempt, err := store.BeginRequestAttempt(ctx, run, 1)
	if err != nil {
		t.Fatal(err)
	}
	run.RequestID = request
	clock += 100
	if err = store.EndAttempt(ctx, run, attempt, core.AttemptResult{Status: "awaiting_usage", HTTPStatus: 200, Usage: core.ReportedUsage(nil, nil)}); err != nil {
		t.Fatal(err)
	}
	clock += 900
	first := turn()
	first.FirstOutputAtMS = 1_000_300
	recorded, err := store.Assistant(ctx, run, first)
	if err != nil {
		t.Fatal(err)
	}
	firstEvent := lastEvent(t, store, conversation.ID)
	// The second request delivered no output delta, and a failed third one has no turn.
	if run.RequestID, _, err = store.BeginRequestAttempt(ctx, run, 1); err != nil {
		t.Fatal(err)
	}
	clock += 50
	if _, err = store.Assistant(ctx, run, turn()); err != nil {
		t.Fatal(err)
	}
	secondEvent := lastEvent(t, store, conversation.ID)
	if run.RequestID, _, err = store.BeginRequestAttempt(ctx, run, 1); err != nil {
		t.Fatal(err)
	}
	if err = store.FailRequest(ctx, run); err != nil {
		t.Fatal(err)
	}

	timings, err := store.Timings(ctx, []string{run.ID})
	if err != nil {
		t.Fatal(err)
	}
	if runTiming := timings.Runs[run.ID]; runTiming.StartedMS != 1_000_000 || runTiming.FinishedMS != nil {
		t.Fatalf("an unfinished run has no finish time: %+v", runTiming)
	}
	if len(timings.Requests) != 2 {
		t.Fatalf("%+v", timings.Requests)
	}
	got := timings.Requests[firstEvent]
	if got.StartedMS != 1_000_000 || got.FinishedMS != 1_001_000 || got.FirstOutputMS == nil || *got.FirstOutputMS != 1_000_300 {
		t.Fatalf("%+v %+v", got, recorded)
	}
	if second := timings.Requests[secondEvent]; second.FirstOutputMS != nil || second.FinishedMS-second.StartedMS != 50 {
		t.Fatalf("%+v", second)
	}

	clock += 25
	if err = store.Finish(ctx, run, finish(core.StatusCompleted, "", false, true)); err != nil {
		t.Fatal(err)
	}
	if timings, err = store.Timings(ctx, []string{run.ID, "missing"}); err != nil {
		t.Fatal(err)
	}
	if runTiming := timings.Runs[run.ID]; runTiming.FinishedMS == nil || *runTiming.FinishedMS != 1_001_075 || len(timings.Runs) != 1 {
		t.Fatalf("%+v", timings.Runs)
	}
	if empty, err := store.Timings(ctx, nil); err != nil || len(empty.Runs)+len(empty.Requests) != 0 {
		t.Fatal(empty, err)
	}
}

// lastEvent returns the ID of the conversation's newest assistant turn event.
func lastEvent(t *testing.T, store *Store, conversation string) int64 {
	t.Helper()
	var id int64
	if err := store.DB.QueryRow(`SELECT max(id) FROM events WHERE conversation_id=? AND kind='assistant_turn'`, conversation).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}
