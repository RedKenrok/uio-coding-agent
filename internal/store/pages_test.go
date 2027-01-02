package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/buildinfo"
)

// pageSizeOf reads the page size of an open database.
func pageSizeOf(t *testing.T, database *sql.DB) (size int) {
	t.Helper()
	if err := database.QueryRow(`PRAGMA page_size`).Scan(&size); err != nil {
		t.Fatal(err)
	}
	return size
}

// largePages creates a database of this schema with the pages of an older uio, holding one meta row, and returns its directory.
func largePages(t *testing.T) string {
	t.Helper()
	directory := privateDirectory(t)
	path := filepath.Join(directory, "uio.db")
	database, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	database.SetMaxOpenConns(1)
	for _, statement := range []string{`PRAGMA page_size=4096`, `PRAGMA auto_vacuum=INCREMENTAL`, `PRAGMA journal_mode=WAL`, schema, `INSERT INTO meta(key,value) VALUES ('probe','kept')`} {
		if _, err = database.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	connection, err := database.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err = writeVersions(context.Background(), connection); err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing these handles is cleanup only.
	_ = connection.Close()
	_ = database.Close()
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	return directory
}

// TestSmallPagesRewritesTheDatabase checks that the rewrite changes only the page size: the data, the incremental vacuum, the write-ahead log and the foreign keys stay.
func TestSmallPagesRewritesTheDatabase(t *testing.T) {
	ctx := context.Background()
	store := openForLeave(t, largePages(t))
	if size := pageSizeOf(t, store.DB); size != 4096 {
		t.Fatal("the test database has pages of", size)
	}
	if err := store.SmallPages(ctx); err != nil {
		t.Fatal(err)
	}
	var value, mode, integrity string
	var vacuum, foreignKeys, timeout int
	for query, target := range map[string]any{`SELECT value FROM meta WHERE key='probe'`: &value, `PRAGMA journal_mode`: &mode, `PRAGMA integrity_check`: &integrity, `PRAGMA auto_vacuum`: &vacuum, `PRAGMA foreign_keys`: &foreignKeys, `PRAGMA busy_timeout`: &timeout} {
		if err := store.DB.QueryRow(query).Scan(target); err != nil {
			t.Fatal(query, err)
		}
	}
	if size := pageSizeOf(t, store.DB); size != pageSize || value != "kept" || mode != "wal" || integrity != "ok" || vacuum != 2 || foreignKeys != 1 || timeout != 5000 {
		t.Fatal(size, value, mode, integrity, vacuum, foreignKeys, timeout)
	}
}

// TestInterruptedRewriteIsRestored checks that both kinds of open recover a database whose process died while it was overwriting pages under a rollback journal.
func TestInterruptedRewriteIsRestored(t *testing.T) {
	ctx := context.Background()
	source := largePages(t)
	database, err := sql.Open("sqlite3", filepath.Join(source, "uio.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	database.SetMaxOpenConns(1)
	// A tiny cache makes SQLite write changed pages before the commit, as a large VACUUM does.
	for _, statement := range []string{`PRAGMA journal_mode=DELETE`, `WITH RECURSIVE counter(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM counter WHERE n<200) INSERT INTO meta(key,value) SELECT 'row'||n,hex(zeroblob(500)) FROM counter`, `PRAGMA cache_size=1`, `BEGIN`, `UPDATE meta SET value='overwritten'`} {
		if _, err = database.Exec(statement); err != nil {
			t.Fatal(statement, err)
		}
	}
	for name, open := range map[string]func(context.Context, string, Options) (*Store, error){"for writing": Open, "read-only": OpenRead} {
		t.Run(name, func(t *testing.T) {
			directory := privateDirectory(t)
			for _, suffix := range []string{"", "-journal"} {
				content, err := os.ReadFile(filepath.Join(source, "uio.db"+suffix))
				if err != nil {
					t.Fatal(err)
				}
				if suffix == "" && !bytes.Contains(content, []byte("overwritten")) {
					t.Fatal("no page was overwritten, so the test proves nothing")
				}
				if err = os.WriteFile(filepath.Join(directory, "uio.db"+suffix), content, 0600); err != nil {
					t.Fatal(err)
				}
			}
			store, err := open(ctx, directory, testOptions())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = store.Close() }()
			var value string
			if err = store.DB.QueryRow(`SELECT value FROM meta WHERE key='probe'`).Scan(&value); err != nil || value != "kept" {
				t.Fatal(value, err)
			}
		})
	}
}

// TestUpgradeCopyHasItsNameBeforeTheRewrite checks that an upgrade that stops before it rewrites the pages leaves its copy under the documented name.
func TestUpgradeCopyHasItsNameBeforeTheRewrite(t *testing.T) {
	directory := largePages(t)
	current := buildinfo.Schema
	playVersion(t, current+1, []migration{{Version: current + 1, Apply: func(context.Context, *sql.Conn) error { return nil }}})
	options := testOptions()
	options.Pause = func(_ context.Context, name string) error {
		if name == "before_page_rewrite" {
			return errors.New("stopped before the rewrite")
		}
		return nil
	}
	if _, err := Open(context.Background(), directory, options); err == nil {
		t.Fatal("the upgrade did not stop")
	}
	if _, err := os.Stat(filepath.Join(directory, fmt.Sprintf("uio.db.before-v%d", current))); err != nil {
		t.Fatal(err)
	}
}

// TestSmallPagesWaitsForOtherProcesses checks that the rewrite leaves a database alone that another connection has open, and that both can still use it.
func TestSmallPagesWaitsForOtherProcesses(t *testing.T) {
	directory := largePages(t)
	store, other := openForLeave(t, directory), openForLeave(t, directory)
	if err := store.SmallPages(context.Background()); err != nil {
		t.Fatal(err)
	}
	if size := pageSizeOf(t, store.DB); size != 4096 {
		t.Fatal("the pages changed under another connection", size)
	}
	writeMeta(t, other, "written by the other", false)
	writeMeta(t, store, "written after the attempt", false)
	var mode string
	if err := other.DB.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Fatal(mode, err)
	}
}
