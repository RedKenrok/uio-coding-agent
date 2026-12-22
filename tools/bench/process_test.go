package main

import (
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/measure"
)

// TestProcessEdges protects the startup and exit edge calculation, including the case where the child reported no start time.
func TestProcessEdges(t *testing.T) {
	launched := time.Unix(100, 0)
	report := &measure.Report{StartUnixNS: launched.Add(7 * time.Millisecond).UnixNano(), Events: []measure.Event{{Stage: "invocation_complete", StartNS: int64(10 * time.Millisecond)}}}
	startup, exit := processEdges(report, launched, 20)
	if startup == nil || exit == nil || *startup != 7 || *exit != 3 {
		t.Fatal(startup, exit)
	}
	if startup, exit = processEdges(&measure.Report{}, launched, 20); startup != nil || exit != nil {
		t.Fatal("a report without a start time has no edges")
	}
}

// TestPackageInit checks that GODEBUG inittrace lines are summed into init time, and that output without such lines reports no init time.
func TestPackageInit(t *testing.T) {
	stderr := []byte("init internal/bytealg @0.004 ms, 0 ms clock, 0 bytes, 0 allocs\ninit github.com/RedKenrok/uio-coding-agent/internal/output @1.5 ms, 0.25 ms clock, 1024 bytes, 12 allocs\nuio: local preparation: 7.0 ms (request ready)\n")
	total, end := packageInit(stderr)
	if total == nil || *total != 0.25 || *end != 1.75 {
		t.Fatal(total, end)
	}
	if total, _ = packageInit([]byte("uio: done\n")); total != nil {
		t.Fatal("no inittrace lines means no init time")
	}
}
