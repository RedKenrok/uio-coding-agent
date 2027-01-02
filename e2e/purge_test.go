package e2e

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// purgeResult is the JSON result of the purge command, flattened for the checks of the tests.
type purgeResult struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Purged     bool   `json:"purged"`
	WALPending bool   `json:"wal_pending"`
}

// decodePurge parses the JSON output of the purge command and fails the test when it is not valid.
func decodePurge(t *testing.T, output string) purgeResult {
	t.Helper()
	var result struct {
		Conversation struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"conversation"`
		Purged     bool `json:"purged"`
		WALPending bool `json:"wal_pending"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatal(err, output)
	}
	return purgeResult{ID: result.Conversation.ID, Name: result.Conversation.Name, Purged: result.Purged, WALPending: result.WALPending}
}

// storedBytes reads the database file and its WAL as they are on disk, which is where a purged marker must no longer appear.
func storedBytes(fixture *testFixture) []byte {
	fixture.t.Helper()
	var all []byte
	for _, name := range []string{"uio.db", "uio.db-wal"} {
		content, err := os.ReadFile(filepath.Join(fixture.dataDirectory, name))
		if err != nil && !os.IsNotExist(err) {
			fixture.t.Fatal(err)
		}
		all = append(all, content...)
	}
	return all
}

// rowsOf runs a counting query against the fixture database and returns the count.
func rowsOf(fixture *testFixture, query string, arguments ...any) int {
	fixture.t.Helper()
	var count int
	if err := fixture.database().QueryRow(query, arguments...).Scan(&count); err != nil {
		fixture.t.Fatal(err)
	}
	return count
}

// A purge removes every row of a conversation with tool calls, an attached file and a compaction, and overwrites what it frees: no marker from its prompt, attachment or answers stays in the database file or the WAL, while a kept conversation's marker does.
func TestPurgeRemovesContentFromDatabaseAndWAL(t *testing.T) {
	fixture := setup(t)
	writeConfig(fixture, smallWindow)
	attachment := filepath.Join(fixture.workingDirectory, "secret.txt")
	if err := os.WriteFile(attachment, []byte("PURGE-ATTACHMENT-MARKER\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "--name", "keep", "--trust", "KEEP-MARKER")
	fixture.run(0, "--name", "secret", "--trust", "-f", attachment, "remember PURGE-PROMPT-MARKER")
	fixture.run(0, "-c", "secret", "fake:tools")
	fixture.run(0, "-c", "secret", "fake:long 20 8000")
	secret := ""
	if err := fixture.database().QueryRow(`SELECT id FROM conversations WHERE name='secret'`).Scan(&secret); err != nil {
		t.Fatal(err)
	}
	if rowsOf(fixture, `SELECT count(*) FROM events WHERE conversation_id=? AND kind='context_compacted'`, secret) == 0 {
		t.Fatal("the conversation never compacted")
	}
	stored := storedBytes(fixture)
	for _, marker := range []string{"PURGE-PROMPT-MARKER", "PURGE-ATTACHMENT-MARKER"} {
		if !bytes.Contains(stored, []byte(marker)) {
			t.Fatalf("%s missing before the purge", marker)
		}
	}
	requestsBefore := rowsOf(fixture, `SELECT count(*) FROM provider_requests`)
	if rowsOf(fixture, `SELECT count(*) FROM provider_requests WHERE conversation_id=?`, secret) == 0 {
		t.Fatal("the conversation has no requests")
	}

	output, _ := fixture.run(0, "delete", "--purge", "secret", "--json")
	if result := decodePurge(t, output); result.ID != secret || result.Name != "secret" || !result.Purged || result.WALPending {
		t.Fatal(output)
	}
	for _, query := range []string{
		`SELECT count(*) FROM conversations WHERE id=?`,
		`SELECT count(*) FROM events WHERE conversation_id=?`,
		`SELECT count(*) FROM runs WHERE conversation_id=?`,
		`SELECT count(*) FROM projection_epochs WHERE conversation_id=?`,
		`SELECT count(*) FROM tool_calls WHERE conversation_id=?`,
		`SELECT count(*) FROM tool_processes WHERE conversation_id=?`,
		`SELECT count(*) FROM shell_attachments WHERE conversation_id=?`,
		`SELECT count(*) FROM leases WHERE conversation_id=?`,
		`SELECT count(*) FROM provider_requests WHERE conversation_id=?`,
	} {
		if count := rowsOf(fixture, query, secret); count != 0 {
			t.Fatalf("%s: %d rows remain", query, count)
		}
	}
	// The request journal keeps the usage of purged conversations, without the links to them.
	if count := rowsOf(fixture, `SELECT count(*) FROM provider_requests`); count != requestsBefore {
		t.Fatal(count, requestsBefore)
	}
	stored = storedBytes(fixture)
	for _, marker := range []string{"PURGE-PROMPT-MARKER", "PURGE-ATTACHMENT-MARKER"} {
		if bytes.Contains(stored, []byte(marker)) {
			t.Fatalf("%s still on disk after the purge", marker)
		}
	}
	if !bytes.Contains(stored, []byte("KEEP-MARKER")) {
		t.Fatal("the kept conversation lost its content")
	}
	fixture.run(2, "restore", secret)
	fixture.run(2, "history", "-c", secret)
}

// Purging refuses a conversation that forks read through, purges a fork while its parent keeps the inherited history, and purges a conversation deleted earlier by its ID.
func TestPurgeForksDeletedAndRefusals(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "base turn")
	fixture.run(0, "name", "base")
	base := fixture.status()
	fixture.run(0, "fork", "alt")
	alternative := fixture.status()
	fixture.run(0, "alt turn")
	baseEvents := rowsOf(fixture, `SELECT count(*) FROM events WHERE conversation_id=?`, base.ID)

	_, stderr := fixture.run(5, "delete", "--purge", "base")
	if !strings.Contains(stderr, "alt ("+alternative.ID[:12]+")") {
		t.Fatal(stderr)
	}
	output, _ := fixture.run(0, "delete", "--purge", "alt")
	if !strings.Contains(output, "Purged alt (") || !strings.Contains(output, "cannot be undone") || !strings.Contains(output, "History before the fork stays in base (") {
		t.Fatal(output)
	}
	if count := rowsOf(fixture, `SELECT count(*) FROM events WHERE conversation_id=?`, base.ID); count != baseEvents {
		t.Fatal("purging the fork changed its parent", count, baseEvents)
	}
	if current := fixture.status(); current.ID == alternative.ID || current.ID == base.ID {
		t.Fatal("the shell stayed on the purged fork", current)
	}

	fixture.run(0, "delete", "base")
	output, _ = fixture.run(0, "delete", "--purge", base.ID[:12])
	if !strings.Contains(output, "Purged base (") || strings.Contains(output, "History before the fork") {
		t.Fatal(output)
	}
	fixture.run(2, "restore", base.ID)
	fixture.run(2, "delete", "--purge", base.ID)

	fixture.run(2, "status", "--purge")
	agent := fixture.command("delete", "--purge", "anything")
	agent.Env = append(agent.Env, "UIO_PARENT=1")
	if err := agent.Run(); err == nil || agent.ProcessState.ExitCode() != 5 {
		t.Fatal("purge in agent context", err)
	}
}

// A busy conversation is refused until its run ends; the next purge recovers the run that died and removes the conversation.
func TestPurgeBusyConversation(t *testing.T) {
	fixture := setup(t)
	command, _ := paused(fixture, "after_assistant_turn", "fake:tools")
	busy := fixture.status()
	fixture.run(3, "delete", "--purge", busy.ID)
	// Cleanup may race a process that has already exited.
	_ = command.Process.Kill()
	// These processes are deliberately stopped; their exit errors are expected.
	_ = command.Wait()
	fixture.run(0, "delete", "--purge", busy.ID)
	if count := rowsOf(fixture, `SELECT count(*) FROM conversations WHERE id=?`, busy.ID); count != 0 {
		t.Fatal(count)
	}
}

// TestPurgeNamesTheUpgradeCopy checks that a purge says the database copy from the last upgrade still holds the purged conversation, because the purge leaves that copy as the way back after the upgrade.
func TestPurgeNamesTheUpgradeCopy(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--name", "secret", "--trust", "remember this")
	upgradeCopy := filepath.Join(fixture.dataDirectory, "uio.db.before-v1")
	if err := os.WriteFile(upgradeCopy, []byte("copy"), 0600); err != nil {
		t.Fatal(err)
	}
	output, _ := fixture.run(0, "delete", "--purge", "secret")
	if !strings.Contains(output, "The copy of the database from the last upgrade still holds it until ") || !strings.Contains(output, upgradeCopy) {
		t.Fatal(output)
	}
	fixture.run(0, "--name", "other", "--trust", "remember that")
	output, _ = fixture.run(0, "delete", "--purge", "other", "--json")
	var result struct {
		UpgradeCopy struct {
			Path string `json:"path"`
		} `json:"upgrade_copy"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil || result.UpgradeCopy.Path != upgradeCopy {
		t.Fatal(output, err)
	}
}

// TestCleanupRewritesLargePages checks that a manual cleanup gives a database with the pages of an older uio small pages, keeps its conversations, and reports the size that the file then has.
func TestCleanupRewritesLargePages(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--name", "kept", "--trust", "remember this")
	path := filepath.Join(fixture.dataDirectory, "uio.db")
	database, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	database.SetMaxOpenConns(1)
	for _, statement := range []string{`PRAGMA journal_mode=DELETE`, `PRAGMA page_size=4096`, `VACUUM`, `PRAGMA journal_mode=WAL`} {
		if _, err = database.Exec(statement); err != nil {
			t.Fatal(statement, err)
		}
	}
	if err = database.Close(); err != nil {
		t.Fatal(err)
	}
	output, _ := fixture.run(0, "cleanup", "--json")
	var result struct {
		BytesAfter int64 `json:"bytes_after"`
	}
	if err = json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatal(err, output)
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() != result.BytesAfter {
		t.Fatal("the reported size is not the size of the file", result.BytesAfter, info, err)
	}
	if size := rowsOf(fixture, `PRAGMA page_size`); size != 1024 {
		t.Fatal("the pages are still", size)
	}
	if output, _ = fixture.run(0, "history", "-c", "kept"); !strings.Contains(output, "remember this") {
		t.Fatal(output)
	}
}

// TestPurgeReportsAndNextCommandClearsPendingWAL checks that a reader holding the WAL keeps the purge from emptying it, which the purge reports, and that the next command without readers empties it, also when that command only reads.
func TestPurgeReportsAndNextCommandClearsPendingWAL(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--name", "secret", "--trust", "remember WAL-PENDING-MARKER")
	fixture.run(0, "--name", "other", "--trust", "another conversation")
	database := fixture.database()
	transaction, err := database.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err = transaction.QueryRow(`SELECT count(*) FROM events`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	output, _ := fixture.run(0, "delete", "--purge", "secret", "--json")
	if result := decodePurge(t, output); !result.WALPending {
		t.Fatal(output)
	}
	output, _ = fixture.run(0, "delete", "--purge", "other")
	if !strings.Contains(output, "write-ahead log") {
		t.Fatal(output)
	}
	if err = transaction.Rollback(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(storedBytes(fixture), []byte("WAL-PENDING-MARKER")) {
		t.Fatal("the reader did not keep the removed text in the log, so the test proves nothing")
	}
	fixture.run(0, "list")
	if bytes.Contains(storedBytes(fixture), []byte("WAL-PENDING-MARKER")) {
		t.Fatal("marker still on disk after the next command")
	}
}
