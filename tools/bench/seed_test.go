package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/prompt"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// TestClosedSeedRejectsLiveOwnerLease checks that a seed database still owned by a live process is refused, because copying it would restore a conversation that another process may still write to.
func TestClosedSeedRejectsLiveOwnerLease(t *testing.T) {
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	conversationStore, err := store.Open(ctx, directory, store.Options{Prompt: prompt.Contract(8), Processes: procinfo.System{}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conversationStore.Close() }()
	conversation, err := conversationStore.Select(ctx, procinfo.Route{Key: "seed"}, store.Selection{}, true)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "uio.db")
	before, err := inspectClosedSeed(path)
	if err != nil || before.Runs != 0 || before.DatabaseBytes == 0 {
		t.Fatal(before, err)
	}
	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := conversationStore.Acquire(ctx, conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inspectClosedSeed(path); err == nil || !strings.Contains(err.Error(), "live leases") {
		t.Fatal("live seed accepted", err)
	}
	if err := conversationStore.Release(ctx, run); err != nil {
		t.Fatal(err)
	}
	if _, err := inspectClosedSeed(path); err != nil {
		t.Fatal(err)
	}
}
