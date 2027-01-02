package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/buildinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// FloorSchema is the oldest schema a database can be upgraded from: the first schema of the released line. A database below it comes from an alpha build that no migration step leads from, so it is refused and the user deletes it.
const FloorSchema = 32

// supportedSchema is the schema this uio writes. It is a variable only so that tests can play a newer or older uio.
var supportedSchema = buildinfo.Schema

// migration is one upgrade step, from schema Version-1 to Version. RaisesReader marks a step that an older uio would misread, such as a renamed column or rewritten data; an additive step, such as a new table, a new column with a default or a new index, leaves the database readable by the release before it.
type migration struct {
	Version      int
	RaisesReader bool
	// Rebuild marks a step that copies a whole table, which needs far more free disk space than an additive step; see upgradeSpace.
	Rebuild bool
	Apply   func(context.Context, *sql.Conn) error
}

// migrations lists every step after FloorSchema, in order, one per schema version. A step receives the open write transaction and must not commit. schema.sql stays the full current schema, which new databases are created from in one go; TestMigratedSchemaMatchesFreshSchema checks that the floor fixture plus these steps ends in the same schema.
var migrations = []migration{
	{Version: 33, Apply: addCompactionRequests},
	{Version: 34, RaisesReader: true, Apply: referResponses},
	// An older uio sorts tool_processes by rowid, which that table no longer has.
	{Version: 35, RaisesReader: true, Rebuild: true, Apply: reduceIndexPages},
	{Version: 36, Apply: addSandboxFolders},
}

// addCompactionRequests creates the table that hands a summary an agent wrote with "uio agent compact" to its run.
func addCompactionRequests(ctx context.Context, connection *sql.Conn) error {
	_, err := connection.ExecContext(ctx, `CREATE TABLE compaction_requests (
    run_id           TEXT PRIMARY KEY REFERENCES runs(id) ON DELETE CASCADE,
    turn_event_id    INTEGER NOT NULL,
    summary          TEXT NOT NULL,
    requested_at_ms  INTEGER NOT NULL
)`)
	return err
}

// addSandboxFolders creates the table of folders that sandboxed commands could change. It starts empty, because the folders of earlier runs are found through their conversations.
func addSandboxFolders(ctx context.Context, connection *sql.Conn) error {
	_, err := connection.ExecContext(ctx, `CREATE TABLE sandbox_folders (
    path            TEXT PRIMARY KEY,
    recorded_at_ms  INTEGER NOT NULL
)`)
	return err
}

// referResponses marks the schema in which a segment can leave the bytes of a response to its event, which an older uio would send as an empty message. Existing segments keep their bytes. The step also drops an index that repeats the one of UNIQUE (conversation_id, id).
func referResponses(ctx context.Context, connection *sql.Conn) error {
	_, err := connection.ExecContext(ctx, `DROP INDEX events_conversation`)
	return err
}

// minimumReader is the oldest schema whose uio may still use a database of this uio's schema: the floor, raised by every step an older uio would misread.
func minimumReader(steps []migration) int {
	reader := FloorSchema
	for _, step := range steps {
		if step.RaisesReader && step.Version <= supportedSchema {
			reader = step.Version
		}
	}
	return reader
}

// MinimumReader is the oldest schema whose uio may still open a database that this uio wrote or upgraded. The release notes use it to say whether the previous release can still open the database after an upgrade.
func MinimumReader() int {
	return minimumReader(migrations)
}

// storedMinimumReader reads the min_reader row. A database without it was written at or before the floor, when no step had raised it.
func storedMinimumReader(ctx context.Context, connection *sql.Conn) (int, error) {
	var value string
	err := connection.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='min_reader'`).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return FloorSchema, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(value)
}

// writeVersions records the schema version and the oldest reader in the open transaction.
func writeVersions(ctx context.Context, connection *sql.Conn) error {
	if _, err := connection.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", supportedSchema)); err != nil {
		return err
	}
	_, err := connection.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES ('min_reader',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, strconv.Itoa(MinimumReader()))
	return err
}

// errUpgradeBusy refuses an upgrade while another uio uses the database. That process may be the old binary that a package manager just replaced, and its queries would meet tables that change under it.
var errUpgradeBusy = errors.New("the database needs an upgrade, but another uio is running; let it finish or stop it, then retry")

// migrate upgrades a database from schema from to supportedSchema: it checks that no uio is running, writes a backup next to the database, and runs every missing step in one write transaction, so a failure or a crash leaves the database as it was. notice explains the pause to the user before the backup starts.
func migrate(ctx context.Context, connection *sql.Conn, directory string, from int, hold core.PauseFunc, processes Processes, notice func(string)) error {
	for version := from + 1; version <= supportedSchema; version++ {
		if !hasStep(version) {
			return fmt.Errorf("database schema %d cannot be upgraded to %d: no upgrade step to version %d", from, supportedSchema, version)
		}
	}
	if err := checkIdle(ctx, connection, processes); err != nil {
		return err
	}
	backup := filepath.Join(directory, fmt.Sprintf("uio.db.before-v%d", from))
	if notice != nil {
		notice(fmt.Sprintf("upgrading the database from version %d to %d; the old one is kept in %s", from, supportedSchema, backup))
	}
	// The copy is written under a name of its own, because another uio may start the same upgrade at the same moment, and only renamed into place by the process whose upgrade commits.
	temporary := fmt.Sprintf("%s.%d-%d", backup, os.Getpid(), time.Now().UnixNano())
	if err := checkSpace(ctx, connection, directory, from); err != nil {
		return err
	}
	if err := copyDatabase(ctx, connection, temporary); err != nil {
		return err
	}
	// The operation's result is already determined; removing a copy that was renamed or never written is cleanup only.
	defer func() { _ = os.Remove(temporary) }()
	if err := hold(ctx, "after_upgrade_copy"); err != nil {
		return err
	}
	// A step may rebuild a table, which needs foreign keys off, and SQLite only changes that setting outside a transaction.
	if _, err := connection.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		return err
	}
	defer restoreForeignKeys(connection)
	upgraded := false
	err := transactionConnection(ctx, connection, func(connection *sql.Conn) error {
		var version int
		if err := connection.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
			return err
		}
		// Another uio finished the same upgrade while this one waited for the write lock.
		if version >= supportedSchema {
			return nil
		}
		// The check before the copy keeps a busy database from getting a backup, but an old uio can take a lease while the copy is written. Holding the write lock now, no new lease can appear until the commit.
		if err := checkIdle(ctx, connection, processes); err != nil {
			return err
		}
		for _, step := range migrations {
			if step.Version <= version || step.Version > supportedSchema {
				continue
			}
			if err := step.Apply(ctx, connection); err != nil {
				return fmt.Errorf("upgrading the database to version %d failed, so it was left at version %d (a copy is in %s): %w", step.Version, version, backup, err)
			}
		}
		rows, err := connection.QueryContext(ctx, `PRAGMA foreign_key_check`)
		if err != nil {
			return err
		}
		broken := rows.Next()
		// The operation's result is already determined; closing this handle is cleanup only.
		_ = rows.Close()
		if broken {
			return fmt.Errorf("upgrading the database left a broken reference, so it was left at version %d (a copy is in %s)", version, backup)
		}
		if err = writeVersions(ctx, connection); err != nil {
			return err
		}
		upgraded = true
		return hold(ctx, "before_migration_commit")
	})
	if err != nil || !upgraded {
		return err
	}
	// The copy gets its name before the slower work below, so a crash there does not leave it under a name that nobody looks for.
	if err = os.Rename(temporary, backup); err != nil {
		return err
	}
	// Only the backup of the latest upgrade is kept, because each copy is as large as the database.
	if older, globErr := filepath.Glob(filepath.Join(directory, "uio.db.before-v*")); globErr == nil {
		for _, path := range older {
			if path != backup {
				_ = os.Remove(path)
			}
		}
	}
	shrink(ctx, connection)
	if err = hold(ctx, "before_page_rewrite"); err != nil {
		return err
	}
	// The upgrade has already committed, and the database works with any page size, so a failure here only leaves the larger pages.
	_ = smallPages(ctx, connection, directory)
	return nil
}

// restoreForeignKeys turns foreign keys back on after an upgrade. The connection goes back to the pool, and the store keeps using it, because the pool holds a single connection. When the setting cannot be restored, the connection is discarded instead, so the pool opens a new one, which gets foreign keys from the connection string.
func restoreForeignKeys(connection *sql.Conn) {
	if _, err := connection.ExecContext(context.Background(), `PRAGMA foreign_keys=ON`); err != nil {
		// Returning ErrBadConn from Raw tells database/sql to close this driver connection instead of reusing it.
		_ = connection.Raw(func(any) error { return driver.ErrBadConn })
	}
}

// shrink gives back the disk space an upgrade used beyond the data itself. A rebuilt table leaves the pages of its old copy free inside the file, and every page the upgrade wrote also sits in the WAL, which SQLite otherwise leaves at its largest size until a later cleanup. The upgrade has already committed, so a failure here only delays that until the next cleanup.
func shrink(ctx context.Context, connection *sql.Conn) {
	_, _ = connection.ExecContext(ctx, `PRAGMA incremental_vacuum`)
	_, _ = checkpoint(ctx, connection, "TRUNCATE")
}

// hasStep reports whether migrations holds the step to version.
func hasStep(version int) bool {
	for _, step := range migrations {
		if step.Version == version {
			return true
		}
	}
	return false
}

// checkIdle refuses the upgrade when a lease names a process that still runs, which means a prompt or maintenance is under way.
func checkIdle(ctx context.Context, connection *sql.Conn, processes Processes) error {
	if processes == nil {
		return nil
	}
	rows, err := connection.QueryContext(ctx, `SELECT owner_boot_id,owner_pid,owner_start_us FROM leases`)
	if err != nil {
		return err
	}
	var owners []procinfo.Identity
	for rows.Next() {
		var owner procinfo.Identity
		if err = rows.Scan(&owner.Boot, &owner.PID, &owner.Start); err != nil {
			// The operation's result is already determined; closing this handle is cleanup only.
			_ = rows.Close()
			return err
		}
		owners = append(owners, owner)
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for _, owner := range owners {
		alive, err := processes.Alive(owner)
		if err != nil || alive {
			return errUpgradeBusy
		}
	}
	return nil
}

// upgradeSpace is the free disk space an upgrade from schema from needs, given the size of the database. The copy needs the size of the database. A step that rebuilds a table needs up to three times that again: the table copied aside inside the file, and both that copy and the new table written to the WAL before the commit. The rebuilt table is at most the whole database, so the estimate is safe for any table.
func upgradeSpace(from int, size int64) int64 {
	for _, step := range migrations {
		if step.Version > from && step.Version <= supportedSchema && step.Rebuild {
			return 4 * size
		}
	}
	return size
}

// checkSpace refuses an upgrade that the disk has no room for, before anything is written. Without it a full disk would stop the upgrade halfway; the transaction would still leave the database as it was, but with an unclear error.
func checkSpace(ctx context.Context, connection *sql.Conn, directory string, from int) error {
	var pages, size int64
	if err := connection.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pages); err != nil {
		return err
	}
	if err := connection.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&size); err != nil {
		return err
	}
	free, known := freeSpace(directory)
	if !known {
		// Without the numbers the upgrade goes ahead; a full disk then still rolls it back.
		return nil
	}
	needed := uint64(upgradeSpace(from, pages*size))
	if free < needed {
		return fmt.Errorf("the database needs an upgrade, which needs %d MiB free for a copy of the database and its changes, but %s has %d MiB free", (needed>>20)+1, directory, free>>20)
	}
	return nil
}

// copyDatabase writes a consistent copy of the database to path with owner-only permissions.
func copyDatabase(ctx context.Context, connection *sql.Conn, path string) error {
	// VACUUM INTO takes its target as an SQL string, so a quote in the data path is doubled.
	if _, err := connection.ExecContext(ctx, "VACUUM INTO '"+strings.ReplaceAll(path, "'", "''")+"'"); err != nil {
		return fmt.Errorf("copying the database before its upgrade: %w", err)
	}
	return os.Chmod(path, 0600)
}
