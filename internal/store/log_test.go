package store

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// logBytes returns the content of the write-ahead log in directory, or nothing when the file does not exist.
func logBytes(t *testing.T, directory string) []byte {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(directory, "uio.db-wal"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return content
}

// openForLeave opens a store whose connection is closed at the end of the test, because Leave keeps it open.
func openForLeave(t *testing.T, directory string) *Store {
	t.Helper()
	store, err := Open(context.Background(), directory, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// writeMeta stores value in a transaction, so the log holds a page with it. With removed set, the same transaction marks the log as one that holds removed text.
func writeMeta(t *testing.T, store *Store, value string, removed bool) {
	t.Helper()
	ctx := context.Background()
	err := store.transaction(ctx, func(connection *sql.Conn) error {
		if _, err := connection.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES ('probe',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, value); err != nil || !removed {
			return err
		}
		return markRemovedText(ctx, connection)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// marked reports whether the database says that its log holds removed text.
func marked(t *testing.T, store *Store) (found bool) {
	t.Helper()
	if err := store.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM meta WHERE key=?)`, removedTextKey).Scan(&found); err != nil {
		t.Fatal(err)
	}
	return found
}

// TestLeaveKeepsTheLog checks that a process that leaves the store copies nothing into the database file, and that the next open reads what it committed.
func TestLeaveKeepsTheLog(t *testing.T) {
	directory := privateDirectory(t)
	store := openForLeave(t, directory)
	writeMeta(t, store, "kept in the log", false)
	if err := store.Leave(); err != nil {
		t.Fatal(err)
	}
	database, err := os.ReadFile(filepath.Join(directory, "uio.db"))
	if err != nil || bytes.Contains(database, []byte("kept in the log")) || !bytes.Contains(logBytes(t, directory), []byte("kept in the log")) {
		t.Fatal("leaving the store copied the log into the database", err)
	}
	var value string
	if err := openForLeave(t, directory).DB.QueryRow(`SELECT value FROM meta WHERE key='probe'`).Scan(&value); err != nil || value != "kept in the log" {
		t.Fatal(value, err)
	}
}

// TestLeaveEmptiesALogWithRemovedText checks that the mark of a removal makes the next process that leaves empty the log and clear the mark, also when the process that removed the text never got to it.
func TestLeaveEmptiesALogWithRemovedText(t *testing.T) {
	directory := privateDirectory(t)
	store := openForLeave(t, directory)
	writeMeta(t, store, "REMOVED-TEXT", false)
	writeMeta(t, store, "replaced", true)
	if !bytes.Contains(logBytes(t, directory), []byte("REMOVED-TEXT")) {
		t.Fatal("the log does not hold the removed text, so the test proves nothing")
	}
	next := openForLeave(t, directory)
	if err := next.Leave(); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(logBytes(t, directory), []byte("REMOVED-TEXT")) || marked(t, next) {
		t.Fatal("the removed text or its mark is still there")
	}
}

// TestLeaveKeepsTheMarkUnderAReader checks that a reader that blocks the checkpoint leaves the mark in place, so that a later process empties the log.
func TestLeaveKeepsTheMarkUnderAReader(t *testing.T) {
	directory := privateDirectory(t)
	store := openForLeave(t, directory)
	writeMeta(t, store, "REMOVED-TEXT", false)
	reader, err := openForLeave(t, directory).DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err = reader.QueryRow(`SELECT count(*) FROM meta`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	writeMeta(t, store, "replaced", true)
	if err = store.Leave(); err != nil || !marked(t, store) {
		t.Fatal("the mark is gone while the log still holds the text", err)
	}
	if err = reader.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err = store.Leave(); err != nil || marked(t, store) || bytes.Contains(logBytes(t, directory), []byte("REMOVED-TEXT")) {
		t.Fatal("the log was not emptied after the reader ended", err)
	}
}

// TestRemovalsMarkTheLog checks that every removal outside a purge also makes the log empty itself, and that a pass that a reader blocks leaves a mark when it removed nothing.
func TestRemovalsMarkTheLog(t *testing.T) {
	ctx := context.Background()
	for name, remove := range map[string]func(*testing.T, *Store){
		"trust": func(t *testing.T, store *Store) {
			if err := store.Untrust(ctx, "/clients/secret-name"); err != nil {
				t.Fatal(err)
			}
		},
		"sandbox folders": func(t *testing.T, store *Store) {
			if err := store.ForgetSandboxFolders(ctx, []string{"/clients/secret-name"}); err != nil {
				t.Fatal(err)
			}
		},
		"usage": func(t *testing.T, store *Store) {
			if _, err := store.DB.Exec(`INSERT INTO provider_requests(provider,model,project,status,started_at_ms) VALUES ('fake','echo','/clients/secret-name','completed',1)`); err != nil {
				t.Fatal(err)
			}
			maintenance, err := store.Maintenance(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = maintenance.Close() }()
			if removed, err := maintenance.RemoveUsage(ctx, 2, false); err != nil || removed != 1 {
				t.Fatal(removed, err)
			}
		},
		"blocked pass": func(t *testing.T, store *Store) {
			writeMeta(t, store, "before the reader", false)
			reader, err := openForLeave(t, store.directory).DB.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = reader.Rollback() }()
			var count int
			if err = reader.QueryRow(`SELECT count(*) FROM meta`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			writeMeta(t, store, "after the reader", false)
			maintenance, err := store.Maintenance(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = maintenance.Close() }()
			if pending, err := maintenance.ReclaimSpace(ctx, 16, false); err != nil || !pending {
				t.Fatal("the reader did not block the pass", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := openForLeave(t, privateDirectory(t))
			remove(t, store)
			if !marked(t, store) {
				t.Fatal("the removal left no mark")
			}
		})
	}
}

// TestLeaveClosesALargeLog checks that a log that one large change filled does not keep its size.
func TestLeaveClosesALargeLog(t *testing.T) {
	directory := privateDirectory(t)
	store := openForLeave(t, directory)
	writeMeta(t, store, strings.Repeat("x", largestKeptPages*pageSize), false)
	if len(logBytes(t, directory)) <= largestKeptPages*pageSize {
		t.Fatal("the log is too small for this test")
	}
	if err := store.Leave(); err != nil || len(logBytes(t, directory)) != 0 {
		t.Fatal("a large log stayed", err)
	}
}
