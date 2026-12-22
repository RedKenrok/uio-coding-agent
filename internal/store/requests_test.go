package store

import (
	"context"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestInterruptedRequestAccounting protects billing honesty: a request that was pending or failed when its run was interrupted has unknown usage and cost, never zero.
func TestInterruptedRequestAccounting(t *testing.T) {
	for _, failed := range []bool{false, true} {
		store, conversation, run := setup(t)
		ctx := context.Background()
		id, _, err := store.BeginRequestAttempt(ctx, run, 1)
		if err != nil {
			t.Fatal(err)
		}
		run.RequestID = id
		if failed {
			if err = store.FailRequest(ctx, run); err != nil {
				t.Fatal(err)
			}
		}
		if err = store.Finish(ctx, run, finish(core.StatusFailed, "interrupted", false, true)); err != nil {
			t.Fatal(err)
		}
		usage, err := store.Usage(ctx, conversation.ID, run.ID)
		if err != nil || usage.Known() {
			t.Fatal(err, usage)
		}
		cost, err := store.Cost(ctx, conversation.ID, run.ID)
		if err != nil || cost != nil {
			t.Fatal(err, cost)
		}
		var state string
		if err = store.DB.QueryRow(`SELECT status FROM provider_requests WHERE id=?`, id).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if failed && state != "failed" || !failed && state != "interrupted" {
			t.Fatal(state)
		}
	}
}
