package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// answering starts a chat server that answers every request with text alone, for tests that only look at the settings and messages of a run.
func answering(t *testing.T) *chatServer {
	return newChatServer(t, func(int, string, string) chatReply { return chatReply{text: "ok"} })
}

// userSettings writes the user settings of a fixture that uses server, with extra settings after the model records.
func userSettings(fixture *testFixture, server *chatServer, extra string) {
	server.configure(fixture, fmt.Sprintf(localModels, 100000)+extra)
}

// latestStart returns the text of the latest compacted start in the store.
func latestStart(fixture *testFixture) string {
	fixture.t.Helper()
	var start string
	if err := fixture.database().QueryRow(`SELECT json_extract(payload_json,'$.text') FROM events WHERE kind='context_compacted' ORDER BY id DESC LIMIT 1`).Scan(&start); err != nil {
		fixture.t.Fatal(err)
	}
	return start
}

// TestSandboxFollowsSettings protects that an open conversation uses the sandbox of the settings files as they are now. A looser and a stricter project file both reach it after the user trusts the file again, the model hears of each change once, and the start of the requests stays the same.
func TestSandboxFollowsSettings(t *testing.T) {
	fixture := setup(t)
	extra := filepath.Join(filepath.Dir(fixture.workingDirectory), "extra")
	if err := os.MkdirAll(extra, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(extra, "written.txt")
	var results []string
	server := newChatServer(t, func(_ int, _, last string) chatReply {
		if strings.HasSuffix(last, "write") {
			return chatReply{commands: []string{fmt.Sprintf("printf written > %q", target)}}
		}
		results = append(results, last)
		return chatReply{text: "ok"}
	})
	userSettings(fixture, server, "")
	projectConfig(t, fixture.workingDirectory, "[sandbox]\nenabled = true\n")
	fixture.runReal(0, "--trust", "first")
	looser := fmt.Sprintf("[sandbox]\nenabled = true\nwrite_paths = [%q]\n", extra)
	projectConfig(t, fixture.workingDirectory, looser)
	before := len(server.snapshot())
	if _, diagnostic := fixture.runReal(6, "write"); !strings.Contains(diagnostic, "trust") || len(server.snapshot()) != before {
		t.Fatal("looser sandbox values applied without trust:", diagnostic)
	}
	if settings, _ := fixture.runReal(0, "settings", "-c", fixture.status().ID, "get", "sandbox.write_paths"); !strings.Contains(settings, extra+"  (project)") {
		t.Fatal(settings)
	}
	fixture.runReal(0, "--trust", "write")
	if strings.Contains(results[len(results)-1], "the shell sandbox is on, but") {
		t.Skip(results)
	}
	if content, err := os.ReadFile(target); err != nil || string(content) != "written" {
		t.Fatal("the looser sandbox did not reach the conversation:", err, results)
	}
	if message := latestMessage(fixture); strings.Count(message.Text, "Sandbox changed. ") != 1 || !strings.Contains(message.Text, "Also writable: "+extra) {
		t.Fatal(message.Text)
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	projectConfig(t, fixture.workingDirectory, "[sandbox]\nenabled = true\n")
	fixture.runReal(0, "--trust", "write")
	if _, err := os.Stat(target); err == nil {
		t.Fatal("the stricter sandbox did not reach the conversation")
	}
	if message := latestMessage(fixture); strings.Count(message.Text, "Sandbox changed. ") != 1 || strings.Contains(message.Text, extra) {
		t.Fatal(message.Text)
	}
	fixture.runReal(0, "again")
	if message := latestMessage(fixture); message.Text != "User request\nagain" {
		t.Fatal("an unchanged sandbox is announced:", message.Text)
	}
	requests := server.snapshot()
	for index := 1; index < len(requests); index++ {
		_, earlier := requestParts(t, requests[index-1])
		_, later := requestParts(t, requests[index])
		if !strings.HasPrefix(later, strings.TrimSuffix(earlier, "]")) {
			t.Fatal("a settings change rewrote the start of the requests:", earlier, later)
		}
	}
}

// TestCompactionStatesChangedAccess protects what a model knows about its sandbox and tools after a compaction. The compacted start repeats a change that the frozen system prompt does not know, once, also when the message with the notice is only left in the summary. It says nothing when nothing changed or when a change was undone, and the next prompt does not repeat the notice.
func TestCompactionStatesChangedAccess(t *testing.T) {
	fixture := setup(t)
	server := answering(t)
	userSettings(fixture, server, "")
	fixture.runReal(0, "--trust", "first")
	fixture.runReal(0, "second")
	compacted := func() string {
		t.Helper()
		fixture.runReal(0, "compact")
		return latestStart(fixture)
	}
	if start := compacted(); strings.Contains(start, "sandbox") || strings.Contains(start, "Tool access") {
		t.Fatal("an unchanged conversation describes its access:", start)
	}
	userSettings(fixture, server, "[sandbox]\nnetwork = \"on\"\n")
	fixture.runReal(0, "third")
	if start := compacted(); strings.Count(start, "Network access allowed.") != 1 {
		t.Fatal("the quoted notice is repeated or missing:", start)
	}
	fixture.runReal(0, "fourth")
	if message := latestMessage(fixture); message.Text != "User request\nfourth" {
		t.Fatal("the notice came twice:", message.Text)
	}
	if start := compacted(); !strings.Contains(start, "\n---\nSandbox changed. Commands run in a sandbox. ") || strings.Count(start, "Network access allowed.") != 1 {
		t.Fatal("the compacted start leaves out the present sandbox:", start)
	}
	fixture.runReal(0, "--tools=off", "fifth")
	fixture.runReal(0, "--tools=off", "sixth")
	if start := compacted(); strings.Count(start, "\n---\nTool access has been revoked.\n") != 1 || strings.Contains(start, "sandbox") {
		t.Fatal("the compacted start leaves out the revoked tools:", start)
	}
	// The change is undone before the next compaction, so the system prompt is right again.
	userSettings(fixture, server, "")
	fixture.runReal(0, "seventh")
	fixture.runReal(0, "eighth")
	if start := compacted(); strings.Contains(start, "sandbox") || strings.Contains(start, "Tool access") {
		t.Fatal("an undone change is still described:", start)
	}
	userSettings(fixture, server, "[sandbox]\nenabled = false\n")
	fixture.runReal(0, "ninth")
	fixture.runReal(0, "tenth")
	if start := compacted(); !strings.Contains(start, "\n---\nCommands no longer run in a sandbox.\n") {
		t.Fatal("the compacted start leaves out that the sandbox is gone:", start)
	}
}

// TestCompactionStatesGrantedTools protects a conversation that started without tools: its system prompt says so forever, so every compacted start after a grant holds the tool rules.
func TestCompactionStatesGrantedTools(t *testing.T) {
	fixture := setup(t)
	server := answering(t)
	userSettings(fixture, server, "")
	skill := filepath.Join(fixture.workingDirectory, ".agents", "skills", "review", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skill), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skill, []byte("---\nname: review\ndescription: Review the change\n---\nLook.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	userSettings(fixture, server, "[tools]\nenabled = false\n")
	fixture.runReal(0, "first")
	userSettings(fixture, server, "")
	fixture.runReal(0, "--trust", "second")
	granted := latestMessage(fixture).Text
	for _, prompt := range []string{"", "third"} {
		if prompt != "" {
			fixture.runReal(0, prompt)
		}
		fixture.runReal(0, "compact")
		start := latestStart(fixture)
		notice, _, _ := strings.Cut(strings.TrimPrefix(granted, "Context changes\n"), "\n---\n")
		if strings.Count(start, notice) != 1 || !strings.Contains(notice, "Use Bash") || !strings.Contains(notice, "[review]") {
			t.Fatalf("after %q the compacted start does not hold the tool rules once: %s\n\nwant: %s", prompt, start, notice)
		}
	}
}
