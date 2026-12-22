package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/session"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// TestRejectedDiscoveryAndClearSelectNewDirectory protects context capture. A prompt rejected before it was admitted must not store discovered context, the accepted prompt captures the instructions found at that time, and after clear a new working directory captures its own instructions and directory.
func TestRejectedDiscoveryAndClearSelectNewDirectory(t *testing.T) {
	fixture := setup(t)
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(fixture.workingDirectory, "AGENTS.md"), "old instructions")
	fixture.run(6, "rejected")
	var count int
	if err := fixture.database().QueryRow("SELECT count(*) FROM events WHERE kind='user_message'").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("rejected preparation captured context")
	}
	write(filepath.Join(fixture.workingDirectory, "AGENTS.md"), "accepted instructions")
	fixture.run(0, "--trust", "accepted")
	_, first := firstSkillMessage(fixture, fixture.status().ID)
	if captured := capturedOf(t, first); !strings.Contains(first.Text, "accepted instructions") || captured.AgentsPath == "" {
		t.Fatal(first)
	}
	fixture.run(0, "clear")
	directory := filepath.Join(filepath.Dir(fixture.workingDirectory), "next")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(directory, "AGENTS.md"), "new directory")
	fixture.workingDirectory = directory
	fixture.run(0, "--trust", "new")
	_, next := firstSkillMessage(fixture, fixture.status().ID)
	if captured := capturedOf(t, next); !strings.Contains(next.Text, "new directory") || next.Cwd != directory || !strings.HasSuffix(captured.AgentsPath, "AGENTS.md") {
		t.Fatal(next)
	}
}

// TestChildrenKeepManualShadowAcrossGlobalFolderChanges protects frozen skill catalogs. A project skill that is manual-only shadows the global skill of the same name. A resumed child keeps the catalog it captured even when the global folder changes, while an independent new child captures the changed catalog.
func TestChildrenKeepManualShadowAcrossGlobalFolderChanges(t *testing.T) {
	fixture := setup(t)
	writeSkill := func(base, name string, manual bool) {
		t.Helper()
		directory := filepath.Join(base, name)
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
		text := fmt.Sprintf("---\nname: %s\ndescription: catalog entry\ndisable-model-invocation: %t\n---\n", name, manual)
		if err := os.WriteFile(filepath.Join(directory, "SKILL.md"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	project := filepath.Join(fixture.workingDirectory, ".agents", "skills")
	global := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio", "skills")
	writeSkill(project, "shadow", true)
	writeSkill(global, "shadow", false)
	writeSkill(global, "original", false)
	fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --name child 'first'", binary))
	// The nested commands choose another configuration folder through XDG_CONFIG_HOME, which a uio started from the shell sandbox does not take from its caller.
	fakeProvider.configure(fixture, "[sandbox]\nenabled = false\n")
	fixture.runReal(0, "--trust", "first root")
	var child string
	if err := fixture.database().QueryRow("SELECT id FROM conversations WHERE origin='subagent'").Scan(&child); err != nil {
		t.Fatal(err)
	}
	before, message := firstSkillMessage(fixture, child)
	if !strings.Contains(message.Text, "original") || strings.Contains(message.Text, "[shadow]") {
		t.Fatal(message.Text)
	}
	alternative := filepath.Join(filepath.Dir(fixture.dataDirectory), "alternative")
	writeSkill(filepath.Join(alternative, "uio", "skills"), "changed", false)
	config, err := os.ReadFile(filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(alternative, "uio", "config.toml"), config, 0600); err != nil {
		t.Fatal(err)
	}
	fakeProvider.mutex.Lock()
	fakeProvider.command = fmt.Sprintf("XDG_CONFIG_HOME=%q %q --name child 'follow up'; XDG_CONFIG_HOME=%q %q --name independent 'fresh'", alternative, binary, alternative, binary)
	fakeProvider.mutex.Unlock()
	fixture.runReal(0, "--trust", "second root")
	after, _ := firstSkillMessage(fixture, child)
	if !bytes.Equal(before, after) {
		t.Fatal("resumed child recaptured global catalog")
	}
	var independent string
	if err := fixture.database().QueryRow("SELECT id FROM conversations WHERE origin='subagent' AND id<>?", child).Scan(&independent); err != nil {
		t.Fatal(err)
	}
	_, fresh := firstSkillMessage(fixture, independent)
	if !strings.Contains(fresh.Text, "changed") || strings.Contains(fresh.Text, "original") || strings.Contains(fresh.Text, "[shadow]") {
		t.Fatal(fresh.Text)
	}
	assertTreeFinished(fixture)
}

// capturedOf decodes the discovery context stored with a message and fails the test when the message has none.
func capturedOf(t *testing.T, message store.Message) session.Context {
	t.Helper()
	var captured session.Context
	if message.LocalSettings == nil || len(message.LocalSettings.Captured) == 0 {
		t.Fatal("message has no captured discovery context")
	}
	if err := json.Unmarshal(message.LocalSettings.Captured, &captured); err != nil {
		t.Fatal(err)
	}
	return captured
}
