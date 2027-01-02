package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
)

// Trusted reports whether path lies inside a trusted directory. Symbolic links are resolved first, so a link cannot place an untrusted directory under a trusted one.
func (store *Store) Trusted(ctx context.Context, path string) (bool, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false, err
	}
	paths, err := queryAll(ctx, store.DB, `SELECT path FROM trusted_dirs`, scanString)
	if err != nil {
		return false, err
	}
	for _, trustedPath := range paths {
		relativePath, err := filepath.Rel(trustedPath, resolved)
		if err == nil && relativePath != ".." && !strings.HasPrefix(relativePath, ".."+string(filepath.Separator)) {
			return true, nil
		}
	}
	return false, nil
}

// Trust records the resolved path as a trusted directory.
func (store *Store) Trust(ctx context.Context, path string) error {
	trustedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	_, err = store.DB.ExecContext(ctx, `INSERT OR IGNORE INTO trusted_dirs(path,trusted_at_ms) VALUES (?,?)`, trustedPath, now())
	return err
}

// TrustedSettings reports whether the user confirmed the settings file at path with content of the given SHA-256. The path is resolved first, like a directory's.
func (store *Store) TrustedSettings(ctx context.Context, path, hash string) (bool, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false, err
	}
	hashes, err := queryAll(ctx, store.DB, `SELECT sha256 FROM trusted_settings WHERE path=?`, scanString, resolved)
	return len(hashes) == 1 && hashes[0] == hash, err
}

// TrustSettings records the settings file at path as trusted with content of the given SHA-256, replacing the hash of an earlier confirmation.
func (store *Store) TrustSettings(ctx context.Context, path, hash string) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	_, err = store.DB.ExecContext(ctx, `INSERT INTO trusted_settings(path,sha256,trusted_at_ms) VALUES (?,?,?) ON CONFLICT(path) DO UPDATE SET sha256=excluded.sha256, trusted_at_ms=excluded.trusted_at_ms`, resolved, hash, now())
	return err
}

// Untrust removes a directory from the trusted list, together with the settings files below it, atomically inside a transaction so trusting the directory again shows those files again. The path may no longer exist, so it falls back to the absolute path when it cannot be resolved.
func (store *Store) Untrust(ctx context.Context, path string) error {
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(absolutePath); err == nil {
		absolutePath = resolved
	}
	prefix := strings.TrimSuffix(absolutePath, "/") + "/"
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if _, err := connection.ExecContext(ctx, `DELETE FROM trusted_dirs WHERE path=?`, absolutePath); err != nil {
			return err
		}
		// substr compares a plain prefix; LIKE would treat _ and % in the path as wildcards.
		if _, err := connection.ExecContext(ctx, `DELETE FROM trusted_settings WHERE path=? OR substr(path,1,length(?))=?`, absolutePath, prefix, prefix); err != nil {
			return err
		}
		return markRemovedText(ctx, connection)
	})
}

// TrustedDirs lists every trusted directory in path order.
func (store *Store) TrustedDirs(ctx context.Context) ([]string, error) {
	paths, err := queryAll(ctx, store.DB, `SELECT path FROM trusted_dirs ORDER BY path`, scanString)
	if paths == nil && err == nil {
		// The trusted list reports an empty array, not null.
		paths = []string{}
	}
	return paths, err
}
