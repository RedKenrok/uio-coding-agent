package e2e

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// TestReferenceReplay checks both persisted input and provider requests because replay must never reopen a reference.
func TestReferenceReplay(t *testing.T) {
	fixture := setup(t)
	provider := newRecorder(t, "")
	provider.configure(fixture, "")
	path := filepath.Join(fixture.workingDirectory, "first steps")
	if err := os.WriteFile(path, []byte("excludedBefore\n日本語\r\n@missing\nexcludedAfter"), 0600); err != nil {
		t.Fatal(err)
	}
	prompt := "Compare @{first steps}:2-3, @{first steps}:2-3. Email a@b.test or @@someone."
	command := fixture.real("--trust", "--references", "-f", "first steps:2-3", prompt)
	command.Stdin = strings.NewReader("@piped")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatal(err, string(output))
	}
	if err := os.WriteFile(path, []byte("replacementContent"), 0600); err != nil {
		t.Fatal(err)
	}
	fixture.runReal(0, "--references", "continue please")
	var payload []byte
	if err := fixture.database().QueryRow("SELECT payload_json FROM events WHERE kind='user_message' ORDER BY id LIMIT 1").Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var message store.Message
	if err := json.Unmarshal(payload, &message); err != nil {
		t.Fatal(err)
	}
	if message.Instruction != strings.Replace(prompt, "@@", "@", 1) || len(message.Attachments) != 2 || message.Attachments[0].Text != "日本語\r\n@missing\n" || message.Attachments[1].Text != "@piped" || !strings.Contains(message.Attachments[0].Name, "@{first steps}:2-3") {
		t.Fatalf("%+v", message.Attachments)
	}
	provider.mutex.Lock()
	defer provider.mutex.Unlock()
	if len(provider.requests) != 2 {
		t.Fatal(len(provider.requests))
	}
	for _, data := range append(provider.requests, payload) {
		if bytes.Count(data, []byte("@missing")) != 1 || bytes.Contains(data, []byte("excludedBefore")) || bytes.Contains(data, []byte("excludedAfter")) || bytes.Contains(data, []byte("replacementContent")) {
			t.Fatal(string(data))
		}
	}
}

// TestReferenceRefusal ensures invalid input leaves neither a billed request nor a stored turn.
func TestReferenceRefusal(t *testing.T) {
	fixture := setup(t)
	provider := newRecorder(t, "")
	provider.configure(fixture, "")
	directory := fixture.workingDirectory
	for name, content := range map[string]string{"empty": "", "file": "one\n", ".env": "secret", "image": "GIF89a", "document": "%PDF-1.7"} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(directory, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"hidden": ".env", "external": "/etc/hosts"} {
		if err := os.Symlink(target, filepath.Join(directory, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, token := range []string{"@file:0", "@file:2", "@file:2-1", "@file:1-", "@file:999999999999999999999", "@{file", "@{}", "@empty:1", "@image:1", "@document:1", "@hidden", "@.env", "@external", "@pipe", "@.", "@/dev/null"} {
		fixture.runReal(2, "--trust", "--references", "check "+token)
	}
	fixture.runReal(2, "-f", "/dev/null:1", "check")
	provider.mutex.Lock()
	defer provider.mutex.Unlock()
	if len(provider.requests) != 0 {
		t.Fatal("provider received invalid input")
	}
	var users int
	if err := fixture.database().QueryRow("SELECT count(*) FROM events WHERE kind='user_message'").Scan(&users); err != nil || users != 0 {
		t.Fatal(users, err)
	}
}

// TestEditedReferences checks that references are read after the editor returns and numeric filenames remain accessible.
func TestEditedReferences(t *testing.T) {
	fixture := setup(t)
	for name, content := range map[string]string{"notes:2": "literal", "notes": "skip\nfinal"} {
		if err := os.WriteFile(filepath.Join(fixture.workingDirectory, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	editor := editorScript(t, "echo 'Read @notes:2.' > \"$1\"")
	if code, output := inTerminal(t, fixture, editor, "--trust", "--references", "-f", "notes:2", "--edit"); code != 0 {
		t.Fatal(code, output)
	}
	for _, event := range fixture.events() {
		if event.Kind == core.EventUserMessage {
			var message store.Message
			if err := json.Unmarshal(event.Payload, &message); err != nil {
				t.Fatal(err)
			}
			if len(message.Attachments) != 2 || message.Attachments[0].Text != "literal" || message.Attachments[1].Text != "final" {
				t.Fatal(message.Attachments)
			}
			return
		}
	}
	t.Fatal("missing user message")
}

// TestReferenceBudget checks that a pipe and both kinds of excerpt share the prompt's byte limit.
func TestReferenceBudget(t *testing.T) {
	fixture := setup(t)
	fixture.limits = "input_bytes=128"
	provider := newRecorder(t, "")
	provider.configure(fixture, "")
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "notes"), []byte(strings.Repeat("x", 50)+"\n"+strings.Repeat("y", 50)), 0600); err != nil {
		t.Fatal(err)
	}
	command := fixture.real("--trust", "--references", "-f", "notes:1", "@notes:2")
	command.Stdin = strings.NewReader(strings.Repeat("z", 20))
	output, err := command.CombinedOutput()
	if err == nil || command.ProcessState.ExitCode() != 2 || !bytes.Contains(output, []byte("input exceeds")) {
		t.Fatal(err, string(output))
	}
	provider.mutex.Lock()
	defer provider.mutex.Unlock()
	if len(provider.requests) != 0 {
		t.Fatal("provider received oversized input")
	}
}
