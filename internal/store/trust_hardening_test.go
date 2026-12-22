package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestUntrustAtomicAndRootPrefix verifies that Untrust handles "/", nested paths, sibling shared prefixes, and rolls back both deletions if the second DELETE fails.
func TestUntrustAtomicAndRootPrefix(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "data"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	// Root "/" must untrust every nested trusted_settings entry.
	if err := store.Trust(ctx, "/"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.ExecContext(ctx, `INSERT INTO trusted_settings(path,sha256,trusted_at_ms) VALUES ('/etc/uio.toml','h1',1),('/var/uio.toml','h2',1)`); err != nil {
		t.Fatal(err)
	}
	if err := store.Untrust(ctx, "/"); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := store.DB.QueryRowContext(ctx, `SELECT count(*) FROM trusted_settings`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("Untrust('/') left %d trusted_settings rows (err=%v)", remaining, err)
	}

	// Sibling paths with shared prefixes must stay untouched.
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(base, "app")
	sibling := filepath.Join(base, "app-sibling")
	for _, folder := range []string{project, sibling} {
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := store.Trust(ctx, folder); err != nil {
			t.Fatal(err)
		}
	}
	projectSettings := filepath.Join(project, ".agents", "uio.toml")
	siblingSettings := filepath.Join(sibling, ".agents", "uio.toml")
	if _, err := store.DB.ExecContext(ctx, `INSERT INTO trusted_settings(path,sha256,trusted_at_ms) VALUES (?,'h1',1),(?,'h2',1)`, projectSettings, siblingSettings); err != nil {
		t.Fatal(err)
	}

	// Inject a failure on the second deletion (trusted_settings) to prove Untrust rolls back trusted_dirs too.
	if _, err := store.DB.ExecContext(ctx, `CREATE TRIGGER fail_settings_delete BEFORE DELETE ON trusted_settings BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	if err := store.Untrust(ctx, project); err == nil {
		t.Fatal("expected injected trigger error")
	}
	var dirCount, settingsCount int
	if err := store.DB.QueryRowContext(ctx, `SELECT count(*) FROM trusted_dirs WHERE path=?`, project).Scan(&dirCount); err != nil || dirCount != 1 {
		t.Fatalf("trusted_dirs row was not rolled back: count=%d err=%v", dirCount, err)
	}
	if err := store.DB.QueryRowContext(ctx, `SELECT count(*) FROM trusted_settings WHERE path=?`, projectSettings).Scan(&settingsCount); err != nil || settingsCount != 1 {
		t.Fatalf("trusted_settings row missing after rollback: count=%d err=%v", settingsCount, err)
	}

	// Removing the trigger lets a retry clear both rows cleanly while preserving sibling.
	if _, err := store.DB.ExecContext(ctx, `DROP TRIGGER fail_settings_delete`); err != nil {
		t.Fatal(err)
	}
	if err := store.Untrust(ctx, project); err != nil {
		t.Fatal(err)
	}
	if err := store.DB.QueryRowContext(ctx, `SELECT count(*) FROM trusted_dirs WHERE path=?`, project).Scan(&dirCount); err != nil || dirCount != 0 {
		t.Fatalf("trusted_dirs row still present after retry: %d %v", dirCount, err)
	}
	if err := store.DB.QueryRowContext(ctx, `SELECT count(*) FROM trusted_settings WHERE path=?`, projectSettings).Scan(&settingsCount); err != nil || settingsCount != 0 {
		t.Fatalf("trusted_settings row still present after retry: %d %v", settingsCount, err)
	}
	if err := store.DB.QueryRowContext(ctx, `SELECT count(*) FROM trusted_settings WHERE path=?`, siblingSettings).Scan(&settingsCount); err != nil || settingsCount != 1 {
		t.Fatalf("sibling trusted_settings row was unexpectedly removed: %d %v", settingsCount, err)
	}
}
