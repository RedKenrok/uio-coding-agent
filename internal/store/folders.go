package store

import (
	"context"
	"database/sql"
	"slices"
)

// RecordSandboxFolders remembers the resolved folders that the commands of a run can change. Most runs work in a known folder, so nothing is written when all of them are known.
func (store *Store) RecordSandboxFolders(ctx context.Context, folders []string) error {
	known, err := store.SandboxFolders(ctx)
	if err != nil {
		return err
	}
	added := slices.DeleteFunc(slices.Clone(folders), func(folder string) bool { return slices.Contains(known, folder) })
	if len(added) == 0 {
		return nil
	}
	return store.transaction(ctx, func(connection *sql.Conn) error {
		for _, folder := range added {
			if _, err := connection.ExecContext(ctx, `INSERT OR IGNORE INTO sandbox_folders(path,recorded_at_ms) VALUES (?,?)`, folder, now()); err != nil {
				return err
			}
		}
		return nil
	})
}

// SandboxFolders lists every folder that sandboxed commands could change in some run. A read-only connection can meet a database that is not upgraded yet, which has no such list.
func (store *Store) SandboxFolders(ctx context.Context) ([]string, error) {
	var tables int
	if err := store.DB.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='sandbox_folders'`).Scan(&tables); err != nil || tables == 0 {
		return nil, err
	}
	return queryAll(ctx, store.DB, `SELECT path FROM sandbox_folders ORDER BY path`, scanString)
}

// ForgetSandboxFolders removes folders from the list, when they no longer exist.
func (store *Store) ForgetSandboxFolders(ctx context.Context, folders []string) error {
	if len(folders) == 0 {
		return nil
	}
	return store.transaction(ctx, func(connection *sql.Conn) error {
		for _, folder := range folders {
			if _, err := connection.ExecContext(ctx, `DELETE FROM sandbox_folders WHERE path=?`, folder); err != nil {
				return err
			}
		}
		return markRemovedText(ctx, connection)
	})
}
