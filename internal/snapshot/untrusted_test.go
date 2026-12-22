package snapshot

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
)

// TestSnapshotStartsNoProjectProgram protects the user when uio runs Git itself: snapshots read the project's repository outside the sandbox, and its configuration can name a file system monitor and hooks, which Git would start.
func TestSnapshotStartsNoProjectProgram(t *testing.T) {
	project, marker := t.TempDir(), filepath.Join(t.TempDir(), "started")
	program := filepath.Join(project, "monitor.sh")
	if err := os.WriteFile(program, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, arguments := range [][]string{{"init", "-q"}, {"add", "monitor.sh"}, {"config", "core.fsmonitor", program}, {"config", "core.hooksPath", project}} {
		command := exec.Command("git", arguments...)
		command.Dir = project
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", arguments, err, output)
		}
	}
	store, err := Open(context.Background(), t.TempDir(), project, sandbox.Hidden{Builtin: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, side := range []string{"before", "after"} {
		if _, err = store.Take(context.Background(), "run", side); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a snapshot started the program that the project's Git configuration names")
	}
}
