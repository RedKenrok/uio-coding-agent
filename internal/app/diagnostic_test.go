package app

import (
	"strings"
	"testing"

	sqlite3 "github.com/mattn/go-sqlite3"
)

// TestStorageDiagnostics protects the recovery advice for each class of database failure, so a corrupt or full database always tells the user how to proceed without deleting data.
func TestStorageDiagnostics(t *testing.T) {
	for code, expected := range map[sqlite3.ErrNo]string{sqlite3.ErrCorrupt: "restore a verified backup", sqlite3.ErrNotADB: "restore a verified backup", sqlite3.ErrFull: "storage is full", sqlite3.ErrIoErr: "preserve the database and WAL"} {
		if got := diagnostic(sqlite3.Error{Code: code}); !strings.Contains(got, expected) {
			t.Fatal(code, got)
		}
	}
}
