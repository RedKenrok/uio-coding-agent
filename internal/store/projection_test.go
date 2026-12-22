package store

import (
	"context"
	"reflect"
	"testing"
)

// TestProjectionReadsOnlyNewSegments protects the projection kept between steps: after the epoch grew, the kept store returns exactly what a fresh read of the database returns, in the same order and with the same ordinals.
func TestProjectionReadsOnlyNewSegments(t *testing.T) {
	store, _, run := setup(t)
	ctx := context.Background()
	first, err := store.Projection(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	cancel(t, store, run)
	next := admitAfter(t, store, run, chat(run).Protocol, true)
	if next.Epoch != run.Epoch {
		t.Fatal("the next message started a new epoch, so the test would not read appended segments")
	}
	kept, err := store.Projection(ctx, next)
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := (&Store{DB: store.DB}).Projection(ctx, next)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) <= len(first) || !reflect.DeepEqual(kept, fresh) {
		t.Fatalf("kept %d segments, fresh %d, first %d", len(kept), len(fresh), len(first))
	}
}
