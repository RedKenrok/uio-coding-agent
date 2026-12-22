//go:build uio_test

package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestRewindRestoresFilesAndForksBeforeRun verifies Plan 3 (rewind): --dry-run previews files and fork point without changing anything, conflicts leave both files and conversation unchanged, and rewind restores edited files and attaches the shell to a fork without the rewound run while the parent keeps it.
func TestRewindRestoresFilesAndForksBeforeRun(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a.txt": "original\n"})
	provider := newRecorder(t, "")
	provider.configure(fixture, "")

	// Turn 1: answer-only turn kept in the fork.
	fixture.runReal(0, "--trust", "keep this turn")
	fixture.runReal(0, "name", "parent-branch")

	// Turn 2: edits a.txt and creates b.txt.
	provider.mutex.Lock()
	provider.requests = nil
	provider.command = "echo bad-edit > a.txt && echo extra > b.txt"
	provider.mutex.Unlock()
	fixture.runReal(0, "bad turn to rewind")
	expectFiles(t, fixture, map[string]string{"a.txt": "bad-edit\n", "b.txt": "extra\n"})

	var conversationsBefore int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM conversations`).Scan(&conversationsBefore); err != nil {
		t.Fatal(err)
	}

	// Dry run previews both files and the fork point without modifying files or creating a fork.
	dryOut, _ := fixture.runReal(0, "rewind", "--dry-run")
	if !strings.Contains(dryOut, "a.txt") || !strings.Contains(dryOut, "b.txt") || !strings.Contains(dryOut, "Would fork before run") {
		t.Fatalf("unexpected rewind --dry-run output:\n%s", dryOut)
	}
	expectFiles(t, fixture, map[string]string{"a.txt": "bad-edit\n", "b.txt": "extra\n"})
	var conversationsAfterDry int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM conversations`).Scan(&conversationsAfterDry); err != nil || conversationsAfterDry != conversationsBefore {
		t.Fatalf("rewind --dry-run created a conversation: before=%d after=%d err=%v", conversationsBefore, conversationsAfterDry, err)
	}

	// Conflict leaves both files and conversation unchanged and exits 11.
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "a.txt"), []byte("manual-conflict\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.runReal(core.ExitConflict, "rewind")
	expectFiles(t, fixture, map[string]string{"a.txt": "manual-conflict\n", "b.txt": "extra\n"})
	if err := fixture.database().QueryRow(`SELECT count(*) FROM conversations`).Scan(&conversationsAfterDry); err != nil || conversationsAfterDry != conversationsBefore {
		t.Fatalf("conflicting rewind changed conversations: before=%d after=%d err=%v", conversationsBefore, conversationsAfterDry, err)
	}

	// Restore a.txt to bad-edit so rewind proceeds without --force.
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "a.txt"), []byte("bad-edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rewindJSON, _ := fixture.runReal(0, "rewind", "--json")
	var decoded struct {
		Action       string  `json:"action"`
		ForkEventID  *string `json:"fork_event_id"`
		Conversation *struct {
			ID string `json:"id"`
		} `json:"conversation"`
	}
	if err := json.Unmarshal([]byte(rewindJSON), &decoded); err != nil {
		t.Fatalf("rewind --json invalid: %v %q", err, rewindJSON)
	}
	if decoded.Action != "rewind" || decoded.ForkEventID == nil || decoded.Conversation == nil || decoded.Conversation.ID == "" {
		t.Fatalf("unexpected rewind JSON: %+v", decoded)
	}
	expectFiles(t, fixture, map[string]string{"a.txt": "original\n", "b.txt": ""})

	// Next prompt goes to the new fork without the rewound turn, while the parent still holds it.
	provider.mutex.Lock()
	provider.requests = nil
	provider.command = ""
	provider.mutex.Unlock()
	fixture.runReal(0, "fresh turn on fork")

	forkHistory, _ := fixture.runReal(0, "history")
	if !strings.Contains(forkHistory, "keep this turn") || !strings.Contains(forkHistory, "fresh turn on fork") || strings.Contains(forkHistory, "bad turn to rewind") {
		t.Fatalf("fork history unexpected:\n%s", forkHistory)
	}
	parentHistory, _ := fixture.runReal(0, "history", "-c", "parent-branch")
	if !strings.Contains(parentHistory, "bad turn to rewind") {
		t.Fatalf("parent branch lost rewound turn:\n%s", parentHistory)
	}
}
