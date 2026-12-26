package usecase

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/measure"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash"
)

// lease is a conversation lease this process holds while the action given to withLease runs.
type lease struct {
	run   core.Run
	owner procinfo.Identity
	// admitted is set once a run owns the lease; the run's finalization releases it.
	admitted bool
	pending  store.PendingRestore
}

// withLease acquires the conversation's lease, finalizes a run whose process died while holding it, takes the second file snapshot of every ended run that lacks one, runs action and then releases the lease. Recovery must finish before action observes history. When recovery itself fails the lease is kept, so the next invocation retries recovery instead of building on a half-cleaned run. live refuses a conversation deleted after it was selected, which a new prompt must not revive.
func withLease(ctx context.Context, dependencies Dependencies, conversation string, live bool, action func(*lease) error) (err error) {
	return withConversationLease(ctx, dependencies, conversation, live, 0, nil, action)
}

// withLeaseWait behaves like withLease, but waits up to wait for a busy conversation lease to become free before failing with exit 3.
func withLeaseWait(ctx context.Context, dependencies Dependencies, conversation string, live bool, wait time.Duration, action func(*lease) error) (err error) {
	return withConversationLease(ctx, dependencies, conversation, live, wait, nil, action)
}

// acquireLeaseWithWait acquires the conversation lease, polling up to wait when another live process currently holds it.
func acquireLeaseWithWait(ctx context.Context, dependencies Dependencies, conversation string, live bool, owner procinfo.Identity, wait time.Duration) (core.Run, *core.Run, error) {
	acquireOnce := func() (core.Run, *core.Run, error) {
		if live {
			return dependencies.Store.AcquireLive(ctx, conversation, owner)
		}
		return dependencies.Store.Acquire(ctx, conversation, owner)
	}
	run, stale, err := acquireOnce()
	if err == nil || wait <= 0 {
		return run, stale, err
	}
	var busy *store.BusyError
	if !errors.As(err, &busy) && !store.IsDatabaseBusy(err) {
		return run, stale, err
	}
	deadline := time.Now().Add(wait)
	if !dependencies.Catalog.Quiet() {
		if busy != nil && busy.Run != "" {
			_ = dependencies.Presentation.Line(output.Metadata, fmt.Sprintf("uio: waiting for conversation %s (run %s, owner PID %d)...", conversation, busy.Run, busy.PID))
		} else {
			_ = dependencies.Presentation.Line(output.Metadata, fmt.Sprintf("uio: waiting for conversation %s...", conversation))
		}
	}
	const pollInterval = 100 * time.Millisecond
	timer := time.NewTimer(pollInterval)
	defer timer.Stop()
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return run, stale, err
		}
		select {
		case <-ctx.Done():
			return core.Run{}, nil, ctx.Err()
		case <-timer.C:
		}
		run, stale, err = acquireOnce()
		if err == nil {
			return run, stale, nil
		}
		busy = nil
		if !errors.As(err, &busy) && !store.IsDatabaseBusy(err) {
			return run, stale, err
		}
		nextWait := min(pollInterval, max(time.Until(deadline), 0))
		if nextWait <= 0 {
			return run, stale, err
		}
		timer.Reset(nextWait)
	}
}

// withConversationLease lets only an explicit retry resume interrupted file writes. A preview or an unrelated prompt must never apply them.
func withConversationLease(ctx context.Context, dependencies Dependencies, conversation string, live bool, wait time.Duration, restore *UndoRequest, action func(*lease) error) (err error) {
	conversationStore := dependencies.Store
	heldLease := &lease{}
	if heldLease.owner, err = procinfo.Self(); err != nil {
		return err
	}
	leaseDone := measure.Begin(ctx, "lease_acquisition")
	var stale *core.Run
	heldLease.run, stale, err = acquireLeaseWithWait(ctx, dependencies, conversation, live, heldLease.owner, wait)
	leaseDone()
	if err != nil {
		return err
	}
	if stale != nil {
		loop := newLoop(dependencies, bash.Tool{}, core.Admission{}, models.Catalog{}, models.RunPlan{})
		if err := loop.Finalize(ctx, *stale, core.Outcome{Status: core.StatusFailed, Cause: core.CauseInterrupted, Message: "interrupted", Recovered: true}); err != nil {
			return fmt.Errorf("recovery blocked: %w", err)
		}
	}
	defer func() {
		if heldLease.admitted {
			return
		}
		// After a failure the original error matters more; recovery reclaims the lease later.
		if releaseErr := conversationStore.Release(context.Background(), heldLease.run); releaseErr != nil && err == nil {
			err = fmt.Errorf("releasing conversation lease: %w", releaseErr)
		}
	}()
	if live {
		if err := recoverFiles(ctx, conversationStore, dependencies.DataDirectory, dependencies.Catalog.Sandbox.Hidden(), conversation); err != nil {
			// Never fall back to an older run just because the latest snapshot could not be read. A run that the user names is no fallback, and its files are still compared with its own snapshot.
			if restore != nil && restore.Run == "" {
				return fmt.Errorf("cannot recover file changes: %w; to restore an earlier run, name it with --run RUN_ID from uio history --runs", err)
			}
			_ = dependencies.Presentation.Line(output.Warning, "uio: an earlier run cannot be undone: "+err.Error())
		}
		pending, err := conversationStore.PendingRestores(ctx, conversation)
		if err != nil {
			return err
		}
		if len(pending) > 0 {
			first := pending[0]
			if restore == nil || restore.Redo != (first.Action == "redo") || (restore.Run != "" && !strings.HasPrefix(first.RunID, restore.Run)) {
				return interruptedRestore(conversation, first)
			}
			if restore.Run == "" {
				restore.Run = first.RunID
			}
			heldLease.pending = first
		}
	}
	return action(heldLease)
}

// leaseFailure maps a failure to acquire or use a lease to its exit code; failures of the action itself exit with fallback.
func leaseFailure(ctx context.Context, err error, fallback int) error {
	if errors.Is(err, store.ErrNotFound) {
		return exitcode.With(core.ExitUsage, err)
	}
	return exitcode.With(exitcode.For(ctx, err, fallback), err)
}
