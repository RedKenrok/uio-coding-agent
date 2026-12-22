package store

import (
	"context"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestLastRequestSize checks that the last request size is nil for a run without requests and otherwise the usage of the newest completed request.
func TestLastRequestSize(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	last, err := store.LastRequestSize(ctx, conversation.ID, run.ID)
	if err != nil || last != nil {
		t.Fatal("a run without requests has no size", last, err)
	}
	for _, usage := range []core.Usage{{Input: 10, Output: 3}, {Input: 40, Output: 5}} {
		id, _, err := store.BeginRequestAttempt(ctx, run, 1)
		if err != nil {
			t.Fatal(err)
		}
		run.RequestID = id
		step := turn()
		step.Usage = usage
		if _, err := store.Assistant(ctx, run, step); err != nil {
			t.Fatal(err)
		}
	}
	last, err = store.LastRequestSize(ctx, conversation.ID, run.ID)
	if err != nil || last == nil || last.Input != 40 || last.Output != 5 {
		t.Fatal(last, err)
	}
}
