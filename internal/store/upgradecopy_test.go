package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestExpireUpgradeCopies protects the disk space an upgrade leaves behind: the copy of the last upgrade stays for UpgradeCopyAge so the user can go back, then cleanup removes it, and a copy an interrupted upgrade was still writing goes after a day. A dry run removes nothing.
func TestExpireUpgradeCopies(t *testing.T) {
	directory := privateDirectory(t)
	store, err := Open(context.Background(), directory, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = store.Close() }()
	now := time.Now()
	write := func(name string, age time.Duration) string {
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, []byte("copy"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
		return path
	}
	if store.ExpireUpgradeCopies(now, false) != nil {
		t.Fatal("a data directory without an upgrade reported a copy")
	}
	recent := write("uio.db.before-v27", time.Hour)
	unfinished := write("uio.db.before-v27.123-456", 2*unfinishedCopyAge)
	running := write("uio.db.before-v27.124-457", time.Minute)
	kept := store.ExpireUpgradeCopies(now, false)
	if kept == nil || kept.Removed || kept.Path != recent || kept.Bytes != 4 {
		t.Fatal(kept)
	}
	if _, err := os.Stat(unfinished); !os.IsNotExist(err) {
		t.Fatal("the copy of an interrupted upgrade was kept", err)
	}
	if _, err := os.Stat(running); err != nil {
		t.Fatal("the copy of an upgrade that may still run was removed", err)
	}
	later := now.Add(UpgradeCopyAge + time.Hour)
	if dry := store.ExpireUpgradeCopies(later, true); dry == nil || !dry.Removed {
		t.Fatal(dry)
	}
	if _, err := os.Stat(recent); err != nil {
		t.Fatal("a dry run removed the copy", err)
	}
	if removed := store.ExpireUpgradeCopies(later, false); removed == nil || !removed.Removed {
		t.Fatal(removed)
	}
	if _, err := os.Stat(recent); !os.IsNotExist(err) {
		t.Fatal("an expired copy was kept", err)
	}
}

// TestUpgradeSpace protects the free space an upgrade asks for: the copy alone for additive steps, and room for a rebuilt table when a pending step rebuilds one.
func TestUpgradeSpace(t *testing.T) {
	saved, savedSchema := migrations, supportedSchema
	defer func() { migrations, supportedSchema = saved, savedSchema }()
	migrations = []migration{{Version: 28}, {Version: 29, Rebuild: true}, {Version: 30}}
	supportedSchema = 30
	if got := upgradeSpace(29, 100); got != 100 {
		t.Fatal("an additive step asked for", got)
	}
	if got := upgradeSpace(27, 100); got != 400 {
		t.Fatal("a pending rebuild asked for", got)
	}
}
