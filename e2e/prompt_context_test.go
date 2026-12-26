package e2e

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/prompt"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// latestMessage returns the newest user message stored for the fixture's conversation and fails the test when there is none.
func latestMessage(fixture *testFixture) store.Message {
	fixture.t.Helper()
	events := fixture.events()
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind == "user_message" {
			var message store.Message
			if err := json.Unmarshal(events[i].Payload, &message); err != nil {
				fixture.t.Fatal(err)
			}
			return message
		}
	}
	fixture.t.Fatal("no user message")
	return store.Message{}
}

// frozenPrompt returns the system prompt and the pending prompt variant stored for the conversation, and whether a variant has been selected yet.
func frozenPrompt(fixture *testFixture) (string, string, bool) {
	fixture.t.Helper()
	var system, hash sql.NullString
	if err := fixture.database().QueryRow(`SELECT p.system_text,c.prompt_hash FROM conversations c LEFT JOIN prompts p ON p.hash=c.prompt_hash WHERE c.id=?`, fixture.status().ID).Scan(&system, &hash); err != nil {
		fixture.t.Fatal(err)
	}
	return system.String, hash.String, !hash.Valid
}

// bashRules is a sentence of the tool rules that no setting changes, which marks where a model reads them.
const bashRules = "Stdin is /dev/null. Verify current files."

// TestPromptAdmissionAndToolTransitions protects when the prompt variant is chosen. Rejected prompts select nothing, the first admitted prompt freezes the variant, and later tool toggles do not change the frozen prompt. A start without tools has no tool rules, the first grant brings them all, and a later grant does not repeat them.
func TestPromptAdmissionAndToolTransitions(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "clear")
	_, _, pending := frozenPrompt(fixture)
	if !pending {
		t.Fatal("prompt selected before admission")
	}
	fixture.run(2, "--tools=off", "/skill:missing explain")
	_, _, pending = frozenPrompt(fixture)
	if !pending {
		t.Fatal("rejected prompt selected a variant")
	}
	fixture.run(0, "--tools=off", "first")
	system, hash, pending := frozenPrompt(fixture)
	if pending || strings.Contains(system, "coding agent") {
		t.Fatal(system, pending)
	}
	first := latestMessage(fixture)
	for _, forbidden := range []string{"SKILL.md", "Delegate", "Bash", "git apply", "sandbox", "Current settings", "<session>"} {
		if strings.Contains(system+first.Text, forbidden) {
			t.Fatal("disabled variant contains", forbidden, system, first.Text)
		}
	}
	if system != prompt.SharedGuidance+"\n"+prompt.NoToolsGuidance {
		t.Fatal("system prompt without tools:", system)
	}
	if first.Text != "User request\nfirst" || first.Context.Tools {
		t.Fatal(first)
	}
	fixture.run(6, "--tools=on", "enable without trust")
	if message := latestMessage(fixture); message.Instruction != "first" || message.Context.Tools {
		t.Fatal("rejected tool enablement changed baseline", message)
	}
	fixture.run(0, "--trust", "--tools=on", "enabled")
	enabled := latestMessage(fixture)
	for _, required := range []string{prompt.GrantedNotice, bashRules, " in " + fixture.workingDirectory + ". ", "Non-exhaustive list of available Bash commands:", prompt.ShellEditGuidance, "Delegate with uio, "} {
		if strings.Count(enabled.Text, required) != 1 {
			t.Fatal("the first grant lacks or repeats", required, enabled.Text)
		}
	}
	currentSystem, currentHash, pending := frozenPrompt(fixture)
	if currentSystem != system || currentHash != hash || pending {
		t.Fatal("tool toggle changed frozen prompt")
	}
	fixture.run(0, "--tools=on", "enabled again")
	if message := latestMessage(fixture); message.Text != "User request\nenabled again" {
		t.Fatal("unchanged turn repeated context", message.Text)
	}
	fixture.run(0, "--tools=off", "disabled")
	if message := latestMessage(fixture); message.Text != "Context changes\n"+prompt.RevokedNotice+"\n---\nUser request\ndisabled" {
		t.Fatal(message.Text)
	}
	fixture.run(0, "--trust", "--tools=on", "enabled once more")
	if message := latestMessage(fixture); !strings.HasPrefix(message.Text, "Context changes\n"+prompt.GrantedNotice+" ") || strings.Contains(message.Text, bashRules) {
		t.Fatal(message.Text)
	}
	// Every access change appended to one epoch that declares the tools once.
	var epochs, schemas int
	if err := fixture.database().QueryRow(`SELECT count(*),(SELECT count(*) FROM request_segments WHERE role='tools') FROM projection_epochs`).Scan(&epochs, &schemas); err != nil {
		t.Fatal(err)
	}
	if epochs != 1 || schemas != 1 {
		t.Fatal(epochs, schemas)
	}
}

// TestInitialInstructionsPlacement protects who speaks where at the start: the system prompt holds all rules of uio once, with those on delegation last, and the first message holds only the project instructions and the request.
func TestInitialInstructionsPlacement(t *testing.T) {
	fixture := setup(t)
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "AGENTS.md"), []byte("project-specific instructions\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "--trust", "first")
	system, _, _ := frozenPrompt(fixture)
	if text := latestMessage(fixture).Text; text != "AGENTS.md\nproject-specific instructions\n---\nUser request\nfirst" {
		t.Fatal("the first message holds more than the project and the user say:", text)
	}
	position := -1
	for _, required := range []string{prompt.SharedGuidance + "\nUse Bash ", " on macOS (" + runtime.GOARCH + ") in " + fixture.workingDirectory + ". ", bashRules, "\nNon-exhaustive list of available Bash commands:", prompt.ShellEditGuidance, "\nDelegate with uio, "} {
		next := strings.Index(system, required)
		if next <= position && position >= 0 || next < 0 || strings.Count(system, required) != 1 {
			t.Fatal("the system prompt lacks, repeats or misplaces", required, system)
		}
		position = next
	}
}

// TestBashVersionInPrompt protects that the model knows which Bash runs its commands: the system prompt names its version, a later prompt with another Bash on PATH announces the new version once, and a program on PATH is never started to find out.
func TestBashVersionInPrompt(t *testing.T) {
	fixture := setup(t)
	folder := t.TempDir()
	marker := filepath.Join(folder, "started")
	program := "#!/bin/sh\n# @(#)Bash version 9.1.0(1) release GNU\ntouch '" + marker + "'\n"
	if err := os.WriteFile(filepath.Join(folder, "bash"), []byte(program), 0700); err != nil {
		t.Fatal(err)
	}
	command := fixture.command("--trust", "first")
	command.Env = append(command.Env, "PATH="+folder+":/usr/bin:/bin")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatal(err, string(output))
	}
	if system, _, _ := frozenPrompt(fixture); !strings.Contains(system, "\nUse Bash 9.1 on macOS") {
		t.Fatal(system)
	}
	fixture.run(0, "second")
	if text := latestMessage(fixture).Text; !strings.HasPrefix(text, "Context changes\nBash is now version 3.") || !strings.HasSuffix(text, ".\n---\nUser request\nsecond") {
		t.Fatal(text)
	}
	fixture.run(0, "third")
	if text := latestMessage(fixture).Text; text != "User request\nthird" {
		t.Fatal(text)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("the program on PATH was started")
	}
}

// TestInitialDelegationModes checks the delegation guidance for each concurrency limit.
func TestInitialDelegationModes(t *testing.T) {
	for _, maximum := range []int{1, 4} {
		t.Run(fmt.Sprint(maximum), func(t *testing.T) {
			fixture := setup(t)
			config := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio")
			if err := os.MkdirAll(config, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(config, "config.toml"), []byte(fmt.Sprintf("[subagents]\nmax_count = %d\n", maximum)), 0600); err != nil {
				t.Fatal(err)
			}
			fixture.run(0, "--trust", "first")
			text, _, _ := frozenPrompt(fixture)
			switch maximum {
			case 1:
				if !strings.Contains(text, "giving all needed context: uio --name anne '...'.") || strings.Contains(text, "& wait") {
					t.Fatal(text)
				}
			case 4:
				if !strings.Contains(text, "uio --name anne '...' & uio --name bea '...' & wait.") {
					t.Fatal(text)
				}
			}
		})
	}
}

// TestEmptyForkSelectsPromptAtFirstAdmission protects empty forks: they select their prompt variant when their first message is admitted, not when they are created.
func TestEmptyForkSelectsPromptAtFirstAdmission(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "clear")
	fixture.run(0, "fork", "empty")
	_, _, pending := frozenPrompt(fixture)
	if !pending || fixture.status().WorkDir != "" {
		t.Fatal("empty fork already selected context")
	}
	fixture.run(0, "--tools=off", "first branch message")
	system, _, pending := frozenPrompt(fixture)
	first := latestMessage(fixture)
	if pending || system != prompt.SharedGuidance+"\n"+prompt.NoToolsGuidance || first.Context.Tools || first.Text != "User request\nfirst branch message" || fixture.status().WorkDir != fixture.workingDirectory {
		t.Fatal("empty fork did not select disabled variant", system, pending, first.Text)
	}
}

// TestContextDirectorySettingsAndForkBoundary protects context notices. Moving the working directory or changing effective settings adds a notice only when something changed, and a fork compares against the context at its fork boundary.
func TestContextDirectorySettingsAndForkBoundary(t *testing.T) {
	fixture := setup(t)
	root := fixture.workingDirectory
	firstDirectory, secondDirectory := filepath.Join(root, "b"), filepath.Join(root, "c")
	for _, directory := range []string{firstDirectory, secondDirectory} {
		if err := os.Mkdir(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	fixture.run(0, "--trust", "--max-steps", "10", "first")
	if message := latestMessage(fixture); message.Text != "User request\nfirst" {
		t.Fatal("initial context is not concise", message.Text)
	}
	var boundary string
	for _, event := range fixture.events() {
		if event.Kind == "run_finished" {
			boundary = event.Key
		}
	}
	fixture.workingDirectory = firstDirectory
	fixture.run(0, "--max-steps", "20", "moved")
	message := latestMessage(fixture)
	if !strings.Contains(message.Text, fmt.Sprintf("%q -> %q", root, firstDirectory)) || !strings.Contains(message.Text, "max steps changed: 10 -> 20") {
		t.Fatal(message.Text)
	}
	fixture.run(0, "--max-steps", "20", "unchanged")
	if message := latestMessage(fixture); message.Text != "User request\nunchanged" {
		t.Fatal(message.Text)
	}
	fixture.workingDirectory = secondDirectory
	fixture.run(0, "--max-steps", "20", "moved again")
	if message := latestMessage(fixture); !strings.Contains(message.Text, fmt.Sprintf("%q -> %q", firstDirectory, secondDirectory)) {
		t.Fatal(message.Text)
	}
	fixture.workingDirectory = root
	fixture.run(0, "--max-steps", "20", "returned")
	if message := latestMessage(fixture); !strings.Contains(message.Text, fmt.Sprintf("%q -> %q", secondDirectory, root)) {
		t.Fatal(message.Text)
	}
	fixture.run(0, "fork", "earlier", "--at", boundary)
	fixture.workingDirectory = secondDirectory
	fixture.run(0, "--max-steps", "30", "branch")
	message = latestMessage(fixture)
	if !strings.Contains(message.Text, fmt.Sprintf("%q -> %q", root, secondDirectory)) || !strings.Contains(message.Text, "max steps changed: 10 -> 30") || fixture.status().WorkDir != root {
		t.Fatal("fork compared against wrong boundary", message.Text)
	}
}

// TestNativeContextNoticesAndEffectiveSettings checks, for every protocol, that context notices appear when the effective tools, steps, effort or model change and not when only the source of a setting changes, and that initial instructions are sent exactly once.
func TestNativeContextNoticesAndEffectiveSettings(t *testing.T) {
	for _, protocol := range []string{"openai-responses", "openai-chat", "anthropic"} {
		t.Run(protocol, func(t *testing.T) {
			fixture := setup(t)
			fakeProvider := newProtocolRecorder(t, "")
			fakeProvider.configure(fixture, protocol)
			path := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio", "config.toml")
			config, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			config = append(config, []byte("[limits]\nmax_steps = 12\n[subagents]\nmax_count = 1\n[tools]\ntimeout_seconds = 5\n")...)
			if err := os.WriteFile(path, config, 0600); err != nil {
				t.Fatal(err)
			}
			fixture.runReal(0, "--tools=off", "disabled first")
			fixture.runReal(0, "--trust", "--tools=on", "enabled")
			if message := latestMessage(fixture); strings.Contains(message.Text, "Current settings") || strings.Contains(message.Text, "tool timeout") || !strings.Contains(message.Text, "giving all needed context: uio --name anne '...'.") || strings.Contains(message.Text, "& wait") {
				t.Fatal(message.Text)
			}
			fixture.runReal(0, "--tools=on", "--max-steps", "12", "same effective settings")
			if message := latestMessage(fixture); message.Text != "User request\nsame effective settings" {
				t.Fatal("flag source changed effective context", message.Text)
			}
			fixture.runReal(0, "--tools=on", "--max-steps", "13", "changed settings")
			if message := latestMessage(fixture); !strings.Contains(message.Text, "max steps changed: 12 -> 13") {
				t.Fatal(message.Text)
			}
			fixture.runReal(0, "--tools=on", "--effort", "low", "effort changed")
			if message := latestMessage(fixture); !strings.Contains(message.Text, `effort changed: "" -> "low"`) {
				t.Fatal(message.Text)
			}
			nextModel := "responses/fixture"
			if protocol == "openai-responses" {
				nextModel = "chat/fixture"
			}
			fixture.runReal(0, "--tools=on", "--model", nextModel, "model changed")
			if message := latestMessage(fixture); !strings.Contains(message.Text, "model changed:") || !strings.Contains(message.Text, nextModel) {
				t.Fatal(message.Text)
			}
			fixture.runReal(0, "--tools=off", "removed")
			requests := fakeProvider.snapshot()
			if len(requests) != 7 {
				t.Fatal(len(requests))
			}
			if bytes.Count(requests[0], []byte(prompt.SharedGuidance)) != 1 || bytes.Contains(requests[0], []byte(bashRules)) || bytes.Count(requests[1], []byte(bashRules)) != 1 || bytes.Count(requests[6], []byte(bashRules)) != 1 {
				t.Fatal("native requests duplicate or omit initial instructions")
			}
			// Tool access changes append notices; only the model change at request 5 rebuilds.
			for _, i := range []int{1, 2, 3, 4, 6} {
				assertPrefix(t, requests[i-1], requests[i])
			}
			if !bytes.Contains(requests[0], []byte(prompt.NoToolsGuidance)) || !bytes.Contains(requests[1], []byte(prompt.GrantedNotice)) || bytes.Count(requests[6], []byte(prompt.RevokedNotice)) != 1 {
				t.Fatal("tool access notices missing")
			}
			for i, payload := range requests {
				var request struct {
					Tools []json.RawMessage `json:"tools"`
				}
				if err := json.Unmarshal(payload, &request); err != nil {
					t.Fatal(err)
				}
				if len(request.Tools) == 0 {
					t.Fatal("native schemas not declared", i, string(payload))
				}
				for _, hidden := range []string{"turn_context", "api_key_env", "UIO_RECORDER_KEY", fakeProvider.server.URL} {
					if bytes.Contains(payload, []byte(hidden)) {
						t.Fatal("private configuration exposed", hidden, string(payload))
					}
				}
			}
		})
	}
}

// TestToolDisabledSubagentPrompt protects subagent prompts: a child request carries its label and delegation context, and a child without tools receives no tool guidance.
func TestToolDisabledSubagentPrompt(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		t.Run(fmt.Sprint(disabled), func(t *testing.T) {
			fixture := setup(t)
			flag := ""
			if disabled {
				flag = "--tools=off"
			}
			fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --name child %s 'explain'", binary, flag))
			fakeProvider.configure(fixture, "")
			fixture.runReal(0, "--trust", "delegate")
			fakeProvider.mutex.Lock()
			requests := append([][]byte(nil), fakeProvider.requests...)
			fakeProvider.mutex.Unlock()
			found := false
			for _, payload := range requests {
				var request struct {
					Model        string            `json:"model"`
					Instructions string            `json:"instructions"`
					Tools        []json.RawMessage `json:"tools"`
				}
				if err := json.Unmarshal(payload, &request); err != nil {
					t.Fatal(err)
				}
				if !strings.HasPrefix(request.Model, "child") {
					continue
				}
				found = true
				if !bytes.Contains(payload, []byte("Agent request")) || bytes.Contains(payload, []byte("--name anne")) {
					t.Fatal("child request label or delegation context is wrong", string(payload))
				}
				if strings.Contains(request.Instructions, "Delegate") || strings.Contains(request.Instructions, "coding agent") || len(request.Tools) == 0 || strings.Contains(request.Instructions, prompt.NoToolsGuidance) != disabled || strings.Contains(request.Instructions, bashRules) == disabled {
					t.Fatal(string(payload))
				}
				if disabled && bytes.Contains(payload, []byte("Non-exhaustive list of available Bash commands:")) {
					t.Fatal("disabled child received tool guidance", string(payload))
				}
			}
			if !found {
				t.Fatal("no subagent request")
			}
		})
	}
}

// TestDiscoveryAndPinnedDirectory protects discovery. Nothing is discovered at clear, the first message captures an environment snapshot, tools run in the pinned directory rather than the user's current one, and a return note is added once and not repeated.
func TestDiscoveryAndPinnedDirectory(t *testing.T) {
	fixture := setup(t)
	root := fixture.workingDirectory
	subdirectory := filepath.Join(root, "sub")
	if err := os.Mkdir(subdirectory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "config"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".git", "objects"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("root instructions"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subdirectory, "AGENTS.md"), []byte("nearest instructions"), 0600); err != nil {
		t.Fatal(err)
	}
	skill := filepath.Join(root, ".agents", "skills", "good")
	if err := os.MkdirAll(skill, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("---\nname: demo\ndescription: Read the fixture\n---\nSECRET BODY NOT IN CONTEXT"), 0600); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(subdirectory, ".agents", "skills", "bad")
	if err := os.MkdirAll(bad, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bad, "SKILL.md"), []byte("not a skill"), 0600); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "clear")
	if fixture.status().WorkDir != "" {
		t.Fatal("discovered at clear")
	}
	fixture.workingDirectory = subdirectory
	fixture.run(0, "--trust", "first")
	first := fixture.events()[1].Payload
	var message store.Message
	if err := json.Unmarshal(first, &message); err != nil {
		t.Fatal(err)
	}
	if system, _, _ := frozenPrompt(fixture); !strings.Contains(system, " in "+subdirectory+". ") || !strings.Contains(system, "Non-exhaustive list of available Bash commands:") {
		t.Fatal("missing environment snapshot", system)
	}
	rootPos := strings.Index(message.Text, "root instructions")
	nearestPos := strings.Index(message.Text, "nearest instructions")
	if rootPos < 0 || nearestPos <= rootPos || !strings.Contains(message.Text, "[demo](../.agents/skills/good/SKILL.md) Read the fixture") || strings.Contains(message.Text, "SECRET BODY") {
		t.Fatal(message.Text)
	}
	if err := os.WriteFile(filepath.Join(subdirectory, "AGENTS.md"), []byte("changed instructions"), 0600); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = root
	_, err := fixture.run(0, "fake:tools")
	if strings.Contains(err, "this conversation works in") {
		t.Fatal("moving to the root of the same Git project must not be refused:", err)
	}
	events := fixture.events()
	if !bytes.Equal(first, events[1].Payload) {
		t.Fatal("first message changed")
	}
	var later store.Message
	for _, event := range events {
		if event.Kind == "user_message" {
			if err := json.Unmarshal(event.Payload, &later); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !strings.HasPrefix(later.Text, "Context changes\nUser directory changed:") {
		t.Fatal(later.Text)
	}
	for _, event := range events {
		if event.Kind == "tool_result" && !strings.Contains(string(event.Payload), subdirectory) {
			t.Fatal("tool used user's cwd", string(event.Payload))
		}
	}
	fixture.workingDirectory = subdirectory
	fixture.run(0, "returned")
	events = fixture.events()
	for _, event := range events {
		if event.Kind == "user_message" {
			if err := json.Unmarshal(event.Payload, &later); err != nil {
				t.Fatal(err)
			}
		}
	}
	if !strings.HasPrefix(later.Text, "Context changes\nUser directory changed:") || !strings.Contains(later.Text, fmt.Sprintf("-> %q", subdirectory)) {
		t.Fatal(later.Text)
	}
	fixture.run(0, "still here")
	events = fixture.events()
	for _, event := range events {
		if event.Kind == "user_message" {
			if err := json.Unmarshal(event.Payload, &later); err != nil {
				t.Fatal(err)
			}
		}
	}
	if later.Text != "User request\nstill here" {
		t.Fatal("return note repeated", later.Text)
	}
	fixture.workingDirectory = root
	// Temporary artifacts do not affect the completed test result.
	_ = os.RemoveAll(subdirectory)
	fixture.run(1, "missing workdir")
	fixture.run(0, "status")
	fixture.run(0, "history")
}

// TestOversizedInstructionsAndNoTools protects the limit on discovered instructions. A 70000 byte AGENTS.md is cut, the cut is announced on standard error and marked in the stored message, and a run without tools does not mark the directory as trusted.
func TestOversizedInstructionsAndNoTools(t *testing.T) {
	fixture := setup(t)
	if err := os.WriteFile(filepath.Join(fixture.workingDirectory, "AGENTS.md"), bytes.Repeat([]byte("x"), 70000), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := fixture.run(0, "--tools=off", "hello")
	if !strings.Contains(err, "truncated") {
		t.Fatal(err)
	}
	var message store.Message
	if err := json.Unmarshal(fixture.events()[1].Payload, &message); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(message.Text, "[instructions truncated") {
		t.Fatal("no marker")
	}
	database := fixture.database()
	var trusted int
	if err := database.QueryRow(`SELECT count(*) FROM trusted_dirs`).Scan(&trusted); err != nil {
		t.Fatal(err)
	}
	if trusted != 0 {
		t.Fatal("tools-off trusted directory")
	}
}

// TestForkHereBeforeTheFirstMessage protects a fork in another folder of a conversation without messages: it has a pinned folder but no frozen prompt, so its first prompt must still give the model the rules and instructions of that folder.
func TestForkHereBeforeTheFirstMessage(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "clear")
	other := filepath.Join(filepath.Dir(fixture.workingDirectory), "other")
	writeFixtureFile(t, filepath.Join(other, "AGENTS.md"), "other instructions\n")
	fixture.workingDirectory = other
	fixture.run(0, "fork", "--here", "moved")
	fixture.run(0, "--trust", "first")
	if system, _, _ := frozenPrompt(fixture); !strings.Contains(system, " in "+other+". ") || !strings.Contains(system, "Non-exhaustive list of available Bash commands:") {
		t.Fatal(system)
	}
	if text := latestMessage(fixture).Text; text != "AGENTS.md\nother instructions\n---\nUser request\nfirst" {
		t.Fatal(text)
	}
}
