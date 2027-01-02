package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// rebuiltTable is a table that an upgrade step writes again: its new definition, and the indexes and triggers that follow once its rows are back.
type rebuiltTable struct {
	name   string
	create string
	after  []string
}

// fewerIndexPages are the tables of schema 35. Like every published step, this text stays as it is when schema.sql changes later.
var fewerIndexPages = []rebuiltTable{
	{
		name: "events",
		create: `CREATE TABLE events (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    key              TEXT NOT NULL UNIQUE,
    conversation_id  TEXT NOT NULL,
    run_id           TEXT NOT NULL,
    kind             TEXT NOT NULL,
    call_id          TEXT,
    created_at_ms    INTEGER NOT NULL,
    payload_json     TEXT NOT NULL,
    settings_digest TEXT REFERENCES settings_snapshots(digest),
    CHECK ((kind IN ('tool_started','tool_result')) = (call_id IS NOT NULL)),
    UNIQUE (conversation_id, id),
    FOREIGN KEY (conversation_id, run_id) REFERENCES runs(conversation_id, id),
    FOREIGN KEY (conversation_id, run_id, call_id)
        REFERENCES tool_calls(conversation_id, run_id, call_id)
)`,
		after: []string{
			`CREATE INDEX events_call ON events(conversation_id, run_id, call_id) WHERE call_id IS NOT NULL`,
			`CREATE UNIQUE INDEX events_one_result ON events(conversation_id, run_id, call_id)
    WHERE kind = 'tool_result'`,
			`CREATE UNIQUE INDEX events_one_marker ON events(conversation_id, run_id, kind)
    WHERE kind IN ('run_started','user_message','run_finished')`,
			`CREATE INDEX events_compacted ON events(conversation_id, id) WHERE kind = 'context_compacted'`,
			`CREATE TRIGGER events_append_only BEFORE UPDATE ON events
BEGIN SELECT RAISE(ABORT, 'events are append-only'); END`,
			`CREATE TRIGGER run_finished_requires_results BEFORE INSERT ON events
WHEN NEW.kind = 'run_finished' AND EXISTS (
    SELECT 1 FROM tool_calls AS t
    WHERE t.conversation_id = NEW.conversation_id AND t.run_id = NEW.run_id
      AND NOT EXISTS (SELECT 1 FROM events AS e
                      WHERE e.conversation_id = t.conversation_id
                        AND e.run_id = t.run_id AND e.call_id = t.call_id
                        AND e.kind = 'tool_result'))
BEGIN SELECT RAISE(ABORT, 'pending tool calls'); END`,
			`CREATE TRIGGER events_run_already_finished BEFORE INSERT ON events
WHEN EXISTS (SELECT 1 FROM events WHERE conversation_id = NEW.conversation_id
             AND run_id = NEW.run_id AND kind = 'run_finished'
             AND kind IN ('run_started','user_message','run_finished'))
BEGIN SELECT RAISE(ABORT, 'run already finished'); END`,
			`CREATE INDEX events_settings ON events(settings_digest) WHERE settings_digest IS NOT NULL`,
		},
	},
	{
		name: "tool_calls",
		create: `CREATE TABLE tool_calls (
    conversation_id     TEXT NOT NULL,
    run_id              TEXT NOT NULL,
    call_id             TEXT NOT NULL,
    assistant_event_id  INTEGER NOT NULL,
    ordinal             INTEGER NOT NULL CHECK (ordinal >= 0),
    PRIMARY KEY (conversation_id, run_id, call_id),
    UNIQUE (assistant_event_id, ordinal),
    FOREIGN KEY (assistant_event_id) REFERENCES events(id)
) WITHOUT ROWID`,
		after: []string{
			`CREATE TRIGGER tool_calls_immutable BEFORE UPDATE ON tool_calls
BEGIN SELECT RAISE(ABORT, 'tool declarations are immutable'); END`,
			`CREATE TRIGGER tool_calls_assistant BEFORE INSERT ON tool_calls
WHEN NOT EXISTS (SELECT 1 FROM events WHERE id = NEW.assistant_event_id
                 AND conversation_id = NEW.conversation_id
                 AND run_id = NEW.run_id AND kind = 'assistant_turn')
BEGIN SELECT RAISE(ABORT, 'call must belong to a completed assistant turn'); END`,
			`CREATE TRIGGER tool_calls_run_already_finished BEFORE INSERT ON tool_calls
WHEN EXISTS (SELECT 1 FROM events WHERE conversation_id = NEW.conversation_id
             AND run_id = NEW.run_id AND kind = 'run_finished'
             AND kind IN ('run_started','user_message','run_finished'))
BEGIN SELECT RAISE(ABORT, 'run already finished'); END`,
		},
	},
	{
		name: "tool_processes",
		create: `CREATE TABLE tool_processes (
    conversation_id      TEXT NOT NULL,
    run_id               TEXT NOT NULL,
    call_id              TEXT NOT NULL,
    command_index        INTEGER NOT NULL CHECK (command_index >= 0),
    boot_id              TEXT NOT NULL,
    supervisor_pid       INTEGER NOT NULL,
    supervisor_start_us  INTEGER NOT NULL,
    pgid                 INTEGER NOT NULL,
    state                TEXT NOT NULL,
    result_json          TEXT CHECK (result_json IS NULL OR json_valid(result_json)),
    result_seq           INTEGER,
    delivered_event_id   INTEGER REFERENCES events(id),
    updated_at_ms        INTEGER NOT NULL,
    PRIMARY KEY (conversation_id, run_id, call_id, command_index),
    FOREIGN KEY (conversation_id, run_id, call_id)
        REFERENCES tool_calls(conversation_id, run_id, call_id)
) WITHOUT ROWID`,
		after: []string{
			`CREATE INDEX tool_processes_authorized ON tool_processes(boot_id) WHERE state = 'authorized'`,
			`CREATE INDEX tool_processes_delivered ON tool_processes(delivered_event_id) WHERE delivered_event_id IS NOT NULL`,
		},
	},
	{
		name: "request_segments",
		create: `CREATE TABLE request_segments (
    epoch_id         INTEGER NOT NULL REFERENCES projection_epochs(id),
    ordinal          INTEGER NOT NULL CHECK (ordinal >= 0),
    source_event_id  INTEGER REFERENCES events(id),
    role             TEXT NOT NULL,
    replay_json      TEXT NOT NULL,
    PRIMARY KEY (epoch_id, ordinal)
) WITHOUT ROWID`,
		after: []string{
			`CREATE TRIGGER request_segments_immutable BEFORE UPDATE ON request_segments
BEGIN SELECT RAISE(ABORT, 'request segments are immutable'); END`,
			`CREATE INDEX request_segments_source ON request_segments(source_event_id)`,
		},
	},
	{
		name: "leases",
		create: `CREATE TABLE leases (
    conversation_id  TEXT PRIMARY KEY REFERENCES conversations(id),
    token            TEXT NOT NULL,
    run_id           TEXT,
    owner_boot_id    TEXT NOT NULL,
    owner_pid        INTEGER NOT NULL,
    owner_start_us   INTEGER NOT NULL,
    acquired_at_ms   INTEGER NOT NULL,
    FOREIGN KEY (conversation_id, run_id) REFERENCES runs(conversation_id, id)
) WITHOUT ROWID`,
		after: nil,
	},
}

// reduceIndexPages makes each commit change fewer pages. Tables with a text key keep their rows in the index of that key, indexes leave out the rows whose column is NULL, and events loses the index that repeated another one with the run in the middle.
func reduceIndexPages(ctx context.Context, connection *sql.Conn) error {
	// Dropping a table forgets its highest identifier. Event identifiers must not be used again after a purge, so the number is put back.
	var highest sql.NullInt64
	if err := connection.QueryRowContext(ctx, `SELECT max(seq) FROM sqlite_sequence WHERE name='events'`).Scan(&highest); err != nil {
		return err
	}
	for _, table := range fewerIndexPages {
		if err := rebuildTable(ctx, connection, table); err != nil {
			return fmt.Errorf("rebuilding %s: %w", table.name, err)
		}
	}
	if highest.Valid {
		for _, statement := range []string{`DELETE FROM sqlite_sequence WHERE name='events'`, fmt.Sprintf(`INSERT INTO sqlite_sequence(name,seq) VALUES ('events',%d)`, highest.Int64)} {
			if _, err := connection.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
	}
	for _, statement := range []string{
		`DROP INDEX provider_requests_event`,
		`CREATE INDEX provider_requests_event ON provider_requests(event_id) WHERE event_id IS NOT NULL`,
		`DROP INDEX runs_root`,
		`CREATE INDEX runs_root ON runs(root_run_id) WHERE root_run_id IS NOT NULL`,
	} {
		if _, err := connection.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// rebuildTable copies the rows of a table aside, creates the table again and puts the rows back. Renaming a new table instead would change the stored text of its definition. Foreign keys are off during an upgrade, and the triggers come last, so putting the rows back checks and changes nothing.
func rebuildTable(ctx context.Context, connection *sql.Conn, table rebuiltTable) error {
	columns, err := queryAll(ctx, connection, `SELECT name FROM pragma_table_info(?) ORDER BY cid`, scanString, table.name)
	if err != nil {
		return err
	}
	list := strings.Join(columns, ",")
	statements := append([]string{
		"CREATE TABLE rebuild_aside AS SELECT " + list + " FROM " + table.name,
		"DROP TABLE " + table.name,
		table.create,
		"INSERT INTO " + table.name + "(" + list + ") SELECT " + list + " FROM rebuild_aside",
		"DROP TABLE rebuild_aside",
	}, table.after...)
	for _, statement := range statements {
		if _, err := connection.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}
