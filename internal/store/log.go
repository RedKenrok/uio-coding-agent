package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// largestKeptPages is the number of pages up to which Leave keeps the write-ahead log. SQLite copies the log into the database at 1,000 pages and then writes it from the start again, so in normal use the file stays at about half of this. Only one large change, such as an upgrade or an attachment, makes it longer.
const largestKeptPages = 2000

// removedTextKey is the meta row that says that the write-ahead log can still hold text that was removed from the database. A removal writes it in its own transaction, so it also survives a crash.
const removedTextKey = "log_holds_removed_text"

// markRemovedText records in the open transaction that the log must be emptied after it. Each mark has its own value, so a process that emptied the log does not clear the mark of a later removal.
func markRemovedText(ctx context.Context, connection *sql.Conn) error {
	_, err := connection.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES (?,lower(hex(randomblob(8)))) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, removedTextKey)
	return err
}

// emptyLog copies the write-ahead log into the database, cuts its file to zero bytes and clears the mark of removed text. It reports whether frames had to stay, because a checkpoint cannot pass the reads of other connections. It waits at most wait for those reads, so that another uio does not stall the caller for the long busy timeout of the store.
func emptyLog(ctx context.Context, connection *sql.Conn, wait time.Duration) (pending bool, err error) {
	var mark string
	if err = connection.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=?`, removedTextKey).Scan(&mark); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	var previous int
	if err = connection.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&previous); err != nil {
		return false, err
	}
	if _, err = connection.ExecContext(ctx, fmt.Sprintf(`PRAGMA busy_timeout=%d`, wait.Milliseconds())); err != nil {
		return false, err
	}
	defer func() {
		if _, resetError := connection.ExecContext(context.Background(), fmt.Sprintf(`PRAGMA busy_timeout=%d`, previous)); resetError != nil && err == nil {
			err = resetError
		}
	}()
	complete, err := checkpoint(ctx, connection, "TRUNCATE")
	if err != nil && !IsDatabaseBusy(err) {
		return false, err
	}
	if err != nil || !complete {
		// A pass that only returned free pages has no mark yet, and its space comes back only when a later uio empties the log.
		if mark == "" {
			if err = markRemovedText(ctx, connection); err != nil && !IsDatabaseBusy(err) {
				return true, err
			}
		}
		return true, nil
	}
	if mark != "" {
		// A mark that stays because another uio is writing only makes the next uio empty the log once more.
		if _, err = connection.ExecContext(ctx, `DELETE FROM meta WHERE key=? AND value=?`, removedTextKey, mark); IsDatabaseBusy(err) {
			err = nil
		}
	}
	return false, err
}

// Leave ends the use of the store by a process that is about to exit. Close would make SQLite copy the whole write-ahead log into the database, because this is usually the last connection, and the next invocation would change most of those pages again. Leave keeps the connection open instead, so the log stays for the next invocation, and SQLite copies many invocations at once. Every commit in the log is already safe on disk. The log does not stay when it holds removed text or has grown too large.
func (store *Store) Leave() error {
	// Only a store that can write knows its directory. A read-only connection never copies the log.
	if store.directory == "" {
		return store.Close()
	}
	info, err := os.Stat(filepath.Join(store.directory, "uio.db-wal"))
	if err != nil {
		return store.Close()
	}
	// The process is done, so it must not wait here for a connection that something still holds.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	connection, err := store.DB.Conn(ctx)
	if err != nil {
		return err
	}
	// The operation's result is already determined; giving the connection back to the pool is cleanup only.
	defer func() { _ = connection.Close() }()
	var size int64
	if err = connection.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&size); err != nil {
		return err
	}
	if info.Size() > largestKeptPages*size {
		// Close waits for a connection that is in use, so this one goes back first.
		_ = connection.Close()
		return store.Close()
	}
	var removed bool
	if err = connection.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meta WHERE key=?)`, removedTextKey).Scan(&removed); err != nil || !removed {
		return err
	}
	_, err = emptyLog(ctx, connection, backgroundWait)
	return err
}
