package e2e

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/buildinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// TestCorruptDatabaseRefusedWithoutReplacement protects user data: a database file that is not SQLite makes the command fail, and the file is left unchanged instead of being replaced.
func TestCorruptDatabaseRefusedWithoutReplacement(t *testing.T) {
	fixture := setup(t)
	if err := os.Mkdir(fixture.dataDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(fixture.dataDirectory, "uio.db")
	data := bytes.Repeat([]byte("not a sqlite database"), 100)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	_, stderr := fixture.run(1, "status")
	if !strings.Contains(stderr, "restore a verified backup") {
		t.Fatal(stderr)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatal("corrupt file was changed", err)
	}
}

// TestVerboseVersionDoesNotOpenStorage checks that the verbose version output names the build facts (schema, renderer, tool schema) without opening the database.
func TestVerboseVersionDoesNotOpenStorage(t *testing.T) {
	fixture := setup(t)
	output, _ := fixture.run(0, "--version", "--verbose")
	for _, word := range []string{"uio ", "sqlite:", "go:", "target:", "revision:", fmt.Sprintf("database schema:  %d", buildinfo.Schema), "renderer:", "tool schema:"} {
		if !strings.Contains(output, word) {
			t.Fatal(output)
		}
	}
	if _, err := os.Stat(fixture.dataDirectory); !os.IsNotExist(err) {
		t.Fatal("version opened storage", err)
	}
}

// TestAlphaDatabaseIsRefusedWithoutChange runs the binary against a database from an alpha build, whose schema is below the floor. It must be refused with the command that removes it, and its stored request bytes stay as they were.
func TestAlphaDatabaseIsRefusedWithoutChange(t *testing.T) {
	fixture := setup(t)
	if err := os.Mkdir(fixture.dataDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	alpha, err := sql.Open("sqlite3", "file:"+filepath.Join(fixture.dataDirectory, "uio.db"))
	if err != nil {
		t.Fatal(err)
	}
	// An alpha build set up its database the way uio still does, so only the version tells it apart.
	for _, statement := range []string{
		`PRAGMA auto_vacuum=INCREMENTAL`,
		`CREATE TABLE request_segments (epoch_id INTEGER, ordinal INTEGER, replay_json TEXT)`,
		`INSERT INTO request_segments VALUES (1, 0, '[{"role":"user","content":"<>&"}]')`,
		fmt.Sprintf(`PRAGMA user_version=%d`, store.FloorSchema-1),
	} {
		if _, err = alpha.Exec(statement); err != nil {
			t.Fatal(statement, err)
		}
	}
	if err = alpha.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(fixture.dataDirectory, "uio.db"), 0600); err != nil {
		t.Fatal(err)
	}
	_, stderr := fixture.run(1, "status", "--json")
	if !strings.Contains(stderr, "rm -f '"+filepath.Join(fixture.dataDirectory, "uio.db")+"'") || !strings.Contains(stderr, "keeps your settings and ChatGPT sign-in") {
		t.Fatal(stderr)
	}
	database := fixture.database()
	var version int
	if err := database.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != store.FloorSchema-1 {
		t.Fatal(version, err)
	}
	var replay string
	if err := database.QueryRow(`SELECT replay_json FROM request_segments WHERE epoch_id=1 AND ordinal=0`).Scan(&replay); err != nil || replay != `[{"role":"user","content":"<>&"}]` {
		t.Fatal("stored segment changed", replay, err)
	}
}

// TestReleaseFixturesUpgradeAndContinue runs the binary against databases written by released builds. Each opens, upgraded to the current schema, keeps its stored request bytes, and continues its conversation with the next prompt.
func TestReleaseFixturesUpgradeAndContinue(t *testing.T) {
	files, err := filepath.Glob("../testdata/upgrades/*.db")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		t.Run(filepath.Base(path), func(t *testing.T) {
			fixture := setup(t)
			if err := os.Mkdir(fixture.dataDirectory, 0700); err != nil {
				t.Fatal(err)
			}
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(fixture.dataDirectory, "uio.db"), content, 0600); err != nil {
				t.Fatal(err)
			}
			// The fixture's conversation belongs to this shell key and works in the root folder, as the capture script ran it.
			fixture.key, fixture.workingDirectory = "upgrade-fixture", "/"
			database := fixture.database()
			var stored int
			if err := database.QueryRow(`PRAGMA user_version`).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored < store.FloorSchema {
				t.Fatal("testdata/upgrades holds a database below the floor schema, which no release wrote")
			}
			before := readEvents(t, fixture)
			segments := map[[2]int]string{}
			rows, err := database.Query(`SELECT epoch_id,ordinal,replay_json FROM request_segments`)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var key [2]int
				var replay string
				if err := rows.Scan(&key[0], &key[1], &replay); err != nil {
					t.Fatal(err)
				}
				segments[key] = replay
			}
			// The operation's result is already determined; closing this handle is cleanup only.
			_ = rows.Close()
			if len(segments) == 0 {
				t.Fatal("the fixture holds no stored requests")
			}
			output, _ := fixture.run(0, "--tools=off", "after the upgrade")
			if !strings.Contains(output, "after the upgrade") {
				t.Fatal(output)
			}
			if after := readEvents(t, fixture); !strings.HasPrefix(after, before) || !strings.Contains(after, "after the upgrade") {
				t.Fatal("the conversation did not continue after its history")
			}
			for key, want := range segments {
				var got string
				if err := database.QueryRow(`SELECT replay_json FROM request_segments WHERE epoch_id=? AND ordinal=?`, key[0], key[1]).Scan(&got); err != nil || got != want {
					t.Fatal("stored request bytes changed", key, err)
				}
			}
			var version int
			if err := database.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != buildinfo.Schema {
				t.Fatal(version, err)
			}
			var integrity string
			if err := database.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
				t.Fatal(integrity, err)
			}
		})
	}
}

// readEvents concatenates every stored event payload, so a test can tell whether a refused prompt recorded anything.
func readEvents(t *testing.T, fixture *testFixture) string {
	t.Helper()
	rows, err := fixture.database().Query(`SELECT payload_json FROM events ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	// The rows are read to the end below; closing this handle is cleanup only.
	defer func() { _ = rows.Close() }()
	var all string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			t.Fatal(err)
		}
		all += text
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return all
}

// TestUnsupportedFrozenToolsRefuseBeforeAdmission protects against replaying history written for a tool schema this build does not support: the command refuses before it admits a new prompt.
func TestUnsupportedFrozenToolsRefuseBeforeAdmission(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "hello")
	if _, err := fixture.database().Exec(`DROP TRIGGER prompts_immutable; UPDATE prompts SET schema_version=999`); err != nil {
		t.Fatal(err)
	}
	before := readEvents(t, fixture)
	_, stderr := fixture.run(2, "should not run")
	if !strings.Contains(stderr, "unsupported frozen") || !strings.Contains(stderr, "uio clear") {
		t.Fatal(stderr)
	}
	if sha256.Sum256([]byte(before)) != sha256.Sum256([]byte(readEvents(t, fixture))) {
		t.Fatal("refusal appended a user message")
	}
	fixture.run(0, "history", "--json")
	// Revoked access still declares the frozen tools, so it cannot bypass the check. The test changed the shared prompt row, so a fresh conversation would reuse it.
	fixture.run(2, "--tools=off", "still declared")
}

// History rendered by another renderer version is rebuilt on the next prompt, and that prompt's request is sent from the rebuilt epoch alone.
func TestOlderRendererRebuildsOnNextPrompt(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "hello")
	database := fixture.database()
	if _, err := database.Exec(`DROP TRIGGER projection_epochs_immutable; UPDATE projection_epochs SET renderer_version=999`); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "continues")
	var renderer int
	var inherited bool
	var cause string
	var epoch, requestEpoch int64
	if err := database.QueryRow(`SELECT p.id,p.renderer_version,p.inherit_epoch_id IS NOT NULL,coalesce(json_extract(e.payload_json,'$.cause'),'') FROM projection_epochs p LEFT JOIN events e ON e.id=p.reset_event_id ORDER BY p.id DESC LIMIT 1`).Scan(&epoch, &renderer, &inherited, &cause); err != nil {
		t.Fatal(err)
	}
	if renderer != buildinfo.Renderer || inherited || cause != "renderer" {
		t.Fatalf("latest epoch: renderer %d, inherited %v, cause %q", renderer, inherited, cause)
	}
	if err := database.QueryRow(`SELECT epoch_id FROM provider_requests ORDER BY id DESC LIMIT 1`).Scan(&requestEpoch); err != nil {
		t.Fatal(err)
	}
	if requestEpoch != epoch {
		t.Fatalf("the last request used epoch %d, want the rebuilt epoch %d", requestEpoch, epoch)
	}
}

// TestInvalidConfigurationFailsBeforeStorage protects the order of start-up work: an invalid configuration is reported with a usage error before the database is opened or created. A misspelt key is only a warning, so the invalid value sits beside one, which must not hide the error.
func TestInvalidConfigurationFailsBeforeStorage(t *testing.T) {
	fixture := setup(t)
	directory := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio")
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "config.toml"), []byte("[tools]\nenabeld = false\nenabled = \"maybe\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, stderr := fixture.runReal(2, "status")
	if !strings.Contains(stderr, "invalid TOML") {
		t.Fatal(stderr)
	}
	if _, err := os.Stat(fixture.dataDirectory); !os.IsNotExist(err) {
		t.Fatal("invalid config opened storage", err)
	}
	command := fixture.real("--version")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatal(string(output), err)
	}
}

// TestNewerDatabaseSchemaRefused protects data written by a newer build: an older binary refuses to open a database whose min_reader is newer than itself, and leaves the version unchanged.
func TestNewerDatabaseSchemaRefused(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--tools=off", "hello")
	database := fixture.database()
	if _, err := database.Exec(`PRAGMA user_version=999`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(`UPDATE meta SET value='999' WHERE key='min_reader'`); err != nil {
		t.Fatal(err)
	}
	_, stderr := fixture.run(1, "status")
	if !strings.Contains(stderr, "database schema 999 needs a newer uio") {
		t.Fatal(stderr)
	}
	var version int
	if err := database.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 999 {
		t.Fatal("schema changed", version, err)
	}
}
