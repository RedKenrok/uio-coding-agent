package e2e

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// TestProjectListings checks the same project boundary for all list forms and search, even with Git worktrees inside another checkout.
func TestProjectListings(t *testing.T) {
	fixture := setup(t)
	root := fixture.workingDirectory
	gitProject(t, fixture, map[string]string{"src/example": "hello"})
	linked := filepath.Join(root, "linked")
	gitCommand(t, fixture, "worktree", "add", "--detach", linked)
	fixture.run(0, "--no-tools", "investigate main")
	fixture.run(0, "name", "main-project")
	fixture.workingDirectory = linked
	fixture.run(0, "--name", "linked-project", "--no-tools", "investigate linked")
	fixture.workingDirectory = filepath.Join(root, "nested")
	if err := os.Mkdir(fixture.workingDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	gitCommand(t, fixture, "init", "-q")
	fixture.run(0, "--name", "nested-project", "--no-tools", "investigate nested")
	if _, refusal := fixture.run(2, "--trust", "still in main"); !strings.Contains(refusal, "this conversation works in "+root+", and you are in "+fixture.workingDirectory) {
		t.Fatal("entering a nested project must be refused:", refusal)
	}
	main := fixture.status()
	fixture.run(0, "clear")
	empty := fixture.status()
	alias := filepath.Join(filepath.Dir(root), "alias")
	if err := os.Symlink(filepath.Join(root, "src"), alias); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = alias
	output, _ := fixture.run(0, "list", "--project", "--json")
	var conversations []store.Conversation
	if err := member(output, "conversations", &conversations); err != nil || len(conversations) != 1 || conversations[0].ID != main.ID || conversations[0].LastActive != main.LastActive {
		t.Fatal(output, err)
	}
	output, _ = fixture.run(0, "search", "investigate", "--project", "--json")
	var result searchResult
	if err := json.Unmarshal([]byte(output), &result); err != nil || len(result.Matches) != 1 || result.Matches[0].Conversation.ID != main.ID {
		t.Fatal(output, err)
	}
	fixture.run(2, "continue", "--project", "main-project")
	fixture.run(2, "continue", "-", "--project")
	if fixture.status().ID != empty.ID {
		t.Fatal("listing changed the attachment")
	}
	fixture.workingDirectory = linked
	output, _ = fixture.run(0, "list", "--project")
	if !strings.Contains(output, "linked-project") || strings.Contains(output, "main-project") || strings.Contains(output, "nested-project") {
		t.Fatal(output)
	}
}

// TestProjectOutsideGit keeps conversations discoverable by stored path after a working folder disappears.
func TestProjectOutsideGit(t *testing.T) {
	fixture := setup(t)
	root := fixture.workingDirectory
	fixture.run(0, "clear")
	if output, _ := fixture.run(0, "list", "--project", "--json"); !strings.Contains(output, `"conversations":[]`) {
		t.Fatal(output)
	}
	folder := filepath.Join(root, "old")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = folder
	fixture.run(0, "--no-tools", "old prompt")
	fixture.workingDirectory = root
	if err := os.Remove(folder); err != nil {
		t.Fatal(err)
	}
	if output, _ := fixture.run(0, "list", "--project"); !strings.Contains(output, "old prompt") || !strings.Contains(output, "*") {
		t.Fatal(output)
	}
}

// TestProjectMismatch refuses a prompt that would run the attached conversation in another project, in every output mode, before anything is stored or sent. A conversation the user names on purpose still runs, and a folder of the same project does not count as another one.
func TestProjectMismatch(t *testing.T) {
	fixture := setup(t)
	pinned := fixture.workingDirectory
	gitProject(t, fixture, map[string]string{"src/example": "hello"})
	fixture.workingDirectory = filepath.Join(pinned, "src")
	fixture.run(0, "--trust", "first")
	fixture.run(0, "name", "original")
	conversation := fixture.status()
	alias := filepath.Join(filepath.Dir(pinned), "alias")
	if err := os.Symlink(pinned, alias); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = alias
	fixture.run(0, "same project through a link")
	linked := filepath.Join(filepath.Dir(pinned), "linked")
	fixture.workingDirectory = pinned
	gitCommand(t, fixture, "worktree", "add", "--detach", linked)
	other := filepath.Join(filepath.Dir(pinned), "other")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = other
	gitProject(t, fixture, map[string]string{"lib/example": "hello"})
	var before int
	if err := fixture.database().QueryRow("SELECT count(*) FROM events").Scan(&before); err != nil {
		t.Fatal(err)
	}
	for _, directory := range []struct{ path, boundary string }{{filepath.Join(other, "lib"), other}, {linked, linked}} {
		fixture.workingDirectory = directory.path
		for _, arguments := range [][]string{{}, {"--no-tools"}, {"-q"}, {"--json"}, {"--json-stream"}} {
			output, diagnostic := fixture.run(2, append(arguments, "again")...)
			wantsJSON := len(arguments) == 1 && (arguments[0] == "--json" || arguments[0] == "--json-stream")
			if (output != "") != wantsJSON || !strings.Contains(diagnostic, "conversation.project_mismatch") || !strings.Contains(diagnostic, pinned) || !strings.Contains(diagnostic, directory.boundary) {
				t.Fatal(arguments, output, diagnostic)
			}
			if wantsJSON && (!strings.Contains(output, `"cause":"conversation.project_mismatch"`) || !strings.Contains(output, `"run_started":false`)) {
				t.Fatal(output)
			}
			for _, advice := range []string{"uio --new", "uio fork --here", "-c REF", "uio clear"} {
				if !strings.Contains(diagnostic, advice) {
					t.Fatal(advice, diagnostic)
				}
			}
		}
	}
	fixture.workingDirectory = filepath.Join(other, "lib")
	inherited := fixture.command("again")
	inherited.Env = append(inherited.Env, "UIO_CONVERSATION="+conversation.ID)
	if output, err := inherited.CombinedOutput(); err == nil || !strings.Contains(string(output), "conversation.project_mismatch") {
		t.Fatal("an inherited UIO_CONVERSATION must not choose another project:", string(output), err)
	}
	var after int
	if err := fixture.database().QueryRow("SELECT count(*) FROM events").Scan(&after); err != nil || after != before {
		t.Fatal("a refused prompt stored events", before, after, err)
	}
	for _, arguments := range [][]string{{"-c", "original"}, {"--name", "original"}} {
		fixture.run(0, append(arguments, "again")...)
	}
	if fixture.status().WorkDir != filepath.Join(pinned, "src") {
		t.Fatal("the refusal changed the pinned directory")
	}
}

// TestExplicitShellKeyKeepsConversation protects UIO_SHELL_KEY as the identity: integrations start each uio in its own short-lived sh -c, whose exit must not end the attachment, so the conversation survives a refused prompt, a trusted prompt and cleanup.
func TestExplicitShellKeyKeepsConversation(t *testing.T) {
	fixture := setup(t)
	inOwnShell := func(code int, arguments ...string) {
		t.Helper()
		// The trailing exit keeps sh from replacing itself with uio, so sh is the owning shell and exits right after.
		command := fixture.command(append([]string{"-c", "\"$0\" \"$@\"; exit $?", binary}, arguments...)...)
		command.Path, command.Args[0] = "/bin/sh", "/bin/sh"
		output, err := command.CombinedOutput()
		got := 0
		if exitError := (*exec.ExitError)(nil); errors.As(err, &exitError) {
			got = exitError.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if got != code {
			t.Fatalf("%q exit %d want %d: %s", arguments, got, code, output)
		}
	}
	inOwnShell(6, "hello")
	inOwnShell(0, "--trust", "hello")
	first := fixture.status()
	inOwnShell(0, "cleanup")
	inOwnShell(0, "--trust", "again")
	if current := fixture.status(); current.ID != first.ID || current.ID == "" {
		t.Fatal("the shell key lost its conversation:", first, current)
	}
}

// TestFirstMessageFlagsAreNotPinned protects one-run flags: --network and --set sandbox.* on the first message count for that run only. The next prompt, a retry and uio settings use the values from before the flags, and the model hears that its network changed.
func TestFirstMessageFlagsAreNotPinned(t *testing.T) {
	for _, flags := range [][]string{{"--network"}, {"--network=on"}, {"--set", "sandbox.network=proxy"}, {"--set", "sandbox.enabled=false"}} {
		t.Run(strings.Join(flags, " "), func(t *testing.T) {
			fixture := setup(t)
			projectConfig(t, fixture.workingDirectory, "[sandbox]\nenabled = true\n")
			server := newChatServer(t, func(_ int, _, _ string) chatReply { return chatReply{text: "ok"} })
			server.configure(fixture, "")
			fixture.runReal(0, append([]string{"--trust"}, append(flags, "first")...)...)
			effective := func() (enabled bool, network string) {
				var settings string
				if err := fixture.database().QueryRow(`SELECT s.payload_json FROM events e JOIN settings_snapshots s ON s.digest=json_extract(e.payload_json,'$.local_settings.settings_digest') WHERE e.kind='user_message' ORDER BY e.id DESC LIMIT 1`).Scan(&settings); err != nil {
					t.Fatal(err)
				}
				var stored struct {
					Effective map[string]any `json:"effective"`
				}
				if err := json.Unmarshal([]byte(settings), &stored); err != nil {
					t.Fatal(err)
				}
				return stored.Effective["sandbox.enabled"].(bool), stored.Effective["sandbox.network"].(string)
			}
			if enabled, network := effective(); enabled && network == "off" {
				t.Fatal("the flag had no effect on its own run")
			}
			for _, arguments := range [][]string{{"second"}, {"retry", "--repeat"}} {
				fixture.runReal(0, arguments...)
				if enabled, network := effective(); !enabled || network != "off" {
					t.Fatalf("%v kept the flag of the first message: enabled %v, network %s", arguments, enabled, network)
				}
			}
			if status, _ := fixture.runReal(0, "status"); strings.Contains(status, "Sandbox pinned") {
				t.Fatal(status)
			}
		})
	}
}

// TestPinnedSandboxWritePathsIgnoredAfterFirstMessage verifies that a continued conversation keeps the sandbox.* settings of its first message even when .agents/uio.toml changes later, reports the pinned difference in settings and status, and blocks writes to newly added write_paths.
func TestPinnedSandboxWritePathsIgnoredAfterFirstMessage(t *testing.T) {
	fixture := setup(t)
	extra := filepath.Join(filepath.Dir(fixture.workingDirectory), "extra-outside")
	if err := os.MkdirAll(extra, 0700); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(extra, "blocked.txt")
	projectConfig(t, fixture.workingDirectory, "[sandbox]\nenabled = true\n")
	server := newChatServer(t, func(count int, _, _ string) chatReply {
		if count == 2 {
			return chatReply{commands: []string{fmt.Sprintf("printf written > %q", targetFile)}}
		}
		return chatReply{text: "ok"}
	})
	server.configure(fixture, "")
	fixture.runReal(0, "--trust", "first")
	conversation := fixture.status()

	// Add write_paths to the project settings file after the first message.
	projectConfig(t, fixture.workingDirectory, fmt.Sprintf("[sandbox]\nenabled = true\nwrite_paths = [%q]\n", extra))

	// Both uio settings and uio status report sandbox.write_paths as pinned and differing from the file.
	settingsJSON, _ := fixture.runReal(0, "settings", "-c", conversation.ID, "--json")
	var settingsView struct {
		PinnedSandboxDifferences []string `json:"pinned_sandbox_differences"`
		Settings                 []struct {
			Key       string `json:"key"`
			Effective any    `json:"effective"`
			Source    struct {
				Kind string `json:"kind"`
			} `json:"source"`
		} `json:"settings"`
	}
	if err := json.Unmarshal([]byte(settingsJSON), &settingsView); err != nil {
		t.Fatal(err, settingsJSON)
	}
	if len(settingsView.PinnedSandboxDifferences) != 1 || settingsView.PinnedSandboxDifferences[0] != "sandbox.write_paths" {
		t.Fatalf("expected pinned_sandbox_differences=[sandbox.write_paths], got %v", settingsView.PinnedSandboxDifferences)
	}
	foundPinned := false
	for _, entry := range settingsView.Settings {
		if entry.Key == "sandbox.write_paths" {
			foundPinned = entry.Source.Kind == "pinned"
			if entry.Effective != nil {
				if items, ok := entry.Effective.([]any); !ok || len(items) != 0 {
					t.Fatalf("expected pinned sandbox.write_paths to stay empty, got %#v", entry.Effective)
				}
			}
		}
	}
	if !foundPinned {
		t.Fatalf("expected sandbox.write_paths source.kind=pinned in %s", settingsJSON)
	}
	settingsText, _ := fixture.runReal(0, "settings", "-c", conversation.ID)
	if !strings.Contains(settingsText, "Sandbox pinned: sandbox.write_paths") || !strings.Contains(settingsText, "(pinned)") {
		t.Fatalf("expected text settings output to report pinned sandbox, got:\n%s", settingsText)
	}

	statusJSON, _ := fixture.runReal(0, "status", "-c", conversation.ID, "--json")
	if !strings.Contains(statusJSON, `"pinned_sandbox_differences":["sandbox.write_paths"]`) {
		t.Fatalf("expected status JSON to include pinned_sandbox_differences, got %s", statusJSON)
	}
	statusText, _ := fixture.runReal(0, "status", "-c", conversation.ID)
	if !strings.Contains(statusText, "Sandbox pinned: sandbox.write_paths") {
		t.Fatalf("expected status text to report pinned sandbox, got:\n%s", statusText)
	}

	// Commands in this conversation still cannot write to the newly added write_paths folder.
	fixture.runReal(0, "--trust", "try writing outside")
	if _, err := os.Stat(targetFile); err == nil {
		t.Fatalf("command wrote %s even though sandbox.write_paths was pinned empty by the first message", targetFile)
	}
}

// TestForkHereMovesProjectWithCachePrefix verifies that uio fork --here moves a conversation from project A to project B while keeping A's exact request prefix, requiring trust in B, appending a notice with B's instructions and skills, running commands in B, and keeping undo for A's runs on the parent.
func TestForkHereMovesProjectWithCachePrefix(t *testing.T) {
	fixture := setup(t)
	projectA := fixture.workingDirectory
	gitProject(t, fixture, map[string]string{"AGENTS.md": "Instructions from project A.\n", "a.txt": "before\n"})

	projectB := filepath.Join(filepath.Dir(projectA), "project-b")
	if err := os.MkdirAll(projectB, 0700); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = projectB
	gitProject(t, fixture, map[string]string{
		"AGENTS.md":                      "Instructions from project B.\n",
		".agents/skills/helper/SKILL.md": "---\nname: helper\ndescription: Helper skill from project B\n---\nUse helper in B.\n",
	})

	server := newChatServer(t, func(count int, _, _ string) chatReply {
		switch count {
		case 1:
			return chatReply{commands: []string{"printf 'after\\n' > a.txt"}}
		case 2:
			return chatReply{text: "done in A"}
		case 3:
			return chatReply{commands: []string{"pwd > b.txt"}}
		default:
			return chatReply{text: "done in B"}
		}
	})
	server.configure(fixture, "")

	// Run first turn in project A, editing a.txt so A has a recorded file run.
	fixture.workingDirectory = projectA
	firstOut, _ := fixture.runReal(0, "--trust", "--json", "edit in A")
	var firstResult struct {
		ConversationID string `json:"conversation_id"`
		RunID          string `json:"run_id"`
	}
	if err := json.Unmarshal([]byte(firstOut), &firstResult); err != nil {
		t.Fatal(err, firstOut)
	}

	// Move shell to project B and fork --here.
	fixture.workingDirectory = projectB
	fixture.runReal(0, "fork", "--here", "moved-to-b")
	forked := fixture.status()
	if forked.WorkDir != projectB {
		t.Fatalf("expected fork work_dir %q, got %q", projectB, forked.WorkDir)
	}

	// Undo on the empty fork refers to the parent conversation.
	_, undoDiagnostic := fixture.runReal(2, "undo")
	if !strings.Contains(undoDiagnostic, firstResult.ConversationID) {
		t.Fatalf("expected undo on moved fork to refer to parent %s, got: %s", firstResult.ConversationID, undoDiagnostic)
	}

	// Project B needs its own trust before tools run there.
	fixture.runReal(6, "work in B")

	// With --trust, the first prompt in B runs commands in B and keeps A's exact prefix.
	fixture.runReal(0, "--trust", "work in B")
	bBytes, err := os.ReadFile(filepath.Join(projectB, "b.txt"))
	if err != nil {
		t.Fatalf("expected command to write b.txt in project B: %v", err)
	}
	if !strings.Contains(string(bBytes), filepath.Base(projectB)) {
		t.Fatalf("expected command pwd in project B, got %q", string(bBytes))
	}

	requests := server.snapshot()
	if len(requests) < 3 {
		t.Fatalf("expected at least 3 recorded requests, got %d", len(requests))
	}
	decodeMessages := func(body string) []json.RawMessage {
		var payload struct {
			Messages []json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal([]byte(body), &payload); err != nil {
			t.Fatal(err)
		}
		return payload.Messages
	}
	parentMessages := decodeMessages(requests[1])
	forkMessages := decodeMessages(requests[2])
	if len(forkMessages) < len(parentMessages)+2 {
		t.Fatalf("expected fork request to extend parent messages (%d) with assistant, project_changed notice, and user message; got %d", len(parentMessages), len(forkMessages))
	}
	for index := range parentMessages {
		if string(forkMessages[index]) != string(parentMessages[index]) {
			t.Fatalf("fork message %d broke byte-for-byte prefix:\nparent=%s\nfork=%s", index, string(parentMessages[index]), string(forkMessages[index]))
		}
	}
	// The project-change notice immediately precedes the user's new prompt and carries project B's folder, AGENTS.md, and skill.
	noticeMessage := string(forkMessages[len(forkMessages)-2])
	for _, want := range []string{"Use Bash ", ") in " + projectB + ". " + bashRules, "Non-exhaustive list of available Bash commands:", "Delegate with uio, ", "Instructions from project B.", "helper", "replace the ones at the start of the conversation"} {
		if !strings.Contains(noticeMessage, want) {
			t.Fatalf("project-change notice missing %q:\n%s", want, noticeMessage)
		}
	}
	if request := string(forkMessages[len(forkMessages)-1]); !strings.Contains(request, "User request\\nwork in B") || strings.Contains(request, "Context changes") {
		t.Fatal("the message after the notice repeats it:", request)
	}

	// Even after B has its own run, trying to undo A's run from the fork refers to the parent.
	_, undoParentRun := fixture.runReal(2, "undo", "--run", firstResult.RunID)
	if !strings.Contains(undoParentRun, firstResult.ConversationID) {
		t.Fatalf("expected undo --run <runA> in fork to refer to parent %s, got: %s", firstResult.ConversationID, undoParentRun)
	}
}
