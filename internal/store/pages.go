package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"

	"golang.org/x/sys/unix"
)

// pageSize is the size in bytes of a database page. SQLite writes whole pages, and a commit of uio changes a few bytes in many tables and indexes, so a small page saves most of the bytes written. SQLite's default is 4,096.
const pageSize = 1024

// SmallPages rewrites a database that an older uio created with larger pages, and does nothing when the pages are small already. SQLite can only change the page size while no other connection is open, so the rewrite is skipped when another uio runs, and a later upgrade or uio cleanup tries again. Every uio can read both sizes.
func (store *Store) SmallPages(ctx context.Context) error {
	connection, err := store.DB.Conn(ctx)
	if err != nil {
		return err
	}
	// The operation's result is already determined; giving the connection back to the pool is cleanup only.
	defer func() { _ = connection.Close() }()
	return smallPages(ctx, connection, store.directory)
}

// smallPages is SmallPages on one connection. The rewrite is atomic: SQLite keeps the old pages in a rollback journal until it ends, and after a crash the next open restores them.
func smallPages(ctx context.Context, connection *sql.Conn, directory string) (err error) {
	var pages, size int64
	if err = connection.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&size); err != nil || size == pageSize {
		return err
	}
	if err = connection.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pages); err != nil {
		return err
	}
	// VACUUM writes a temporary copy and the rollback journal, each up to the size of the database.
	if free, known := freeSpace(directory); known && free < uint64(2*pages*size) {
		return nil
	}
	var previous int
	if err = connection.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&previous); err != nil {
		return err
	}
	if _, err = connection.ExecContext(ctx, fmt.Sprintf(`PRAGMA busy_timeout=%d`, requestedWait.Milliseconds())); err != nil {
		return err
	}
	defer func() {
		// The next open turns the write-ahead log on again if this fails.
		_, _ = connection.ExecContext(context.Background(), fmt.Sprintf(`PRAGMA busy_timeout=%d`, previous))
		_, _ = connection.ExecContext(context.Background(), `PRAGMA journal_mode=WAL`)
	}()
	// The page size cannot change in WAL mode, and leaving that mode needs the database for this connection alone.
	var mode string
	if err = connection.QueryRowContext(ctx, `PRAGMA journal_mode=DELETE`).Scan(&mode); IsDatabaseBusy(err) {
		return nil
	}
	if err != nil || mode != "delete" {
		return err
	}
	if _, err = connection.ExecContext(ctx, fmt.Sprintf(`PRAGMA page_size=%d`, pageSize)); err != nil {
		return err
	}
	if _, err = connection.ExecContext(ctx, `VACUUM`); IsDatabaseBusy(err) {
		return nil
	}
	return err
}

// restoreInterrupted finishes what a crash during a rewrite left: it puts the pages from the rollback journal back. Only a connection that can write can do that, so a read-only open calls this first. Without a journal it does nothing.
func restoreInterrupted(ctx context.Context, path string) error {
	info, err := os.Lstat(path + "-journal")
	if os.IsNotExist(err) || err == nil && info.Size() == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	if err = securePath(path+"-journal", 0600, false); err != nil {
		return err
	}
	location := url.URL{Scheme: "file", Path: path}
	database, err := sql.Open("sqlite3", location.String()+"?mode=rw&_busy_timeout=5000&_synchronous=FULL&_secure_delete=on")
	if err != nil {
		return err
	}
	// The first read restores the pages.
	var version int
	err = database.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version)
	return errors.Join(err, database.Close())
}

// freeSpace is the free disk space in bytes that the user can write in directory. known is false when the system does not tell.
func freeSpace(directory string) (free uint64, known bool) {
	var disk unix.Statfs_t
	if err := unix.Statfs(directory, &disk); err != nil {
		return 0, false
	}
	return uint64(disk.Bavail) * uint64(disk.Bsize), true
}
