package e2e

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// cleanupResult is the JSON report of uio cleanup.
type cleanupResult struct {
	Conversations []string       `json:"conversations"`
	Attachments   int            `json:"attachments"`
	Deferred      int            `json:"deferred"`
	Kept          map[string]int `json:"kept"`
	BytesBefore   int64          `json:"bytes_before"`
	BytesAfter    int64          `json:"bytes_after"`
}

// decodeCleanup parses the JSON report of uio cleanup and fails the test when it is not valid JSON.
func decodeCleanup(t *testing.T, output string) cleanupResult {
	t.Helper()
	var result cleanupResult
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatal(err, output)
	}
	slices.Sort(result.Conversations)
	return result
}

// conversationWith returns the conversation whose user message contains marker, so a test can find conversations it never attached to.
func conversationWith(fixture *testFixture, marker string) string {
	fixture.t.Helper()
	var id string
	if err := fixture.database().QueryRow(`SELECT DISTINCT conversation_id FROM events WHERE kind='user_message' AND instr(payload_json,?)>0`, marker).Scan(&id); err != nil {
		fixture.t.Fatal(marker, err)
	}
	return id
}

// backdate sets the last turn of every conversation to the given age, except the listed ones, as if no prompt had run in them since.
func backdate(fixture *testFixture, age time.Duration, except ...string) {
	fixture.t.Helper()
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(except)), ",")
	arguments := []any{time.Now().Add(-age).UnixMilli()}
	for _, id := range except {
		arguments = append(arguments, id)
	}
	if _, err := fixture.database().Exec(`UPDATE conversations SET last_active_at_ms=? WHERE id NOT IN (`+placeholders+`)`, arguments...); err != nil {
		fixture.t.Fatal(err)
	}
}

// conversationCount is how many conversation rows the database holds, deleted ones included.
func conversationCount(fixture *testFixture) int {
	fixture.t.Helper()
	var count int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM conversations`).Scan(&count); err != nil {
		fixture.t.Fatal(err)
	}
	return count
}

// TestCleanupOlderThan protects uio cleanup --older-than: a dry run reports what would go and changes nothing, the real pass removes inactive conversations whether named or not, keeps the shell's conversation and a fork's parent and counts them by reason, and reports sizes that do not grow. An age in hours that the conversations have not reached removes nothing.
func TestCleanupOlderThan(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "attached-marker")
	attached := fixture.status()
	fixture.run(0, "--new", "--trust", "nameless-marker")
	fixture.run(0, "--name", "named", "--trust", "named-marker")
	fixture.run(0, "--new", "--trust", "recent-marker")
	fixture.run(0, "--new", "--trust", "parent-marker")
	unnamed, named, recent, parent := conversationWith(fixture, "nameless-marker"), conversationWith(fixture, "named-marker"), conversationWith(fixture, "recent-marker"), conversationWith(fixture, "parent-marker")
	// uio fork only forks the shell's conversation, which the shell would keep anyway, so the fork row is written directly to make the fork the only thing that keeps its parent.
	fork := fmt.Sprintf("%032x", 1)
	if _, err := fixture.database().Exec(`INSERT INTO conversations(id,origin,parent_id,fork_event_id,prompt_hash,created_at_ms,last_active_at_ms) SELECT ?,'fork',id,(SELECT max(id) FROM events WHERE conversation_id=?),prompt_hash,1,1 FROM conversations WHERE id=?`, fork, parent, parent); err != nil {
		t.Fatal(err)
	}
	backdate(fixture, 48*time.Hour, recent, fork)
	if _, err := fixture.database().Exec(`UPDATE conversations SET last_active_at_ms=? WHERE id=?`, time.Now().UnixMilli(), fork); err != nil {
		t.Fatal(err)
	}
	output, _ := fixture.run(0, "cleanup", "--older-than", "72h", "--dry-run", "--json")
	if result := decodeCleanup(t, output); len(result.Conversations) != 0 {
		t.Fatal("conversations two days old went with an age of 72 hours", output)
	}
	before := conversationCount(fixture)
	output, _ = fixture.run(0, "cleanup", "--dry-run", "--older-than", "1d", "--json")
	dry := decodeCleanup(t, output)
	if conversationCount(fixture) != before {
		t.Fatal("dry run removed conversations")
	}
	want := []string{named, unnamed}
	slices.Sort(want)
	wantKept := fmt.Sprint(map[string]int{"attached": 1, "fork": 1})
	if fmt.Sprint(dry.Conversations) != fmt.Sprint(want) || fmt.Sprint(dry.Kept) != wantKept || dry.BytesBefore == 0 || dry.BytesAfter != dry.BytesBefore {
		t.Fatal("dry run report is wrong", output)
	}
	output, _ = fixture.run(0, "cleanup", "--older-than", "1d", "--json")
	result := decodeCleanup(t, output)
	if fmt.Sprint(result.Conversations) != fmt.Sprint(want) || fmt.Sprint(result.Kept) != wantKept || result.BytesAfter > result.BytesBefore || result.Deferred != 0 {
		t.Fatal("cleanup report is wrong", output)
	}
	if conversationCount(fixture) != before-2 {
		t.Fatal("cleanup removed other conversations than it reported", output)
	}
	if status := fixture.status(); status.ID != attached.ID {
		t.Fatal("cleanup changed the shell's conversation", status)
	}
	var survivors int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM conversations WHERE id IN (?,?,?)`, parent, fork, recent).Scan(&survivors); err != nil || survivors != 3 {
		t.Fatal("the fork, its parent or the recent conversation was removed", survivors, err)
	}
}

// TestCleanupTextReport protects the text form of uio cleanup: the dry run says nothing was removed and gives the database size, the kept conversations are counted by reason, and the real pass reports the space it freed.
func TestCleanupTextReport(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "attached-marker")
	fixture.run(0, "--new", "--trust", "removed-marker")
	output, _ := fixture.run(0, "cleanup", "--older-than", "0", "--dry-run")
	for _, want := range []string{"Dry run: nothing was removed.", "Would purge 1 conversation:", "1 kept: attached to a running shell.", "Database size: "} {
		if !strings.Contains(output, want) {
			t.Fatalf("dry run report lacks %q:\n%s", want, output)
		}
	}
	output, _ = fixture.run(0, "cleanup", "--older-than", "0")
	for _, want := range []string{"Purged 1 conversation:", conversationIDPrefix(output), "1 kept: attached to a running shell.", "Freed "} {
		if !strings.Contains(output, want) {
			t.Fatalf("report lacks %q:\n%s", want, output)
		}
	}
}

// conversationIDPrefix returns the indented line that lists a purged conversation, which the report prints under its count.
func conversationIDPrefix(output string) string {
	for line := range strings.SplitSeq(output, "\n") {
		if strings.HasPrefix(line, "  ") {
			return line
		}
	}
	return "  (no conversation listed)"
}

// TestAutomaticCleanupExpiresNamedConversations protects the automatic pass after a prompt: it removes expired named and unnamed conversations alike, and keeps a conversation that a new turn has just continued even though it was as old as the others.
func TestAutomaticCleanupExpiresNamedConversations(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--name", "old-named", "--trust", "named-marker")
	fixture.run(0, "--new", "--trust", "nameless-marker")
	fixture.run(0, "--name", "continued", "--trust", "continued-marker")
	named, unnamed, continued := conversationWith(fixture, "named-marker"), conversationWith(fixture, "nameless-marker"), conversationWith(fixture, "continued-marker")
	backdate(fixture, 40*24*time.Hour)
	if _, err := fixture.database().Exec(`DELETE FROM meta WHERE key='automatic_cleanup'`); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "--name", "continued", "a new turn")
	database := fixture.database()
	for id, kept := range map[string]bool{named: false, unnamed: false, continued: true} {
		var count int
		if err := database.QueryRow(`SELECT count(*) FROM conversations WHERE id=?`, id).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if (count == 1) != kept {
			t.Errorf("conversation %s: stored %v, want %v", id, count == 1, kept)
		}
	}
}

// TestRemovedCommandWordIsRefused protects users who still type uio gc: it exits with a usage error that names uio cleanup instead of sending "gc" to the model.
func TestRemovedCommandWordIsRefused(t *testing.T) {
	fixture := setup(t)
	_, stderr := fixture.run(2, "gc")
	if !strings.Contains(stderr, "uio cleanup") {
		t.Fatal(stderr)
	}
}
