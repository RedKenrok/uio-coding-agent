package store

import (
	"context"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestPhysicalRetryTotalsDoNotDoubleCountCompletedTurns checks that a failed attempt followed by a completed one adds up in the run totals without counting the completed turn twice, and that an unknown failed attempt makes the total unknown instead of free.
func TestPhysicalRetryTotalsDoNotDoubleCountCompletedTurns(t *testing.T) {
	for _, known := range []bool{false, true} {
		t.Run(map[bool]string{false: "unknown", true: "known"}[known], func(t *testing.T) {
			store, conversation, run := setup(t)
			ctx := context.Background()
			id, attempt, err := store.BeginRequestAttempt(ctx, run, 1)
			if err != nil {
				t.Fatal(err)
			}
			run.RequestID = id
			failed := core.ReportedUsage(nil, nil)
			price := 0.25
			result := core.AttemptResult{Status: "failed", HTTPStatus: 503, Usage: failed}
			if known {
				result.Usage = core.Usage{Input: 7, Output: 2}
				result.CostUSD = &price
			}
			if err := store.EndAttempt(ctx, run, attempt, result); err != nil {
				t.Fatal(err)
			}
			attempt, err = store.BeginAttempt(ctx, run, 2)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.EndAttempt(ctx, run, attempt, core.AttemptResult{Status: "awaiting_usage", HTTPStatus: 200, Usage: core.ReportedUsage(nil, nil)}); err != nil {
				t.Fatal(err)
			}
			final := turn()
			final.Usage = core.Usage{Input: 10, Output: 3}
			finalCost := 0.5
			final.CostUSD = &finalCost
			if _, err := store.Assistant(ctx, run, final); err != nil {
				t.Fatal(err)
			}
			if err := store.Finish(ctx, run, finish(core.StatusCompleted, "", false, true)); err != nil {
				t.Fatal(err)
			}
			usage, err := store.Usage(ctx, conversation.ID, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			if usage.Known() != known {
				t.Fatal(usage)
			}
			if known && (usage.Input != 17 || usage.Output != 5) {
				t.Fatal("retry/turn double counted", usage)
			}
			cost, err := store.Cost(ctx, conversation.ID, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			if known {
				if cost == nil || *cost != 0.75 {
					t.Fatal(cost)
				}
			} else if cost != nil {
				t.Fatal("unknown retry priced as free", *cost)
			}
			var attempts int
			if err := store.DB.QueryRow(`SELECT count(*) FROM provider_attempts WHERE request_id=?`, id).Scan(&attempts); err != nil || attempts != 2 {
				t.Fatal(attempts, err)
			}
		})
	}
}

// TestPhysicalAttemptRecoveryRetainsAmbiguousBilling checks that finishing a run with a pending attempt marks the attempt interrupted and keeps its billing unknown.
func TestPhysicalAttemptRecoveryRetainsAmbiguousBilling(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	id, attempt, err := store.BeginRequestAttempt(ctx, run, 1)
	if err != nil {
		t.Fatal(err)
	}
	run.RequestID = id
	if err := store.Finish(ctx, run, finish(core.StatusFailed, "interrupted", false, true)); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := store.DB.QueryRow(`SELECT status FROM provider_attempts WHERE id=?`, attempt).Scan(&status); err != nil || status != "interrupted" {
		t.Fatal(status, err)
	}
	usage, err := store.Usage(ctx, conversation.ID, run.ID)
	if err != nil || usage.Known() {
		t.Fatal(usage, err)
	}
}

// TestPhysicalAttemptResultRequiresPendingIdentity checks that an attempt result is accepted only for an existing attempt that is still pending.
func TestPhysicalAttemptResultRequiresPendingIdentity(t *testing.T) {
	store, _, run := setup(t)
	ctx := context.Background()
	id, attempt, err := store.BeginRequestAttempt(ctx, run, 1)
	if err != nil {
		t.Fatal(err)
	}
	run.RequestID = id
	outcome := core.AttemptResult{Status: "failed", Usage: core.Usage{Input: 3, Output: 1}}
	if err := store.EndAttempt(ctx, run, attempt+1, outcome); err == nil {
		t.Fatal("nonexistent attempt accepted")
	}
	if err := store.EndAttempt(ctx, run, attempt, outcome); err != nil {
		t.Fatal(err)
	}
	if err := store.EndAttempt(ctx, run, attempt, outcome); err == nil {
		t.Fatal("completed attempt accepted twice")
	}
}
