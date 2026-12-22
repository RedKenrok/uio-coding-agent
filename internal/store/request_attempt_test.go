package store

import (
	"context"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestAtomicRequestAttemptRollbackAndRecovery checks that a request and its first attempt are recorded together or not at all, and that recovery marks both interrupted.
func TestAtomicRequestAttemptRollbackAndRecovery(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	if _, err := store.DB.Exec(`CREATE TRIGGER reject_attempt BEFORE INSERT ON provider_attempts BEGIN SELECT RAISE(ABORT,'reject'); END;`); err != nil {
		t.Fatal(err)
	}
	if request, attempt, err := store.BeginRequestAttempt(ctx, run, 1); err == nil || request != 0 || attempt != 0 {
		t.Fatal(request, attempt, err)
	}
	var count int
	if err := store.DB.QueryRow(`SELECT count(*) FROM provider_requests`).Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
	if _, err := store.DB.Exec(`DROP TRIGGER reject_attempt`); err != nil {
		t.Fatal(err)
	}
	request, attempt, err := store.BeginRequestAttempt(ctx, run, 1)
	if err != nil || request == 0 || attempt == 0 {
		t.Fatal(request, attempt, err)
	}
	if err = store.DB.QueryRow(`SELECT count(*) FROM provider_attempts a JOIN provider_requests p ON p.id=a.request_id WHERE a.id=? AND p.id=? AND a.status='pending' AND p.status='pending'`, attempt, request).Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	run.RequestID = request
	if err = store.Finish(ctx, run, finish(core.StatusFailed, "interrupted", true, true)); err != nil {
		t.Fatal(err)
	}
	var state string
	if err = store.DB.QueryRow(`SELECT status FROM provider_attempts WHERE id=?`, attempt).Scan(&state); err != nil || state != "interrupted" {
		t.Fatal(state, err)
	}
	usage, err := store.Usage(ctx, conversation.ID, run.ID)
	if err != nil || usage.Known() {
		t.Fatal(usage, err)
	}
}
