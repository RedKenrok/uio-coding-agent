package procinfo

import (
	"context"
	"os/exec"
	"testing"
	"time"
)

// TestWatchExitDetectsChildExitWithin100ms protects event-driven root watching: WatchExit closes promptly when the watched process exits and stops cleanly when its context is canceled first.
func TestWatchExitDetectsChildExitWithin100ms(t *testing.T) {
	firstBoot, err := BootID()
	if err != nil || firstBoot == "" {
		t.Fatal(firstBoot, err)
	}
	secondBoot, err := BootID()
	if err != nil || secondBoot != firstBoot {
		t.Fatalf("BootID changed between calls: %q vs %q (%v)", firstBoot, secondBoot, err)
	}

	command := exec.Command("sleep", "30")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if command.ProcessState == nil {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	})
	inspected, err := Inspect(command.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	owner := Identity{Boot: firstBoot, PID: inspected.PID, Start: inspected.Start}

	// Canceling the context must stop watching without falsely signaling exit.
	cancelCtx, cancel := context.WithCancel(context.Background())
	canceledWatch := WatchExit(cancelCtx, owner)
	cancel()
	select {
	case <-canceledWatch:
		t.Fatal("WatchExit signaled exit for a live process after context cancellation")
	case <-time.After(30 * time.Millisecond):
	}

	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	exited := WatchExit(watchCtx, owner)
	started := time.Now()
	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = command.Wait()
	select {
	case <-exited:
		elapsed := time.Since(started)
		t.Logf("WatchExit detected process exit in %v", elapsed)
		if elapsed > 100*time.Millisecond {
			t.Fatalf("WatchExit took %v, want <= 100ms", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("WatchExit did not detect process exit")
	}
}
