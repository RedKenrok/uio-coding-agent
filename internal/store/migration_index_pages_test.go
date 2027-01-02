package store

import (
	"context"
	"database/sql"
	"testing"
)

// TestRebuildKeepsRowsAndIdentifiers checks that the rebuild of schema 35 keeps the rows of every table, and that an event after it does not get the identifier of a purged one.
func TestRebuildKeepsRowsAndIdentifiers(t *testing.T) {
	ctx := context.Background()
	store, conversation, run := setup(t)
	if _, err := store.DB.Exec(`PRAGMA foreign_keys=OFF`); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`INSERT INTO events(key,conversation_id,run_id,kind,created_at_ms,payload_json) VALUES ('turn-key','` + conversation.ID + `','` + run.ID + `','assistant_turn',5,'{"text":"kept"}')`,
		`INSERT INTO tool_calls(conversation_id,run_id,call_id,assistant_event_id,ordinal) SELECT conversation_id,run_id,'call',id,0 FROM events WHERE key='turn-key'`,
		`INSERT INTO tool_processes(conversation_id,run_id,call_id,command_index,boot_id,supervisor_pid,supervisor_start_us,pgid,state,result_json,result_seq,updated_at_ms) VALUES ('` + conversation.ID + `','` + run.ID + `','call',0,'boot',1,2,3,'finished','{"a":1}',4,5)`,
		`UPDATE sqlite_sequence SET seq=seq+1000 WHERE name='events'`,
	} {
		if _, err := store.DB.Exec(statement); err != nil {
			t.Fatal(statement, err)
		}
	}
	// content returns every row of the rebuilt tables and the highest event identifier as text.
	content := func() (all []string) {
		t.Helper()
		for _, table := range append([]rebuiltTable{{name: "sqlite_sequence"}}, fewerIndexPages...) {
			columns, err := queryAll(ctx, store.DB, `SELECT group_concat('quote('||name||')','||''|''||') FROM pragma_table_info(?)`, scanString, table.name)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := queryAll(ctx, store.DB, "SELECT '"+table.name+":'||"+columns[0]+" FROM "+table.name+" ORDER BY 1", scanString)
			if err != nil || len(rows) == 0 {
				t.Fatal(table.name, "has no rows, so the test proves nothing", err)
			}
			all = append(all, rows...)
		}
		return all
	}
	before := content()
	if err := store.transaction(ctx, func(connection *sql.Conn) error { return reduceIndexPages(ctx, connection) }); err != nil {
		t.Fatal(err)
	}
	after := content()
	if len(after) != len(before) {
		t.Fatal(len(before), "rows became", len(after))
	}
	for i := range before {
		if before[i] != after[i] {
			t.Errorf("%s\nbecame\n%s", before[i], after[i])
		}
	}
}
