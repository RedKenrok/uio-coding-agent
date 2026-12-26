package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// installSkill copies a skill from the test data into the project and returns the path of its SKILL.md file.
func installSkill(t *testing.T, workingDirectory, name, fixture string) string {
	t.Helper()
	data, err := os.ReadFile("../testdata/skills/" + fixture + ".md")
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(workingDirectory, ".agents/skills", name)
	if err = os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "SKILL.md")
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// firstSkillMessage returns the stored JSON and the decoded form of the first user message of a conversation, with its stored settings snapshot expanded so callers can inspect the captured discovery context and skill catalog.
func firstSkillMessage(fixture *testFixture, id string) ([]byte, store.Message) {
	fixture.t.Helper()
	output, _ := fixture.run(0, "history", "--events", "--settings", "-c", id, "--json")
	var events []struct {
		Kind    string          `json:"kind"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := member(output, "events", &events); err != nil {
		fixture.t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == "user_message" {
			var message store.Message
			if err := json.Unmarshal(event.Payload, &message); err != nil {
				fixture.t.Fatal(err)
			}
			return event.Payload, message
		}
	}
	fixture.t.Fatal("missing first user message")
	return nil, store.Message{}
}

// TestSkillCatalogReplayAndFork protects the frozen skill catalog. The catalog and its stored replay do not change on later prompts, and a fork inherits the snapshot instead of discovering skills again.
func TestSkillCatalogReplayAndFork(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, "")
	fakeProvider.configure(fixture, "")
	path := installSkill(t, fixture.workingDirectory, "folded", "folded")
	installSkill(t, fixture.workingDirectory, "duplicate", "duplicate")
	fixture.run(0, "clear")
	_, stderr := fixture.runReal(0, "-v", "--trust", "first")
	if !strings.Contains(stderr, "duplicate YAML key") || strings.Contains(stderr, "PRIVATE VALUE") {
		t.Fatal(stderr)
	}
	id := fixture.status().ID
	before, message := firstSkillMessage(fixture, id)
	if !strings.Contains(message.Text, "[folded](.agents/skills/folded/SKILL.md) Review files when asked.") || strings.Contains(message.Text, "PRIVATE BODY") || strings.Contains(message.Text, "[duplicate]") {
		t.Fatal(message.Text)
	}
	var segments int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM request_segments s JOIN projection_epochs e ON e.id=s.epoch_id WHERE e.conversation_id=?`, id).Scan(&segments); err != nil {
		t.Fatal(err)
	}
	if segments == 0 {
		t.Fatal("no stored replay")
	}
	var firstSegment []byte
	if err := fixture.database().QueryRow(`SELECT replay_json FROM request_segments s JOIN projection_epochs e ON e.id=s.epoch_id WHERE e.conversation_id=? AND s.role='user' ORDER BY e.id,s.ordinal LIMIT 1`, id).Scan(&firstSegment); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	installSkill(t, fixture.workingDirectory, "quoted", "quoted")
	fixture.runReal(0, "--trust", "later")
	after, _ := firstSkillMessage(fixture, id)
	if !bytes.Equal(before, after) {
		t.Fatal("stored catalog changed")
	}
	var replay []byte
	if err := fixture.database().QueryRow(`SELECT replay_json FROM request_segments s JOIN projection_epochs e ON e.id=s.epoch_id WHERE e.conversation_id=? AND s.role='user' ORDER BY e.id,s.ordinal LIMIT 1`, id).Scan(&replay); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstSegment, replay) {
		t.Fatal("stored replay changed")
	}
	fixture.run(0, "fork", "skill-fork")
	fork := fixture.status().ID
	inherited, _ := firstSkillMessage(fixture, fork)
	if !bytes.Equal(before, inherited) {
		t.Fatal("fork rediscovered skills")
	}
	fixture.runReal(0, "--trust", "fork task")
	inherited, _ = firstSkillMessage(fixture, fork)
	if !bytes.Equal(before, inherited) {
		t.Fatal("fork changed context")
	}
}

// TestSkillWarningsAndDisabledTools protects skill diagnostics. Warnings about a differing name or an unknown field appear only with the verbose flag, a run without tools discovers no skills and prints no skill warnings, and with tools the skill is listed under its display name.
func TestSkillWarningsAndDisabledTools(t *testing.T) {
	fixture := setup(t)
	installSkill(t, fixture.workingDirectory, "compatible", "compatible")
	_, stderr := fixture.run(0, "--trust", "first")
	if strings.Contains(stderr, "name differs") || strings.Contains(stderr, "unknown skill") {
		t.Fatal("verbose diagnostic in ordinary output", stderr)
	}
	fixture.run(0, "clear")
	_, stderr = fixture.run(0, "-v", "--tools=off", "disabled")
	_, message := firstSkillMessage(fixture, fixture.status().ID)
	if strings.Contains(message.Text, "If relevant read the file") || strings.Contains(stderr, "skill") {
		t.Fatal("disabled discovery", message.Text, stderr)
	}
	fixture.run(0, "clear")
	_, stderr = fixture.run(0, "-v", "--trust", "enabled")
	if !strings.Contains(stderr, "name differs") || !strings.Contains(stderr, "unknown skill field") {
		t.Fatal(stderr)
	}
	_, message = firstSkillMessage(fixture, fixture.status().ID)
	if !strings.Contains(message.Text, "[Friendly Review](.agents/skills/compatible/SKILL.md) Review files when asked.") {
		t.Fatal(message.Text)
	}
}

// TestSkillCatalogForSubagent checks that a subagent's first message lists the project skill with its description, including a multi-line one, and never includes the skill body.
func TestSkillCatalogForSubagent(t *testing.T) {
	fixture := setup(t)
	installSkill(t, fixture.workingDirectory, "literal", "literal")
	fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --name child 'read catalog'", binary))
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "primary task")
	var child string
	if err := fixture.database().QueryRow(`SELECT id FROM conversations WHERE origin='subagent'`).Scan(&child); err != nil {
		t.Fatal(err)
	}
	_, message := firstSkillMessage(fixture, child)
	if !strings.Contains(message.Text, "[literal](.agents/skills/literal/SKILL.md) First line\n---\nLast line") || strings.Contains(message.Text, "PRIVATE BODY") {
		t.Fatal(message.Text)
	}
	assertTreeFinished(fixture)
}

// TestSkillTruncationWarningAndConfigDisabled protects the skill description limit and the tools switch. A description over the limit is cut with a warning on standard error and a marker in the message. With tools disabled in the settings file, the first message has no skill or command guidance.
func TestSkillTruncationWarningAndConfigDisabled(t *testing.T) {
	fixture := setup(t)
	path := installSkill(t, fixture.workingDirectory, "folded", "folded")
	if err := os.WriteFile(path, []byte("---\nname: folded\ndescription: "+strings.Repeat("a", 1025)+"\n---\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, stderr := fixture.run(0, "--trust", "first")
	_, message := firstSkillMessage(fixture, fixture.status().ID)
	if !strings.Contains(stderr, "skill description truncated") || !strings.Contains(message.Text, "[description truncated]") {
		t.Fatal(stderr, message.Text)
	}
	fixture.run(0, "clear")
	config := filepath.Join(filepath.Dir(fixture.dataDirectory), "config", "uio")
	if err := os.MkdirAll(config, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config, "config.toml"), []byte("[tools]\nenabled = false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	command := fixture.command("-v", "disabled by config")
	command.Env = append(command.Env, "XDG_CONFIG_HOME="+filepath.Dir(config))
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatal(err, string(output))
	}
	_, message = firstSkillMessage(fixture, fixture.status().ID)
	if strings.Contains(message.Text, "If relevant read the file") || strings.Contains(message.Text, "Non-exhaustive list of available Bash commands:") {
		t.Fatal(message.Text)
	}
}

// TestManualSkillInvocationAndFrozenCatalog protects manual skills. They stay out of the catalog sent to the provider, invoking one does not change the first message, malformed or tool-less invocations are refused with exit code 2, and a fork keeps the skill snapshot.
func TestManualSkillInvocationAndFrozenCatalog(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, "")
	fakeProvider.configure(fixture, "")
	path := installSkill(t, fixture.workingDirectory, "manual", "manual")
	installSkill(t, fixture.workingDirectory, "folded", "folded")
	fixture.runReal(0, "--trust", "first")
	id := fixture.status().ID
	before, message := firstSkillMessage(fixture, id)
	if strings.Contains(message.Text, "MANUAL ONLY") || strings.Contains(message.Text, path) || len(message.Skills) != 2 {
		t.Fatal(message)
	}
	fakeProvider.mutex.Lock()
	for _, request := range fakeProvider.requests {
		if bytes.Contains(request, []byte("MANUAL ONLY")) || bytes.Contains(request, []byte(path)) || bytes.Contains(request, []byte("skill_catalog")) {
			t.Fatal("manual catalog leaked to provider", string(request))
		}
	}
	fakeProvider.mutex.Unlock()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	installSkill(t, fixture.workingDirectory, "quoted", "quoted")
	fixture.runReal(0, "--trust", "/skill:manual check it")
	fakeProvider.mutex.Lock()
	last := append([]byte(nil), fakeProvider.requests[len(fakeProvider.requests)-1]...)
	fakeProvider.mutex.Unlock()
	if !bytes.Contains(last, []byte("Explicitly requested skill: manual")) || !bytes.Contains(last, []byte(path)) || bytes.Contains(last, []byte("PRIVATE MANUAL BODY")) {
		t.Fatal(string(last))
	}
	after, _ := firstSkillMessage(fixture, id)
	if !bytes.Equal(before, after) {
		t.Fatal("invocation changed the first message")
	}
	fixture.run(2, "/skill:quoted new skill")
	fixture.run(2, "--tools=off", "/skill:manual check it")
	fixture.run(0, "fork", "manual-fork")
	fixture.runReal(0, "--trust", "/skill:manual on the fork")
	inherited, _ := firstSkillMessage(fixture, fixture.status().ID)
	if !bytes.Equal(before, inherited) {
		t.Fatal("fork lost the skill snapshot")
	}
	fixture.run(0, "clear")
	installSkill(t, fixture.workingDirectory, "manual", "manual")
	fixture.runReal(0, "--trust", "/skill:manual on first message")
	_, message = firstSkillMessage(fixture, fixture.status().ID)
	if !strings.Contains(message.Text, "Explicitly requested skill: manual") {
		t.Fatal(message.Text)
	}
}

// TestManualSkillsWithDisabledDiscovery protects manual skills in a conversation that started without tools. Invoking a manual skill without tools is refused with exit code 2, the first message lists no skills, and enabling tools on a later turn discovers the catalog so /skill:manual succeeds.
func TestManualSkillsWithDisabledDiscovery(t *testing.T) {
	fixture := setup(t)
	installSkill(t, fixture.workingDirectory, "manual", "manual")
	fixture.run(2, "--tools=off", "/skill:manual first")
	fixture.run(0, "--tools=off", "first without tools")
	_, message := firstSkillMessage(fixture, fixture.status().ID)
	if len(message.Skills) != 0 {
		t.Fatal(message)
	}
	fixture.run(0, "--trust", "--tools=on", "/skill:manual later with tools")
	latest := latestMessage(fixture)
	if !strings.Contains(latest.Text, "Explicitly requested skill: manual") {
		t.Fatal(latest.Text)
	}
}

// TestManualSkillExcludedFromSubagentCatalog checks that a subagent's first message does not list manual-only skills.
func TestManualSkillExcludedFromSubagentCatalog(t *testing.T) {
	fixture := setup(t)
	installSkill(t, fixture.workingDirectory, "manual", "manual")
	fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --name child 'ordinary child task'", binary))
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "primary task")
	var child string
	if err := fixture.database().QueryRow(`SELECT id FROM conversations WHERE origin='subagent'`).Scan(&child); err != nil {
		t.Fatal(err)
	}
	_, message := firstSkillMessage(fixture, child)
	if strings.Contains(message.Text, "MANUAL ONLY") || strings.Contains(message.Text, "If relevant read the file") {
		t.Fatal(message.Text)
	}
	assertTreeFinished(fixture)
}

// TestSubagentCannotInvokeManualSkill protects manual skills from delegation: a subagent that tries to invoke one is refused without a model turn.
func TestSubagentCannotInvokeManualSkill(t *testing.T) {
	fixture := setup(t)
	installSkill(t, fixture.workingDirectory, "manual", "manual")
	fakeProvider := delegateRecorder(t, fmt.Sprintf("%q --name child '/skill:manual run it'", binary))
	fakeProvider.configure(fixture, "")
	fixture.runReal(0, "--trust", "primary task")
	var turns int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM events e JOIN conversations c ON c.id=e.conversation_id WHERE c.origin='subagent' AND e.kind='user_message'`).Scan(&turns); err != nil {
		t.Fatal(err)
	}
	if turns != 0 {
		t.Fatal("subagent manual invocation admitted a turn")
	}
	history, _ := fixture.run(0, "history", "--events")
	if !strings.Contains(history, "manual-only skills must be requested by the user") {
		t.Fatal(history)
	}
	assertTreeFinished(fixture)
}
