//go:build darwin

package procinfo

import (
	"context"
	"errors"
	"sync"

	"golang.org/x/sys/unix"
)

// WatchExit returns a channel that closes as soon as the process identified by owner exits, using kqueue EVFILT_PROC without polling. If ctx is canceled first, the watcher stops cleanly without closing the channel.
func WatchExit(ctx context.Context, owner Identity) <-chan struct{} {
	exited := make(chan struct{})
	if owner.PID <= 0 || owner.Start <= 0 || owner.Boot == "" {
		close(exited)
		return exited
	}
	go watchExitKqueue(ctx, owner, exited)
	return exited
}

// watchExitKqueue registers NOTE_EXIT on owner.PID alongside a wake pipe so either process exit or context cancellation wakes kevent immediately.
func watchExitKqueue(ctx context.Context, owner Identity, exited chan struct{}) {
	kqueueFD, err := unix.Kqueue()
	if err != nil {
		watchExitFallback(ctx, owner, exited)
		return
	}
	defer func() { _ = unix.Close(kqueueFD) }()
	unix.CloseOnExec(kqueueFD)

	var wake [2]int
	if err := unix.Pipe(wake[:]); err != nil {
		watchExitFallback(ctx, owner, exited)
		return
	}
	unix.CloseOnExec(wake[0])
	unix.CloseOnExec(wake[1])
	var closeWriteOnce sync.Once
	closeWrite := func() { closeWriteOnce.Do(func() { _ = unix.Close(wake[1]) }) }
	defer func() {
		closeWrite()
		_ = unix.Close(wake[0])
	}()

	changes := []unix.Kevent_t{
		{Ident: uint64(wake[0]), Filter: unix.EVFILT_READ, Flags: unix.EV_ADD | unix.EV_ONESHOT},
		{Ident: uint64(owner.PID), Filter: unix.EVFILT_PROC, Flags: unix.EV_ADD | unix.EV_ONESHOT, Fflags: unix.NOTE_EXIT},
	}
	if _, err := unix.Kevent(kqueueFD, changes, nil, nil); err != nil {
		if errors.Is(err, unix.ESRCH) {
			close(exited)
			return
		}
		watchExitFallback(ctx, owner, exited)
		return
	}
	// Verify identity after registration so a process that exited or had its PID reused before EV_ADD is caught immediately.
	if alive, err := Alive(owner); err == nil && !alive {
		close(exited)
		return
	}

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			closeWrite()
		case <-done:
		}
	}()

	var events [2]unix.Kevent_t
	for {
		count, err := unix.Kevent(kqueueFD, nil, events[:], nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			if ctx.Err() == nil {
				watchExitFallback(ctx, owner, exited)
			}
			return
		}
		for index := range count {
			if events[index].Filter == unix.EVFILT_PROC {
				close(exited)
				return
			}
		}
		if ctx.Err() != nil {
			return
		}
	}
}
