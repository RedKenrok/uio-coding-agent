package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

//go:embed schema.sql
var schema string

// Store persists conversations. Pause holds transactions open at named crash boundaries for kill tests; a nil Pause never waits.
type Store struct {
	DB        *sql.DB
	Pause     core.PauseFunc
	prompt    Prompt
	processes Processes
	// projections keeps each epoch's segments that Projection has read, so later steps of a run read only new ones. The lock guards it for callers on other goroutines.
	projections    map[int64]*keptProjection
	projectionLock sync.Mutex
	// directory is the data directory, which also holds the copy of the last database upgrade.
	directory string
}

// UsePrompt sets the contract new conversations freeze. A command that opens storage before its settings are known sets it once they are, before it admits a message.
func (store *Store) UsePrompt(prompt Prompt) { store.prompt = prompt }

// Prompt is the system text and neutral tool schema a conversation freezes at its first admission. Every later epoch renders its system and tool segments from this pair.
type Prompt struct {
	System string
	Tools  string
}

// Options supply what the store records but does not decide.
type Options struct {
	Pause core.PauseFunc
	// Prompt is the contract new conversations freeze.
	Prompt    Prompt
	Processes Processes
	// Notice tells the user about a database upgrade before it starts, because the backup can take a few seconds.
	Notice func(string)
}

// Processes inspects the operating system. The store records owner identities and asks this whether an owner still runs, so it never decides liveness itself.
type Processes interface {
	Self() (procinfo.Identity, error)
	Alive(procinfo.Identity) (bool, error)
}

// errNoProcesses is returned when a store opened without a process inspector is asked about process liveness, so a missing dependency fails loudly instead of guessing.
var errNoProcesses = errors.New("store opened without process inspection")

// alive reports whether the process behind id still runs.
func (store *Store) alive(id procinfo.Identity) (bool, error) {
	if store.processes == nil {
		return false, errNoProcesses
	}
	return store.processes.Alive(id)
}

// self returns the identity of the current process.
func (store *Store) self() (procinfo.Identity, error) {
	if store.processes == nil {
		return procinfo.Identity{}, errNoProcesses
	}
	return store.processes.Self()
}

// pause waits at a named crash boundary when a test selected it and does nothing otherwise.
func (store *Store) pause(ctx context.Context, name string) error {
	return core.PauseOr(store.Pause)(ctx, name)
}

var _ core.Repository = (*Store)(nil)

// Close releases the database handle. The last connection that closes copies the whole write-ahead log into the database; a process that exits uses Leave.
func (store *Store) Close() error { return store.DB.Close() }

// IsDatabaseBusy reports whether SQLite refused an operation because another connection holds a lock. Contention can occur without a conversation lease and remains retryable.
func IsDatabaseBusy(err error) bool {
	var sqliteError sqlite3.Error
	return errors.As(err, &sqliteError) && (sqliteError.Code == sqlite3.ErrBusy || sqliteError.Code == sqlite3.ErrLocked)
}

// securePath refuses storage paths another user or a link could redirect: the path must be a regular file or a directory as requested, not a symbolic link, and have exactly the expected permissions.
func securePath(path string, mode os.FileMode, isDirectory bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || info.IsDir() != isDirectory || (!isDirectory && !info.Mode().IsRegular()) {
		return fmt.Errorf("unsafe storage path %s", path)
	}
	if info.Mode().Perm() != mode {
		return fmt.Errorf("unsafe permissions on %s: want %04o; run: chmod %o %s", path, mode, mode, path)
	}
	return nil
}

// fileOwnerUID returns the owning user ID of info, overridden in tests to verify refusal of paths owned by another user without needing root or a second OS account.
var fileOwnerUID = func(info os.FileInfo) (uint32, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return stat.Uid, true
}

// safeOwned reports whether info belongs to the current user or root.
func safeOwned(info os.FileInfo) bool {
	uid, ok := fileOwnerUID(info)
	return ok && (uid == uint32(os.Geteuid()) || uid == 0)
}

// safeDirectory reports whether info is a directory belonging to the current user or root and not writable by group or others (allowing root-owned sticky system temp directories such as /tmp).
func safeDirectory(info os.FileInfo) bool {
	if !info.IsDir() {
		return false
	}
	uid, ok := fileOwnerUID(info)
	if !ok || (uid != uint32(os.Geteuid()) && uid != 0) {
		return false
	}
	if info.Mode().Perm()&0o022 != 0 {
		return uid == 0 && info.Mode()&os.ModeSticky != 0
	}
	return true
}

// resolveDataDirectory checks every existing component of directory before creation and resolves trusted symlinks once. A symlink on the data folder or any ancestor is accepted only when the link, its parent folder and every folder on the resolved path belong to the user or root and are not writable by group or others.
func resolveDataDirectory(directory string) (string, error) {
	var missing []string
	deepestExisting := ""
	sawSymlink := false
	for component := directory; ; component = filepath.Dir(component) {
		info, err := os.Lstat(component)
		if os.IsNotExist(err) {
			if deepestExisting == "" {
				missing = append([]string{filepath.Base(component)}, missing...)
			}
		} else if err != nil {
			return "", err
		} else {
			if deepestExisting == "" {
				deepestExisting = component
			}
			if info.Mode()&os.ModeSymlink != 0 {
				sawSymlink = true
				if !safeOwned(info) {
					return "", fmt.Errorf("unsafe symlinked data path %s: symlink must belong to you or root", component)
				}
				parent := filepath.Dir(component)
				parentInfo, parentErr := os.Lstat(parent)
				if parentErr != nil {
					return "", parentErr
				}
				if parentInfo.Mode()&os.ModeSymlink == 0 && !safeDirectory(parentInfo) {
					return "", fmt.Errorf("unsafe symlinked data path %s: folder %s must belong to you or root and not be writable by group or others", component, parent)
				}
			}
		}
		if component == filepath.Dir(component) {
			break
		}
	}
	if !sawSymlink {
		return directory, nil
	}
	resolvedExisting, err := filepath.EvalSymlinks(deepestExisting)
	if err != nil {
		return "", fmt.Errorf("unsafe symlinked data path %s: %w", deepestExisting, err)
	}
	for current := resolvedExisting; ; current = filepath.Dir(current) {
		info, statErr := os.Lstat(current)
		if statErr != nil {
			return "", statErr
		}
		if !safeDirectory(info) {
			return "", fmt.Errorf("unsafe symlinked data path %s: folder %s must belong to you or root and not be writable by group or others", directory, current)
		}
		if current == filepath.Dir(current) {
			break
		}
	}
	if len(missing) == 0 {
		return resolvedExisting, nil
	}
	return filepath.Join(append([]string{resolvedExisting}, missing...)...), nil
}

// Open creates or opens the database in directory and initializes the schema. It refuses symbolic links and loose permissions on every storage path, because the database holds conversation history. Concurrent first opens wait for each other for up to fifteen seconds.
func Open(ctx context.Context, directory string, options Options) (*Store, error) {
	directory, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	if directory, err = resolveDataDirectory(directory); err != nil {
		return nil, err
	}
	if err = os.MkdirAll(directory, 0700); err != nil {
		return nil, err
	}
	if err = securePath(directory, 0700, true); err != nil {
		return nil, err
	}
	path := filepath.Join(directory, "uio.db")
	for _, component := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		// Check each path once. SQLite can remove a side file between a separate existence check and the permission check.
		if err = securePath(component, 0600, false); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	databaseFile, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = databaseFile.Close(); err != nil {
		return nil, err
	}
	databaseURL := url.URL{Scheme: "file", Path: path}
	// secure_delete zeroes content whenever SQLite frees it, including the stale copy a page split leaves behind. Turning it on only while purging would miss copies that earlier writes left, and deleted conversations must not survive on disk.
	database, err := sql.Open("sqlite3", databaseURL.String()+"?_busy_timeout=5000&_foreign_keys=on&_synchronous=FULL&_secure_delete=on")
	if err != nil {
		return nil, err
	}
	database.SetMaxOpenConns(1)
	// Another uio may hold the write lock for as long as a database upgrade takes, so the wait is long, and the user is told what it waits for.
	initializeContext, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	waitingSince, told := time.Now(), false
	for {
		err = initialize(initializeContext, database, directory, core.PauseOr(options.Pause), options.Processes, options.Notice)
		if err == nil {
			break
		}
		if IsDatabaseBusy(err) && !told && time.Since(waitingSince) > 3*time.Second && options.Notice != nil {
			told = true
			options.Notice("waiting for another uio that holds the database, which may be upgrading it")
		}
		if !IsDatabaseBusy(err) {
			// The operation's result is already determined; closing this handle is cleanup only.
			_ = database.Close()
			return nil, err
		}
		select {
		case <-initializeContext.Done():
			// The operation's result is already determined; closing this handle is cleanup only.
			_ = database.Close()
			return nil, initializeContext.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	for _, component := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		// Another uio that closes the database as its last user makes SQLite delete the -wal and -shm files, which can happen between the open and this check. A missing file is safe, because the owner-only folder stops another user from creating one in its place.
		if err = securePath(component, 0600, false); err != nil && (component == path || !os.IsNotExist(err)) {
			// The operation's result is already determined; closing this handle is cleanup only.
			_ = database.Close()
			return nil, err
		}
	}
	return &Store{DB: database, Pause: options.Pause, prompt: options.Prompt, processes: options.Processes, directory: directory}, nil
}

// initialize prepares an empty database or checks an existing one: write-ahead logging, incremental vacuum and the schema version. An older database at or above the floor is upgraded, an older one below it is refused, and a newer one opens when its oldest reader is not newer than this uio. The hold hook lets tests stop the process before the schema commit.
func initialize(ctx context.Context, database *sql.DB, directory string, hold core.PauseFunc, processes Processes, notice func(string)) error {
	connection, operationErr := database.Conn(ctx)
	if operationErr != nil {
		return operationErr
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = connection.Close() }()
	var count int
	if operationErr = connection.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table'`).Scan(&count); operationErr != nil {
		return operationErr
	}
	if count == 0 {
		// Both only take effect before the first table exists.
		if _, operationErr = connection.ExecContext(ctx, fmt.Sprintf(`PRAGMA page_size=%d`, pageSize)); operationErr != nil {
			return operationErr
		}
		if _, operationErr = connection.ExecContext(ctx, `PRAGMA auto_vacuum=INCREMENTAL`); operationErr != nil {
			return operationErr
		}
	}
	var mode string
	if operationErr = connection.QueryRowContext(ctx, `PRAGMA journal_mode=WAL`).Scan(&mode); operationErr != nil {
		return operationErr
	}
	if mode != "wal" {
		return fmt.Errorf("WAL required, got %s", mode)
	}
	var stored int
	if operationErr = connection.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&stored); operationErr != nil {
		return operationErr
	}
	if stored >= FloorSchema && stored < supportedSchema {
		return migrate(ctx, connection, directory, stored, hold, processes, notice)
	}
	return transactionConnection(ctx, connection, func(connection *sql.Conn) error {
		var version, tables int
		if err := connection.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
			return err
		}
		if err := connection.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table'`).Scan(&tables); err != nil {
			return err
		}
		var vacuum int
		if err := connection.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&vacuum); err != nil {
			return err
		}
		if (version != 0 || tables != 0) && vacuum != 2 {
			return errors.New("incremental vacuum required")
		}
		switch {
		case version == supportedSchema:
			return nil
		case version > supportedSchema:
			reader, err := storedMinimumReader(ctx, connection)
			if err != nil {
				return err
			}
			if reader > supportedSchema {
				return fmt.Errorf("database schema %d needs a newer uio: this one supports schema %d, and the database needs schema %d or later", version, supportedSchema, reader)
			}
			return nil
		case version == 0 && tables == 0:
			// An unversioned database is safe to initialize only when it has no tables.
			if _, err := connection.ExecContext(ctx, schema); err != nil {
				return err
			}
			if err := writeVersions(ctx, connection); err != nil {
				return err
			}
			return hold(ctx, "before_migration_commit")
		case version >= FloorSchema:
			// Another uio started the same upgrade after this one read the version; the next attempt upgrades or finds it done.
			return sqlite3.Error{Code: sqlite3.ErrBusy}
		}
		return earlyBuildError(version, directory)
	})
}

// earlyBuildError refuses a database from an alpha build below the floor schema. It names only the database files to remove, because the data directory also holds the ChatGPT sign-in, which removing the whole folder would lose, and it says what goes with the database.
func earlyBuildError(version int, directory string) error {
	quoted := func(name string) string {
		return "'" + strings.ReplaceAll(filepath.Join(directory, name), "'", `'\''`) + "'"
	}
	return fmt.Errorf("database schema %d is from an early uio build that this version cannot upgrade; "+
		"removing it deletes its conversations, trusted directories and usage history, and keeps your settings and ChatGPT sign-in: rm -f %s %s %s %s",
		version, quoted("uio.db"), quoted("uio.db-wal"), quoted("uio.db-shm"), quoted("uio.db-journal"))
}

// transactionConnection runs callback in an immediate write transaction on one connection and commits when it succeeds. Taking the write lock at the start turns contention into an early busy error instead of a failed upgrade in the middle of the work.
func transactionConnection(ctx context.Context, connection *sql.Conn, callback func(*sql.Conn) error) error {
	if _, err := connection.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	// Rollback is best effort after failure or commit; the original transaction result takes precedence.
	defer func() { _, _ = connection.ExecContext(context.Background(), `ROLLBACK`) }()
	if err := callback(connection); err != nil {
		return err
	}
	_, err := connection.ExecContext(ctx, `COMMIT`)
	return err
}

// transaction runs callback in a write transaction on a connection taken from the pool, and translates missing rows to the public ErrNotFound on the way out.
func (store *Store) transaction(ctx context.Context, callback func(*sql.Conn) error) error {
	connection, err := store.DB.Conn(ctx)
	if err != nil {
		return err
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = connection.Close() }()
	return public(transactionConnection(ctx, connection, callback))
}

// textJSON converts JSON bytes to a string, replacing invalid UTF-8 sequences with the Unicode replacement character, so stored payloads are always valid text.
func textJSON(data []byte) string { return strings.ToValidUTF8(string(data), "\ufffd") }

var _ core.Repository = (*Store)(nil)
