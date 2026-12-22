package procinfo

import (
	"errors"
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

// TestIdentity protects the rule that only the exact process run counts as alive: the same PID with another start time or boot is a different process, and an invalid PID never appears live.
func TestIdentity(t *testing.T) {
	id, err := Self()
	if err != nil {
		t.Fatal(err)
	}
	yes, err := Alive(id)
	if err != nil || !yes {
		t.Fatal(yes, err)
	}
	bad := id
	bad.Start++
	yes, err = Alive(bad)
	if err != nil || yes {
		t.Fatal(yes, err)
	}
	bad = id
	bad.Boot = "other-boot"
	yes, err = Alive(bad)
	if err != nil || yes {
		t.Fatal(yes, err)
	}
	bad = id
	bad.PID = -1
	yes, err = Alive(bad)
	if err == nil && yes {
		t.Fatal("unverifiable PID appeared live")
	}
}

// TestRoutingEvidence protects shell detection against a fake process tree: the owning shell is found, an explicit key replaces the derived one and its owner, a process hidden by hidepid ends the walk, a shell replaced mid-probe is reported, and cyclic or overlong ancestry is refused.
func TestRoutingEvidence(t *testing.T) {
	processes := map[int]Process{
		10: {PID: 10, Parent: 20, Session: 1, Start: 10, Name: "uio"},
		20: {PID: 20, Parent: 30, Session: 1, Start: 20, Name: "bash"},
		30: {PID: 30, Parent: 40, Session: 1, Start: 30, Name: "zsh"},
		40: {PID: 40, Session: 2, Start: 40, Name: "sh"},
	}
	inspect := func(pid int) (Process, error) { return processes[pid], nil }
	readBootID := func() (string, error) { return "boot", nil }
	evidence, err := probeRouting(readBootID, inspect, 10, "uio", "", false)
	if err != nil || evidence.Route.Owner.PID != 30 || evidence.OwnerName != "zsh" || evidence.Reason != "automatic" {
		t.Fatal(evidence, err)
	}
	manual, err := probeRouting(readBootID, inspect, 10, "uio", "private", false)
	if err != nil || manual.Route.Key != "private" || manual.Route.Owner != nil || manual.Shell.PID != 30 {
		t.Fatal("an explicit key must replace the shell as the identity:", manual, err)
	}
	// hidepid=1 refuses to read another user's process and hidepid=2 hides it, so sshd above the login shell gives EACCES or ENOENT.
	for _, hidden := range []error{fmt.Errorf("read stat: %w", unix.EACCES), fmt.Errorf("open: %w", os.ErrNotExist)} {
		hiding := func(pid int) (Process, error) {
			if pid == 40 {
				return Process{}, hidden
			}
			return processes[pid], nil
		}
		if evidence, err := probeRouting(readBootID, hiding, 10, "uio", "", false); err != nil || evidence.Route.Owner == nil || evidence.Route.Owner.PID != 30 || evidence.Reason != "automatic" {
			t.Fatal(hidden, evidence, err)
		}
		alone := func(pid int) (Process, error) {
			if pid == 10 {
				return Process{PID: 10, Parent: 40, Session: 1, Start: 10, Name: "uio"}, nil
			}
			return hiding(pid)
		}
		if evidence, err := probeRouting(readBootID, alone, 10, "uio", "private", false); err != nil || evidence.Route.Key != "private" {
			t.Fatal("an explicit key must apply when the walk ends early:", hidden, evidence, err)
		}
	}
	if evidence, err := probeRouting(readBootID, func(pid int) (Process, error) {
		if pid == 40 {
			return Process{}, errors.New("unreadable")
		}
		return processes[pid], nil
	}, 10, "uio", "", false); err == nil || evidence.Reason != "ancestor_unverifiable" {
		t.Fatal("another failure must still stop routing:", evidence, err)
	}
	calls := 0
	changed := func(pid int) (Process, error) {
		process := processes[pid]
		if pid == 30 {
			calls++
			if calls == 2 {
				process.Start++
			}
		}
		return process, nil
	}
	if evidence, err := probeRouting(readBootID, changed, 10, "uio", "", false); err == nil || evidence.Reason != "owner_changed" {
		t.Fatal(evidence, err)
	}
	processes[30] = Process{PID: 30, Parent: 20, Session: 1, Start: 30, Name: "zsh"}
	if evidence, err := probeRouting(readBootID, inspect, 10, "uio", "", false); err == nil || evidence.Reason != "ancestry_cycle" {
		t.Fatal(evidence, err)
	}
	deep := func(pid int) (Process, error) {
		return Process{PID: pid, Parent: pid + 1, Start: int64(pid), Session: 1, Name: "helper"}, nil
	}
	if evidence, err := probeRouting(readBootID, deep, 10, "uio", "", false); err == nil || evidence.Reason != "ancestry_limit" || evidence.Ancestors != 256 {
		t.Fatal(evidence, err)
	}
}

// BenchmarkRoutingProbe measures the ancestry walk at three depths, because every command pays for this probe once at startup.
func BenchmarkRoutingProbe(b *testing.B) {
	for _, depth := range []int{1, 16, 256} {
		b.Run(fmt.Sprint(depth), func(b *testing.B) {
			inspect := func(pid int) (Process, error) {
				parent, name := pid+1, "helper"
				if pid == depth+1 {
					parent = 0
					name = "bash"
				}
				return Process{PID: pid, Parent: parent, Session: 1, Start: int64(pid), Name: name}, nil
			}
			readBootID := func() (string, error) { return "fixture", nil }
			b.ReportAllocs()
			for b.Loop() {
				if _, err := probeRouting(readBootID, inspect, 1, "uio", "", false); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
