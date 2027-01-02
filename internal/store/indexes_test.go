package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// keysWithFewRows are foreign keys whose lookup may use only the first column, because few rows can match it when SQLite looks: a conversation has few forks and at most one lease, and a purge deletes the events of a conversation before its runs.
var keysWithFewRows = map[string]bool{
	"conversations(parent_id,fork_event_id)": true,
	"events(conversation_id,run_id)":         true,
	"leases(conversation_id,run_id)":         true,
}

// TestForeignKeysAreIndexed requires that SQLite finds the rows that point at a deleted row through an index on every column of the foreign key. It looks them up on each delete, so a lookup by fewer columns turns a purge into a scan per deleted row. SQLite plans that lookup like a query with the same conditions.
func TestForeignKeysAreIndexed(t *testing.T) {
	store, _, _ := setup(t)
	ctx := context.Background()
	tables, err := queryAll(ctx, store.DB, `SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%'`, scanString)
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		keys, err := queryAll(ctx, store.DB, `SELECT group_concat("from",',' ORDER BY seq) FROM pragma_foreign_key_list(?) GROUP BY id`, scanString, table)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range keys {
			columns := strings.Split(key, ",")
			arguments := make([]any, len(columns))
			for i := range arguments {
				arguments[i] = "value"
			}
			plan, err := queryAll(ctx, store.DB, "EXPLAIN QUERY PLAN SELECT 1 FROM "+table+" WHERE "+strings.Join(columns, "=? AND ")+"=?", func(rows *sql.Rows) (string, error) {
				var id, parent, unused int
				var detail string
				return detail, rows.Scan(&id, &parent, &unused, &detail)
			}, arguments...)
			if err != nil {
				t.Fatal(err)
			}
			needed := len(columns)
			if keysWithFewRows[table+"("+key+")"] {
				needed = 1
			}
			if len(plan) != 1 || !strings.HasPrefix(plan[0], "SEARCH ") || strings.Count(plan[0], "=?") < needed {
				t.Errorf("the foreign key %s(%s) is looked up by %q", table, key, plan)
			}
		}
	}
}

// TestRunLookupsUseTheMarkerIndex checks that no query looks up events by run without the conversation, and that none looks up a run_started, user_message or run_finished event of one run without the condition of the marker index, because it would read every event of the conversation.
func TestRunLookupsUseTheMarkerIndex(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	lookup := regexp.MustCompile(`conversation_id ?= ?[^ ]+\s+AND (\w+\.)?run_id ?= ?[^ ]+ AND (\w+\.)?kind ?(= ?'(run_started|user_message|run_finished)'|IN \('run_started','run_finished'\))\s*(AND (\w+\.)?kind IN \('run_started','user_message','run_finished'\))?`)
	// A lookup by the run alone reads the events of every conversation.
	runAlone := regexp.MustCompile(`(FROM events WHERE|JOIN events \w+ ON) (\w+\.)?run_id ?=`)
	found := 0
	for _, name := range append(files, "schema.sql") {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		content, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if match := runAlone.FindString(string(content)); match != "" {
			t.Errorf("%s: this lookup by run names no conversation: %s", name, match)
		}
		for _, match := range lookup.FindAllStringSubmatch(string(content), -1) {
			found++
			if match[5] == "" {
				t.Errorf("%s: this lookup misses the condition of events_one_marker: %s", name, match[0])
			}
		}
	}
	if found < 10 {
		t.Fatal("the pattern found only", found, "lookups, so the test no longer covers them")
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
		"run steps":   {completedTurnsQuery, []any{"conversation", "run"}},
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
