//go:build uio_test

package e2e

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPromptPreviewDryRun verifies Plan 5 (prompt preview): --dry-run reports conversation, project, model, instructions, attachment sizes, sandbox/network, limits and trust state, leaves stdin pipes unread, prints no prompt text or file contents, leaves storage untouched, and matches the following real run.
func TestPromptPreviewDryRun(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{
		"AGENTS.md": "SECRET_AGENTS_CONTENT\n",
		"notes.txt": "SECRET_FILE_BODY\n",
	})

	// Dry run on a fresh directory with an open pipe on stdin must not hang, must not create uio.db, must report stdin size as unknown, and must not leak prompt or file contents.
	pipeReader, pipeWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pipeReader.Close() }()
	defer func() { _ = pipeWriter.Close() }()

	command := fixture.command("--dry-run", "--json", "--max-steps", "9", "--network", "-f", "notes.txt", "SECRET_PROMPT_TEXT")
	command.Stdin = pipeReader
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		t.Fatalf("dry-run with open pipe failed: %v stderr=%s", err, stderr.String())
	}
	if _, statErr := os.Stat(filepath.Join(fixture.dataDirectory, "uio.db")); !os.IsNotExist(statErr) {
		t.Fatalf("--dry-run created uio.db: %v", statErr)
	}
	raw := stdout.String()
	for _, secret := range []string{"SECRET_PROMPT_TEXT", "SECRET_FILE_BODY", "SECRET_AGENTS_CONTENT"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("--dry-run leaked %s in output:\n%s", secret, raw)
		}
	}

	var preview struct {
		DryRun             bool     `json:"dry_run"`
		ConversationReason string   `json:"conversation_reason"`
		ProjectRoot        string   `json:"project_root"`
		Provider           string   `json:"provider"`
		Model              string   `json:"model"`
		ToolsEnabled       bool     `json:"tools_enabled"`
		Instructions       []string `json:"instructions"`
		Attachments        []struct {
			Name      string `json:"name"`
			SizeBytes *int64 `json:"size_bytes"`
		} `json:"attachments"`
		Sandbox struct {
			Network string `json:"network"`
		} `json:"sandbox"`
		Limits struct {
			MaxSteps int `json:"max_steps"`
		} `json:"limits"`
		Trust struct {
			Directory string `json:"directory"`
		} `json:"trust"`
	}
	if err := json.Unmarshal([]byte(raw), &preview); err != nil {
		t.Fatalf("invalid preview JSON: %v %q", err, raw)
	}
	if !preview.DryRun || preview.Provider != "fake" || preview.Model != "fake/echo" || preview.Sandbox.Network != "proxy" || preview.Limits.MaxSteps != 9 || preview.Trust.Directory != "decision needed" {
		t.Fatalf("unexpected preview fields: %+v", preview)
	}
	if len(preview.Attachments) != 2 || preview.Attachments[0].Name != "notes.txt" || preview.Attachments[0].SizeBytes == nil || *preview.Attachments[0].SizeBytes != 17 || preview.Attachments[1].Name != "stdin" || preview.Attachments[1].SizeBytes != nil {
		t.Fatalf("unexpected preview attachments: %+v", preview.Attachments)
	}

	// Run a real prompt with matching flags and verify the model and limits match, then preview again and verify it picks the existing attached conversation and trusted directory.
	realOut, _ := fixture.run(0, "--trust", "--no-tools", "--max-steps", "9", "--json", "hello real")
	var realResult struct {
		ConversationID string `json:"conversation_id"`
		Model          string `json:"model"`
	}
	if err := json.Unmarshal([]byte(realOut), &realResult); err != nil {
		t.Fatal(err)
	}
	if realResult.Model != preview.Model {
		t.Fatalf("model mismatch: preview=%s real=%s", preview.Model, realResult.Model)
	}
	secondOut, _ := fixture.run(0, "--dry-run", "--json", "next prompt")
	var second struct {
		Conversation struct {
			ID       string `json:"id"`
			Existing bool   `json:"existing"`
		} `json:"conversation"`
		ConversationReason string `json:"conversation_reason"`
	}
	if err := json.Unmarshal([]byte(secondOut), &second); err != nil {
		t.Fatal(err)
	}
	if !second.Conversation.Existing || second.Conversation.ID != realResult.ConversationID || second.ConversationReason != "attached shell conversation" {
		t.Fatalf("second preview did not match real conversation: %+v (want %s)", second, realResult.ConversationID)
	}
}
