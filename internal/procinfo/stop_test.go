package procinfo

import (
	"context"
	"io"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// startGroup starts a shell that leads a new process group with one background member. The leader exits when the returned writer is closed, leaving the member running.
func startGroup(t *testing.T) (*exec.Cmd, Identity, io.WriteCloser) {
	t.Helper()
	return startScript(t, "sleep 30 & read line")
}

// startScript starts a shell script that leads a new process group and waits until a second member of the group runs.
func startScript(t *testing.T, script string) (*exec.Cmd, Identity, io.WriteCloser) {
	t.Helper()
	command := exec.Command("sh", "-c", script)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = command.Start(); err != nil {
		t.Fatal(err)
	}
	group := command.Process.Pid
	t.Cleanup(func() {
		_ = unix.Kill(-group, unix.SIGKILL)
		_ = stdin.Close()
		_ = command.Wait()
	})
	boot, err := BootID()
	if err != nil {
		t.Fatal(err)
	}
	leader, err := Inspect(group)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { alive, err := GroupAlive(group, group); return err == nil && alive })
	return command, Identity{Boot: boot, PID: group, Start: leader.Start}, stdin
}

// waitFor polls until the condition holds, failing the test after five seconds so a stuck process cannot hang the suite.
func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestStopGroupStopsVerifiedGroup protects the normal path: a group whose leader still matches the recorded identity is terminated completely. A group that exits on SIGTERM returns long before the grace period ends, and a group that ignores SIGTERM is killed when it ends.
func TestStopGroupStopsVerifiedGroup(t *testing.T) {
	for _, testCase := range []struct {
		name, script string
		ignores      bool
	}{
		{name: "exits on SIGTERM", script: "sleep 30 & read line"},
		{name: "ignores SIGTERM", script: "trap '' TERM; sleep 30 & read line", ignores: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			command, id, _ := startScript(t, testCase.script)
			// A real supervisor has a parent that reaps it. Without one, Darwin reports EPERM when the group holds only zombies.
			exited := make(chan struct{})
			go func() { _ = command.Wait(); close(exited) }()
			started := time.Now()
			if err := StopGroup(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			elapsed := time.Since(started)
			if alive, err := GroupAlive(id.PID, 0); err != nil || alive {
				t.Fatalf("group survived: %v %v", alive, err)
			}
			if testCase.ignores && elapsed < StopGrace || !testCase.ignores && elapsed > StopGrace/4 {
				t.Fatalf("stopping took %v", elapsed)
			}
			<-exited
		})
	}
}

// TestStopGroupIgnoresReusedIdentity protects unrelated processes: an identity with another start time or boot must not signal the live group behind the same PID.
func TestStopGroupIgnoresReusedIdentity(t *testing.T) {
	_, id, _ := startGroup(t)
	other := id
	other.Start++
	if err := StopGroup(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	other = id
	other.Boot = "other-boot"
	if err := StopGroup(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	if alive, err := GroupAlive(id.PID, 0); err != nil || !alive {
		t.Fatalf("an unproven identity was signaled: %v %v", alive, err)
	}
}

// TestStopGroupRefusesLeaderlessSurvivors protects against signalling a reused group number. A leader that has exited, whether reaped or still a zombie, can no longer prove that its group number was not reused, so surviving members must be reported and left alone.
func TestStopGroupRefusesLeaderlessSurvivors(t *testing.T) {
	for _, reap := range []bool{true, false} {
		command, id, stdin := startGroup(t)
		if err := stdin.Close(); err != nil {
			t.Fatal(err)
		}
		if reap {
			_ = command.Wait()
		} else {
			waitFor(t, func() bool { leader, err := Inspect(id.PID); return err != nil || leader.Zombie })
		}
		err := StopGroup(context.Background(), id)
		if err == nil || !strings.Contains(err.Error(), "unverifiable surviving group") {
			t.Fatalf("reaped=%v: leaderless group was not refused: %v", reap, err)
		}
		if alive, err := GroupAlive(id.PID, 0); err != nil || !alive {
			t.Fatalf("reaped=%v: surviving members were signaled: %v %v", reap, alive, err)
		}
	}
}
