package store

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// TestAutomaticCleanupClaimBoundsLockWait checks that a due claim gives up quickly when another process holds the write lock, because the automatic pass must not delay the end of a prompt.
func TestAutomaticCleanupClaimBoundsLockWait(t *testing.T) {
	store, _, _ := setup(t)
	other, err := store.maintenanceStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = other.Close() }()
	connection, err := other.DB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = connection.Close() }()
	if _, err = connection.ExecContext(context.Background(), `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = store.ClaimAutomaticCleanup(context.Background(), 24)
	if err == nil || time.Since(start) > 250*time.Millisecond {
		t.Fatal("maintenance lock wait was not bounded", time.Since(start), err)
	}
	// Rollback is best effort after failure or commit; the original transaction result takes precedence.
	_, _ = connection.ExecContext(context.Background(), `ROLLBACK`)
}

// TestAutomaticCleanupNotDueTakesNoLock checks that a claim inside the interval is settled by a plain read, so the usual invocation neither waits for another process's write transaction nor fails on it.
func TestAutomaticCleanupNotDueTakesNoLock(t *testing.T) {
	store, _, _ := setup(t)
	encoded, _ := textutil.EncodeJSON(automaticCleanupClaim{LastMS: now(), Token: "recent"})
	if err := store.SetMeta(context.Background(), "automatic_cleanup", string(encoded)); err != nil {
		t.Fatal(err)
	}
	other, err := store.maintenanceStore(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = other.Close() }()
	connection, err := other.DB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = connection.Close() }()
	if _, err = connection.ExecContext(context.Background(), `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	// Rollback is best effort after the assertions; the claim result is what is tested.
	defer func() { _, _ = connection.ExecContext(context.Background(), `ROLLBACK`) }()
	if got, err := store.ClaimAutomaticCleanup(context.Background(), 24); err != nil || got != "" {
		t.Fatal("recent claim was not skipped without the write lock", got, err)
	}
	value, err := store.Meta(context.Background(), "automatic_cleanup")
	if err != nil || !strings.Contains(value, "recent") {
		t.Fatal(value, err)
	}
}

// TestAutomaticCleanupConcurrentClaimAndRecovery checks that concurrent processes claim one automatic pass, that the interval holds after it finishes, that a dead owner's claim stops blocking, and that a stale token cannot finish a newer claim.
func TestAutomaticCleanupConcurrentClaimAndRecovery(t *testing.T) {
	store, _, _ := setup(t)
	var count atomic.Int32
	var waitGroup sync.WaitGroup
	var token string
	var mutex sync.Mutex
	for range 12 {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			got, err := store.ClaimAutomaticCleanup(context.Background(), 24)
			if err == nil && got != "" {
				count.Add(1)
				mutex.Lock()
				token = got
				mutex.Unlock()
			}
		}()
	}
	waitGroup.Wait()
	if count.Load() != 1 {
		t.Fatal("more than one automatic pass claimed", count.Load())
	}
	if err := store.FinishAutomaticCleanup(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	if got, err := store.ClaimAutomaticCleanup(context.Background(), 24); err != nil || got != "" {
		t.Fatal("automatic interval ignored", got, err)
	}
	dead := procinfo.Identity{Boot: "prior-boot", PID: 42, Start: 1}
	encoded, _ := textutil.EncodeJSON(automaticCleanupClaim{LastMS: 1, Owner: &dead, Token: "dead"})
	if err := store.SetMeta(context.Background(), "automatic_cleanup", string(encoded)); err != nil {
		t.Fatal(err)
	}
	got, err := store.ClaimAutomaticCleanup(context.Background(), 24)
	if err != nil || got == "" {
		t.Fatal("dead automatic claim blocked forever", got, err)
	}
	if err = store.FinishAutomaticCleanup(context.Background(), "wrong-token"); err != nil {
		t.Fatal(err)
	}
	value, err := store.Meta(context.Background(), "automatic_cleanup")
	if err != nil || !strings.Contains(value, got) {
		t.Fatal(value, err)
	}
}
