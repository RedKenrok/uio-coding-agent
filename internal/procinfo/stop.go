package procinfo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// StopGroup terminates the process group led by id, which must still be the process that created the group. It signals only after proving that identity, because a PID or group number reused by an unrelated process must never receive a signal from recovery.
//
// It returns nil when the group is already gone, belongs to an earlier boot, or the PID now names a different process. A group whose leader has exited (or is a zombie) while members survive has no verifiable identity, so it is reported as an error and left untouched.
func StopGroup(ctx context.Context, id Identity) error {
	if id.PID <= 1 || id.Start <= 0 || id.Boot == "" {
		return errors.New("invalid tracked tool identity")
	}
	boot, err := BootID()
	if err != nil {
		return err
	}
	if boot != id.Boot {
		return nil
	}
	current, err := Inspect(id.PID)
	if err == nil && current.Start != id.Start {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, unix.ESRCH) {
		return err
	}
	live, groupError := GroupAlive(id.PID, 0)
	if groupError != nil {
		return groupError
	}
	if !live {
		return nil
	}
	group, groupError := unix.Getpgid(id.PID)
	// The supervisor can also exit between the checks, and then its group is the only thing left to wait for.
	if err != nil || current.Zombie || errors.Is(groupError, unix.ESRCH) {
		// A supervisor that stops its own group kills itself with the rest, and the other members can outlive it by a moment. Such a group is given the grace period to finish exiting before it counts as unverifiable.
		if gone, waitErr := AwaitGroupExit(ctx, id.PID, 0); waitErr == nil && gone {
			return nil
		}
		return fmt.Errorf("unverifiable surviving group %d (supervisor PID %d); continuation blocked", id.PID, id.PID)
	}
	if groupError != nil || group != id.PID {
		return fmt.Errorf("cannot verify supervisor group %d", id.PID)
	}
	if err = unix.Kill(-id.PID, unix.SIGTERM); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	// The grace period lets the supervisor run its own group cleanup, and a subagent finish its transaction, before the forced stop.
	if gone, err := AwaitGroupExit(ctx, id.PID, 0); err != nil || gone {
		return err
	}
	// The group number cannot be reused while a member lives, but the leader may have exited and its PID been reused by a process outside the group, so the leader is checked again before the forced stop.
	if current, err := Inspect(id.PID); err == nil && current.Start != id.Start {
		return nil
	}
	if err = unix.Kill(-id.PID, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	for {
		live, err = GroupAlive(id.PID, 0)
		if err != nil {
			return err
		}
		if !live {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// StopGrace is how long a process group gets between SIGTERM and SIGKILL. It is long enough for a uio inside the group to end its run and release its lease, so the next invocation needs no recovery. Every stop uses it, so a stopped subagent behaves the same whichever process stops it.
const StopGrace = 2 * time.Second

// groupPoll is how often a stop checks whether the group has exited, so a group that exits on SIGTERM is not held for the whole grace period.
const groupPoll = 10 * time.Millisecond

// AwaitGroupExit waits up to StopGrace for the process group to have no member other than exclude. It reports true as soon as the group is gone, and false when the grace period ends with members left.
func AwaitGroupExit(ctx context.Context, group, exclude int) (bool, error) {
	started := time.Now()
	for {
		live, err := GroupAlive(group, exclude)
		if err != nil || !live {
			return !live, err
		}
		if time.Since(started) >= StopGrace {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(groupPoll):
		}
	}
}
