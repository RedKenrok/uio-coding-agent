package usecase

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// TestCleanupDatabaseContentionIsBusy protects the exit code of cleanup when another connection holds the write lock: the user must see a "busy, retry later" result, not a generic failure.
func TestCleanupDatabaseContentionIsBusy(t *testing.T) {
	dependencies, _ := testDependencies(t)
	ctx := context.Background()
	var sequence int
	var name, path string
	if err := dependencies.Store.DB.QueryRowContext(ctx, "PRAGMA database_list").Scan(&sequence, &name, &path); err != nil {
		t.Fatal(err)
	}
	writer, err := store.Open(ctx, filepath.Dir(path), testStoreOptions())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	connection, err := writer.DB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connection.Close() }()
	if _, err := connection.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = connection.ExecContext(ctx, "ROLLBACK") }()
	// Cleanup uses its own short-timeout connection; a writer must not turn contention into failure.
	err = Cleanup(ctx, dependencies, false, nil, false)
	var exitError *exitcode.Error
	if !errors.As(err, &exitError) || exitError.Code != core.ExitBusy || !store.IsDatabaseBusy(err) {
		t.Fatalf("want busy with SQLite cause, got %v", err)
	}
}
