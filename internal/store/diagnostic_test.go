package store

import (
	"context"
	"database/sql"
	"testing"

	sqlite3 "github.com/mattn/go-sqlite3"
)

// TestDiskFullRollsBack checks that a full database is classified as FaultFull, that the failed transaction leaves nothing behind and that the connection keeps working afterwards.
func TestDiskFullRollsBack(t *testing.T) {
	store, _, _ := setup(t)
	// A page ceiling exercises SQLite's real full-storage failure without filling the developer's disk.
	if _, err := store.DB.Exec(`PRAGMA max_page_count=1`); err != nil {
		t.Fatal(err)
	}
	err := store.transaction(context.Background(), func(connection *sql.Conn) error {
		_, err := connection.ExecContext(context.Background(), `INSERT INTO meta VALUES ('full',zeroblob(1048576))`)
		return err
	})
	if err == nil || Classify(err) != FaultFull {
		t.Fatal(err)
	}
	var count int
	if err := store.DB.QueryRow(`SELECT count(*) FROM meta WHERE key='full'`).Scan(&count); err != nil || count != 0 {
		t.Fatal(count, err)
	}
	if _, err := store.DB.Exec(`INSERT INTO meta VALUES ('after','recovered')`); err != nil {
		t.Fatal("connection could not recover after rollback", err)
	}
}

// TestCorruptionDiagnostics checks that SQLite corruption and not-a-database errors are classified as FaultCorrupt.
func TestCorruptionDiagnostics(t *testing.T) {
	for _, code := range []sqlite3.ErrNo{sqlite3.ErrCorrupt, sqlite3.ErrNotADB} {
		if got := Classify(sqlite3.Error{Code: code}); got != FaultCorrupt {
			t.Fatal(got)
		}
	}
}
