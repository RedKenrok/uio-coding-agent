package main

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// launcherReport runs the compiled launcher and returns its stdout fields and the wait RSS it reports for its direct child on stderr.
func launcherReport(t *testing.T, launcher string, arguments ...string) ([]int64, int64) {
	t.Helper()
	command := exec.Command(launcher, append([]string{launcher}, arguments...)...)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		t.Fatal(err, stderr.String())
	}
	var own []int64
	for _, field := range strings.Fields(stdout.String()) {
		value, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		own = append(own, value)
	}
	parent, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(stderr.String(), "uio: launcher child maxrss: ")), 10, 64)
	if err != nil {
		t.Fatal(err, stderr.String())
	}
	return own, parent
}

// The memory metric relies on the launcher being a fresh tiny process: a child forked directly from the recorder would inherit the recorder's high-water mark. A large touched heap in this test process must therefore not appear in any launcher report.
func TestLauncherExcludesRecorderHeap(t *testing.T) {
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("C compiler unavailable")
	}
	launcher := filepath.Join(t.TempDir(), "bench-launcher")
	if output, err := exec.Command(compiler, "-O2", "-o", launcher, "../bench-launcher/main.c").CombinedOutput(); err != nil {
		t.Fatalf("compile launcher: %v: %s", err, output)
	}
	balloon := make([]byte, 256<<20)
	for i := 0; i < len(balloon); i += 4096 {
		balloon[i] = 1
	}
	for _, megabytes := range []int64{8, 64, 8} {
		// The waiting parent also counts pages the child touches while it starts and exits, which can add a few hundred KiB, so the gap may reach 1 MiB.
		own, parent := launcherReport(t, launcher, "--allocate", strconv.FormatInt(megabytes, 10))
		if len(own) != 1 || parent < own[0] || parent-own[0] > 1<<20 || parent < megabytes<<20 || parent > (megabytes+16)<<20 {
			t.Fatal("memory attribution", megabytes, own, parent)
		}
	}
	// A reaped descendant may raise the launcher's wait RSS but not the child's own report.
	own, parent := launcherReport(t, launcher, "--allocate-descendant", "8", "64")
	if len(own) != 2 || own[0] < 8<<20 || own[0] > 24<<20 || own[1] < 64<<20 || own[1] > 96<<20 || parent < own[0] {
		t.Fatal("descendant attribution", own, parent)
	}
	runtime.KeepAlive(balloon)
}
