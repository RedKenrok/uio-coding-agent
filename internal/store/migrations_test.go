package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/buildinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// schemaOf lists every table, index and trigger of a database with its SQL, so two databases can be compared as a whole.
func schemaOf(t *testing.T, database *sql.DB) string {
	t.Helper()
	rows, err := database.Query(`SELECT type,name,coalesce(sql,'') FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' ORDER BY type,name`)
	if err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = rows.Close() }()
	var builder strings.Builder
	for rows.Next() {
		var kind, name, text string
		if err := rows.Scan(&kind, &name, &text); err != nil {
			t.Fatal(err)
		}
		builder.WriteString(kind + " " + name + "\n" + text + "\n")
	}
	return builder.String()
}

// copyFixture copies a database fixture into a new private data directory and returns the directory.
func copyFixture(t *testing.T, path string) string {
	t.Helper()
	directory := privateDirectory(t)
	source, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = source.Close() }()
	target, err := os.OpenFile(filepath.Join(directory, "uio.db"), os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.Copy(target, source); err != nil {
		t.Fatal(err)
	}
	if err = target.Close(); err != nil {
		t.Fatal(err)
	}
	return directory
}

// version reads the schema version and the min_reader row of an open store.
func version(t *testing.T, store *Store) (int, string) {
	t.Helper()
	var schemaVersion int
	var reader string
	if err := store.DB.QueryRow(`PRAGMA user_version`).Scan(&schemaVersion); err != nil {
		t.Fatal(err)
	}
	// A fixture written before min_reader existed has no row; the empty string shows that.
	_ = store.DB.QueryRow(`SELECT value FROM meta WHERE key='min_reader'`).Scan(&reader)
	return schemaVersion, reader
}

// playVersion makes this test act as a uio that writes schema with the given steps, and restores the real values when the test ends.
func playVersion(t *testing.T, schema int, steps []migration) {
	t.Helper()
	savedSchema, savedSteps := supportedSchema, migrations
	t.Cleanup(func() { supportedSchema, migrations = savedSchema, savedSteps })
	supportedSchema, migrations = schema, steps
}

// TestMigratedSchemaMatchesFreshSchema protects the promise that a database from a release keeps working: every fixture at or above the floor upgrades to exactly the schema a new database gets from schema.sql, stays intact, keeps its stored request bytes and gets a usable min_reader. Changing schema.sql without an upgrade step fails here.
func TestMigratedSchemaMatchesFreshSchema(t *testing.T) {
	ctx := context.Background()
	if FloorSchema > buildinfo.Schema {
		t.Fatal("the floor schema is newer than the current one")
	}
	for version := FloorSchema + 1; version <= buildinfo.Schema; version++ {
		if !hasStep(version) {
			t.Fatalf("no upgrade step to schema %d", version)
		}
	}
	fresh, err := Open(ctx, privateDirectory(t), testOptions())
	if err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = fresh.Close() }()
	want := schemaOf(t, fresh.DB)
	fixtures, err := filepath.Glob("../../testdata/upgrades/*.db")
	if err != nil {
		t.Fatal(err)
	}
	upgraded := 0
	for _, path := range fixtures {
		// immutable keeps SQLite from creating -wal and -shm files beside the checked-in fixture.
		original, err := sql.Open("sqlite3", "file:"+path+"?mode=ro&immutable=1")
		if err != nil {
			t.Fatal(err)
		}
		var fixtureVersion int
		err = original.QueryRow(`PRAGMA user_version`).Scan(&fixtureVersion)
		// The operation's result is already determined; closing this handle is cleanup only.
		_ = original.Close()
		if err != nil {
			t.Fatal(err)
		}
		if fixtureVersion < FloorSchema {
			continue
		}
		upgraded++
		t.Run(filepath.Base(path), func(t *testing.T) {
			directory := copyFixture(t, path)
			before, err := sql.Open("sqlite3", "file:"+filepath.Join(directory, "uio.db")+"?mode=ro")
			if err != nil {
				t.Fatal(err)
			}
			replays := map[string]string{}
			rows, err := before.Query(`SELECT epoch_id,ordinal,replay_json FROM request_segments`)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var epoch, ordinal, replay string
				if err := rows.Scan(&epoch, &ordinal, &replay); err != nil {
					t.Fatal(err)
				}
				replays[epoch+":"+ordinal] = replay
			}
			// The operation's result is already determined; closing these handles is cleanup only.
			_ = rows.Close()
			_ = before.Close()
			store, err := Open(ctx, directory, testOptions())
			if err != nil {
				t.Fatal(err)
			}
			// The operation's result is already determined; closing this handle is cleanup only.
			defer func() { _ = store.Close() }()
			// The upgrade rebuilds the events table, so the WAL holds every page it wrote until shrink truncates it.
			if info, err := os.Stat(filepath.Join(directory, "uio.db-wal")); err == nil && info.Size() > 0 {
				t.Fatal("the upgrade left a WAL of", info.Size(), "bytes")
			}
			if got := schemaOf(t, store.DB); got != want {
				t.Fatalf("upgraded schema differs from schema.sql:\n%s\nwant:\n%s", got, want)
			}
			for _, check := range []string{`PRAGMA integrity_check`, `PRAGMA foreign_key_check`} {
				var result sql.NullString
				if err := store.DB.QueryRow(check).Scan(&result); err != nil && !errors.Is(err, sql.ErrNoRows) {
					t.Fatal(check, err)
				}
				if result.Valid && result.String != "ok" {
					t.Fatal(check, result.String)
				}
			}
			for key, replay := range replays {
				epoch, ordinal, _ := strings.Cut(key, ":")
				var got string
				if err := store.DB.QueryRow(`SELECT replay_json FROM request_segments WHERE epoch_id=? AND ordinal=?`, epoch, ordinal).Scan(&got); err != nil || got != replay {
					t.Fatal("stored request bytes changed", key, err)
				}
			}
			if size := pageSizeOf(t, store.DB); size != pageSize {
				t.Fatal("the upgrade left pages of", size, "bytes")
			}
			if schemaVersion, _ := version(t, store); schemaVersion != buildinfo.Schema {
				t.Fatal(schemaVersion)
			}
		})
	}
	// Before the first release the floor is the current schema and no fixture exists yet. Once a step exists, a fixture must show that it upgrades.
	if upgraded == 0 && buildinfo.Schema > FloorSchema {
		t.Fatal("no fixture at or above the floor schema in testdata/upgrades")
	}
}

// TestMigrationSteps protects the upgrade itself with steps that only this test defines: a backup beside the database before the change, one kept backup, an older uio that still reads a database after an additive step, and a refusal once a step raised min_reader.
func TestMigrationSteps(t *testing.T) {
	ctx := context.Background()
	directory := privateDirectory(t)
	store, err := Open(ctx, directory, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Trust(ctx, directory); err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	_ = store.Close()
	current := buildinfo.Schema
	additive := migration{Version: current + 1, Apply: func(ctx context.Context, connection *sql.Conn) error {
		_, err := connection.ExecContext(ctx, `ALTER TABLE trusted_dirs ADD COLUMN note TEXT NOT NULL DEFAULT ''`)
		return err
	}}
	rebuild := migration{Version: current + 2, RaisesReader: true, Apply: func(ctx context.Context, connection *sql.Conn) error {
		_, err := connection.ExecContext(ctx, `ALTER TABLE trusted_dirs RENAME COLUMN note TO remark`)
		return err
	}}
	var notices []string
	options := testOptions()
	options.Notice = func(text string) { notices = append(notices, text) }

	playVersion(t, current+1, []migration{additive})
	upgraded, err := Open(ctx, directory, options)
	if err != nil {
		t.Fatal(err)
	}
	if schemaVersion, reader := version(t, upgraded); schemaVersion != current+1 || reader != strconv.Itoa(FloorSchema) {
		t.Fatal(schemaVersion, reader)
	}
	// The upgrade turns foreign keys off on the pool's only connection, which the store then keeps using.
	var foreignKeys int
	if err = upgraded.DB.QueryRow(`PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil || foreignKeys != 1 {
		t.Fatal("foreign keys stayed off after the upgrade", foreignKeys, err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	_ = upgraded.Close()
	backup := filepath.Join(directory, fmt.Sprintf("uio.db.before-v%d", current))
	if info, err := os.Stat(backup); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("missing private backup", info, err)
	}
	if len(notices) != 1 || !strings.Contains(notices[0], fmt.Sprintf("from version %d to %d", current, current+1)) || !strings.Contains(notices[0], backup) {
		t.Fatal(notices)
	}

	// The release before an additive step reads the newer database and keeps its version.
	playVersion(t, current, nil)
	older, err := Open(ctx, directory, testOptions())
	if err != nil {
		t.Fatal("an older uio must read a database after an additive step:", err)
	}
	if trusted, err := older.Trusted(ctx, directory); err != nil || !trusted {
		t.Fatal(trusted, err)
	}
	if schemaVersion, _ := version(t, older); schemaVersion != current+1 {
		t.Fatal("an older uio lowered the version", schemaVersion)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	_ = older.Close()

	playVersion(t, current+2, []migration{additive, rebuild})
	newest, err := Open(ctx, directory, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	if schemaVersion, reader := version(t, newest); schemaVersion != current+2 || reader != strconv.Itoa(current+2) {
		t.Fatal(schemaVersion, reader)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	_ = newest.Close()
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatal("the older backup was kept", err)
	}
	if _, err := os.Stat(filepath.Join(directory, fmt.Sprintf("uio.db.before-v%d", current+1))); err != nil {
		t.Fatal(err)
	}

	playVersion(t, current+1, []migration{additive})
	if refused, err := Open(ctx, directory, testOptions()); err == nil || !strings.Contains(err.Error(), "needs a newer uio") {
		if refused != nil {
			// The operation's result is already determined; closing this handle is cleanup only.
			_ = refused.Close()
		}
		t.Fatal("a database an older uio would misread was opened", err)
	}
}

// TestFailedMigrationKeepsDatabase protects crash safety: a step that fails, and a process stopped just before the commit, leave the old version and its data, and the next open upgrades again.
func TestFailedMigrationKeepsDatabase(t *testing.T) {
	ctx := context.Background()
	directory := privateDirectory(t)
	store, err := Open(ctx, directory, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Trust(ctx, directory); err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	_ = store.Close()
	current := buildinfo.Schema
	failing := migration{Version: current + 1, Apply: func(ctx context.Context, connection *sql.Conn) error {
		if _, err := connection.ExecContext(ctx, `DELETE FROM trusted_dirs`); err != nil {
			return err
		}
		return errors.New("step broke")
	}}
	playVersion(t, current+1, []migration{failing})
	if _, err := Open(ctx, directory, testOptions()); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("left at version %d", current)) {
		t.Fatal(err)
	}
	working := migration{Version: current + 1, Apply: func(ctx context.Context, connection *sql.Conn) error {
		_, err := connection.ExecContext(ctx, `CREATE TABLE added (id INTEGER PRIMARY KEY)`)
		return err
	}}
	playVersion(t, current+1, []migration{working})
	options := testOptions()
	options.Pause = func(ctx context.Context, name string) error {
		if name == "before_migration_commit" {
			return errors.New("stopped before the commit")
		}
		return nil
	}
	if _, err := Open(ctx, directory, options); err == nil {
		t.Fatal("the stopped upgrade was reported as done")
	}
	reopened, err := Open(ctx, directory, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = reopened.Close() }()
	if schemaVersion, _ := version(t, reopened); schemaVersion != current+1 {
		t.Fatal(schemaVersion)
	}
	if trusted, err := reopened.Trusted(ctx, directory); err != nil || !trusted {
		t.Fatal("the failed step's change was kept", trusted, err)
	}
}

// TestMigrationWaitsAndRefuses protects the cases where other processes use the database: a live lease refuses the upgrade without a change, also when it is taken while the backup is written, and a second uio that opens during an upgrade waits and then opens the upgraded database.
func TestMigrationWaitsAndRefuses(t *testing.T) {
	ctx := context.Background()
	directory := privateDirectory(t)
	store, err := Open(ctx, directory, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	self, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	// A lease of a running process; foreign keys are off only for this row, which has no conversation behind it.
	connection, err := store.DB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = connection.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		t.Fatal(err)
	}
	if _, err = connection.ExecContext(ctx, `INSERT INTO leases(conversation_id,token,owner_boot_id,owner_pid,owner_start_us,acquired_at_ms) VALUES ('c','t',?,?,?,0)`, self.Boot, self.PID, self.Start); err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing these handles is cleanup only.
	_ = connection.Close()
	_ = store.Close()
	current := buildinfo.Schema
	step := migration{Version: current + 1, Apply: func(ctx context.Context, connection *sql.Conn) error {
		_, err := connection.ExecContext(ctx, `CREATE TABLE added (id INTEGER PRIMARY KEY)`)
		return err
	}}
	playVersion(t, current+1, []migration{step})
	if _, err := Open(ctx, directory, testOptions()); !errors.Is(err, errUpgradeBusy) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(directory, fmt.Sprintf("uio.db.before-v%d", current))); !os.IsNotExist(err) {
		t.Fatal("a refused upgrade wrote a backup", err)
	}
	cleanup, err := sql.Open("sqlite3", "file:"+filepath.Join(directory, "uio.db"))
	if err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = cleanup.Close() }()
	if _, err = cleanup.Exec(`DELETE FROM leases`); err != nil {
		t.Fatal(err)
	}

	// An old uio that takes a lease while the backup is written also refuses the upgrade, and leaves the version as it was.
	late := testOptions()
	late.Pause = func(ctx context.Context, name string) error {
		if name != "after_upgrade_copy" {
			return nil
		}
		_, err := cleanup.ExecContext(ctx, `INSERT INTO leases(conversation_id,token,owner_boot_id,owner_pid,owner_start_us,acquired_at_ms) VALUES ('c','t',?,?,?,0)`, self.Boot, self.PID, self.Start)
		return err
	}
	if _, err := Open(ctx, directory, late); !errors.Is(err, errUpgradeBusy) {
		t.Fatal("a lease taken during the copy did not refuse the upgrade", err)
	}
	var stored int
	if err = cleanup.QueryRow(`PRAGMA user_version`).Scan(&stored); err != nil || stored != current {
		t.Fatal("the refused upgrade changed the version", stored, err)
	}
	if _, err = cleanup.Exec(`DELETE FROM leases`); err != nil {
		t.Fatal(err)
	}

	holding, release := make(chan struct{}), make(chan struct{})
	first := testOptions()
	first.Pause = func(ctx context.Context, name string) error {
		if name == "before_migration_commit" {
			close(holding)
			<-release
		}
		return nil
	}
	firstDone := make(chan error, 1)
	go func() {
		opened, err := Open(ctx, directory, first)
		if err == nil {
			// The operation's result is already determined; closing this handle is cleanup only.
			_ = opened.Close()
		}
		firstDone <- err
	}()
	<-holding
	secondDone := make(chan error, 1)
	go func() {
		opened, err := Open(ctx, directory, testOptions())
		if err == nil {
			if schemaVersion, _ := version(t, opened); schemaVersion != current+1 {
				err = errors.New("the waiting uio opened the old schema")
			}
			// The operation's result is already determined; closing this handle is cleanup only.
			_ = opened.Close()
		}
		secondDone <- err
	}()
	select {
	case err := <-secondDone:
		t.Fatal("the second uio did not wait for the upgrade", err)
	case <-time.After(500 * time.Millisecond):
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
}

// TestLegacyRestoreScope checks that a notification with kept or missing paths still means a whole-run transition until a selection is recorded.
func TestLegacyRestoreScope(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	if err := store.OpenFiles(ctx, run, "root", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.BeginFiles(ctx, run.ID, "before", "", nil); err != nil {
		t.Fatal(err)
	}
	if err := store.FinishFiles(ctx, run.ID, time.Now(), "after", "", []FileChange{{Path: "a"}, {Path: "b"}}, nil); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		action    string
		selection any
		want      string
	}{
		{"undo", nil, "undone"}, {"redo", `["a"]`, "partial"}, {"redo", nil, "applied"},
	} {
		if _, err := store.DB.Exec(`INSERT INTO file_restores(conversation_id,run_id,action,files_json,created_at_ms,selection_json) VALUES(?,?,?,'[{"path":"a","action":"kept"}]',0,?)`, conversation.ID, run.ID, step.action, step.selection); err != nil {
			t.Fatal(err)
		}
		runs, err := store.FileRuns(ctx, conversation.ID)
		if err != nil || len(runs) != 1 || RestoreState(len(runs[0].UndoGroups), len(runs[0].Changes)) != step.want {
			t.Fatal(step, runs, err)
		}
	}
}
