package store

import (
	"context"
	"database/sql"
	"strings"
	"testing"
)

// TestForeignKeysAreIndexed requires an index that starts with the referencing column of every foreign key. SQLite looks up the referencing rows on every delete of a referenced row, so a missing index turns a purge into a scan per deleted row.
func TestForeignKeysAreIndexed(t *testing.T) {
	store, _, _ := setup(t)
	ctx := context.Background()
	tables, err := queryAll(ctx, store.DB, `SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%'`, func(rows *sql.Rows) (string, error) {
		var name string
		return name, rows.Scan(&name)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		// seq 0 is the first column of each key; a composite key needs an index that starts with it.
		columns, err := queryAll(ctx, store.DB, `SELECT "from" FROM pragma_foreign_key_list(?) WHERE seq=0`, func(rows *sql.Rows) (string, error) {
			var column string
			return column, rows.Scan(&column)
		}, table)
		if err != nil {
			t.Fatal(err)
		}
		for _, column := range columns {
			var indexed bool
			// A partial index does not serve the unconditional lookup SQLite runs for a foreign key.
			if err := store.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_index_list(?) AS l JOIN pragma_index_info(l.name) AS i WHERE l.partial=0 AND i.seqno=0 AND i.name=?)`, table, column).Scan(&indexed); err != nil {
				t.Fatal(err)
			}
			if !indexed {
				t.Errorf("%s.%s references another table but no index starts with it", table, column)
			}
		}
	}
}

// TestFrequentQueriesUseIndexes checks the plans of the queries that every invocation, subagent request or tool launch runs, so none of them reads a table that grows with the history from start to end.
func TestFrequentQueriesUseIndexes(t *testing.T) {
	store, _, _ := setup(t)
	for name, query := range map[string]struct {
		text      string
		arguments []any
	}{
		"tool owners": {toolOwnersQuery, []any{"boot"}},
		"root policy": {rootPolicyQuery, []any{"run"}},
		"open run":    {openRunQuery, []any{"boot", 1}},
		"history":     {`SELECT payload_json FROM events WHERE conversation_id=? AND id<=? ORDER BY id`, []any{"conversation", 1}},
	} {
		details, err := queryAll(context.Background(), store.DB, "EXPLAIN QUERY PLAN "+query.text, func(rows *sql.Rows) (string, error) {
			var id, parent, unused int
			var detail string
			return detail, rows.Scan(&id, &parent, &unused, &detail)
		}, query.arguments...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, detail := range details {
			if strings.HasPrefix(detail, "SCAN ") || strings.Contains(detail, "TEMP B-TREE") {
				t.Errorf("%s scans or sorts a table: %s", name, detail)
			}
		}
	}
}
