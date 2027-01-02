package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// storedMessage is what a message keeps of its settings: the start values and subagent choices on the message itself, and the effective settings in the shared snapshot.
type storedMessage struct {
	Start     []core.StartValue
	Subagents map[string]*string
	Effective map[string]any
	Origins   map[string]core.SettingOrigin
}

// startFlags lists the flags of the stored start values, in order.
func (message storedMessage) startFlags() []string {
	flags := []string{}
	for _, value := range message.Start {
		flags = append(flags, value.Argument())
	}
	return flags
}

// latestSettings reads the settings of the newest message in the store whose run has the given role.
func latestSettings(fixture *testFixture, role string) storedMessage {
	fixture.t.Helper()
	var local, snapshot string
	if err := fixture.database().QueryRow(`SELECT json_extract(e.payload_json,'$.local_settings'),s.payload_json FROM events e JOIN runs r ON r.id=e.run_id JOIN settings_snapshots s ON s.digest=json_extract(e.payload_json,'$.local_settings.settings_digest') WHERE e.kind='user_message' AND r.role=? ORDER BY e.id DESC LIMIT 1`, role).Scan(&local, &snapshot); err != nil {
		fixture.t.Fatal(err)
	}
	var kept struct {
		Start     []core.StartValue  `json:"conversation_start"`
		Subagents map[string]*string `json:"kept_subagents"`
	}
	var message storedMessage
	// Settings that share a source are stored as one group; see groupOrigins in internal/store.
	var grouped struct {
		Groups []struct {
			Kind     string   `json:"kind"`
			Path     string   `json:"path"`
			Detail   string   `json:"detail"`
			Settings []string `json:"settings"`
		} `json:"origin_groups"`
	}
	if err := json.Unmarshal([]byte(local), &kept); err != nil {
		fixture.t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(snapshot), &message); err != nil {
		fixture.t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(snapshot), &grouped); err != nil {
		fixture.t.Fatal(err)
	}
	if message.Origins == nil {
		message.Origins = map[string]core.SettingOrigin{}
	}
	for _, group := range grouped.Groups {
		for _, setting := range group.Settings {
			message.Origins[setting] = core.SettingOrigin{Kind: group.Kind, Path: group.Path, Key: setting, Detail: group.Detail}
		}
	}
	message.Start, message.Subagents = kept.Start, kept.Subagents
	return message
}

// expectSetting fails the test when the newest primary message did not run with value for key.
func expectSetting(fixture *testFixture, moment, key string, value any) {
	fixture.t.Helper()
	if got := latestSettings(fixture, "primary").Effective[key]; got != value {
		fixture.t.Fatalf("%s: %s = %v, want %v", moment, key, got, value)
	}
}

// TestStartFlagsStay protects every flag that sticks when it starts a conversation. The next prompt has its value too, a flag of a later prompt replaces it for that prompt alone, and a retry runs with it without changing it.
func TestStartFlagsStay(t *testing.T) {
	for _, testCase := range []struct {
		start    []string
		key      string
		value    any
		replaced []string
		other    any
		notice   string
	}{
		{[]string{"--tools=off"}, "tools.enabled", false, []string{"--tools=on"}, true, "--tools=off"},
		{[]string{"--tools=on"}, "tools.enabled", true, []string{"--tools=off"}, false, "--tools"},
		{[]string{"--network"}, "sandbox.network", "proxy", []string{"--network=off"}, "off", "--network"},
		{[]string{"--network=on"}, "sandbox.network", "on", []string{"--network"}, "proxy", "--network=on"},
		{[]string{"--max-steps", "5"}, "limits.max_steps", 5.0, []string{"--max-steps", "4"}, 4.0, "--max-steps 5"},
		{[]string{"--max-tokens", "2000000"}, "limits.max_tokens", 2000000.0, []string{"--max-tokens", "900000"}, 900000.0, "--max-tokens 2000000"},
		{[]string{"--timeout", "70"}, "limits.timeout_seconds", 70.0, []string{"--timeout", "60"}, 60.0, "--timeout 70"},
		{[]string{"--timeout", "70"}, "limits.timeout_seconds", 70.0, []string{"--timeout", "0"}, 0.0, "--timeout 70"},
		{[]string{"--max-steps", "0"}, "limits.max_steps", 0.0, []string{"--max-steps", "4"}, 4.0, "--max-steps 0"},
		{[]string{"--quiet"}, "output.verbosity", "quiet", []string{"--verbose"}, "verbose", ""},
		{[]string{"--verbose"}, "output.verbosity", "verbose", []string{"--set", "output.verbosity=tools"}, "tools", ""},
		{[]string{"--set", "tools.timeout_seconds=40"}, "tools.timeout_seconds", 40.0, []string{"--set", "tools.timeout_seconds=30"}, 30.0, "--set tools.timeout_seconds=40"},
		{[]string{"--set", "sandbox.enabled=false"}, "sandbox.enabled", false, []string{"--set", "sandbox.enabled=true"}, true, "--set sandbox.enabled=false"},
		{[]string{"--set", "limits.max_steps=9", "--max-steps", "5"}, "limits.max_steps", 5.0, []string{"--set", "limits.max_steps=4"}, 4.0, "--max-steps 5"},
	} {
		t.Run(strings.Join(testCase.start, " "), func(t *testing.T) {
			fixture := setup(t)
			prompt := func(flags []string, text string) string {
				_, diagnostic := fixture.run(0, append(append([]string{"--trust"}, flags...), text)...)
				return diagnostic
			}
			if diagnostic := prompt(testCase.start, "first"); strings.Contains(diagnostic, "this conversation started with") {
				t.Fatal("the first prompt announces its own flags:", diagnostic)
			}
			expectSetting(fixture, "first prompt", testCase.key, testCase.value)
			start := latestSettings(fixture, "primary").Start
			if len(start) != 1 || start[0].Key != testCase.key {
				t.Fatal(start)
			}
			diagnostic := prompt(nil, "second")
			expectSetting(fixture, "next prompt", testCase.key, testCase.value)
			if origin := latestSettings(fixture, "primary").Origins[testCase.key]; origin.Kind != "conversation_start" || origin.Detail != start[0].Flag {
				t.Fatal(origin)
			}
			if testCase.notice != "" && !strings.Contains(diagnostic, "this conversation started with "+testCase.notice+"\n") || testCase.notice == "" && strings.Contains(diagnostic, "this conversation started with") {
				t.Fatal(diagnostic)
			}
			if diagnostic = prompt(testCase.replaced, "third"); strings.Contains(diagnostic, "this conversation started with") {
				t.Fatal("a replaced start value is announced:", diagnostic)
			}
			expectSetting(fixture, "replaced for one prompt", testCase.key, testCase.other)
			prompt(nil, "fourth")
			expectSetting(fixture, "prompt after that", testCase.key, testCase.value)
			fixture.run(0, "retry", "--repeat")
			expectSetting(fixture, "retry", testCase.key, testCase.value)
			if last := latestSettings(fixture, "primary").Start; fmt.Sprint(last) != fmt.Sprint(start) {
				t.Fatal("the start values changed:", start, last)
			}
			if output, _ := fixture.run(0, "--json", "fifth"); strings.Contains(output, "started with") {
				t.Fatal(output)
			}
		})
	}
}

// TestStartNoticeIsSilent protects output that a script or a quiet user reads: neither --json nor a quiet prompt prints the start values.
func TestStartNoticeIsSilent(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "--max-steps", "5", "first")
	for _, flag := range []string{"--json", "--quiet"} {
		if output, diagnostic := fixture.run(0, flag, "again"); strings.Contains(output+diagnostic, "started with") {
			t.Fatal(flag, output, diagnostic)
		}
	}
	if output, diagnostic := fixture.run(0, "history"); strings.Contains(output+diagnostic, "started with") {
		t.Fatal(output, diagnostic)
	}
}

// TestChoicesStayUntilChanged protects the model and effort choices of a conversation. A flag in the middle changes what every later prompt uses, --set of the same setting does exactly the same, and an empty value is a choice too.
func TestChoicesStayUntilChanged(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, "")
	preferenceConfig(t, fixture, fakeProvider, "model = \"recorder/child\"")
	// view reads the choices as status reports them.
	view := func() string {
		t.Helper()
		output, _ := fixture.runReal(0, "status", "--json")
		var conversation struct {
			Model, Effort string
			Subagents     *struct{ Model, Effort *string }
		}
		if err := member(output, "conversation", &conversation); err != nil {
			t.Fatal(err)
		}
		text := conversation.Model + " " + conversation.Effort
		if chosen := conversation.Subagents; chosen != nil {
			for _, part := range []*string{chosen.Model, chosen.Effort} {
				if part == nil {
					text += " -"
				} else {
					text += fmt.Sprintf(" %q", *part)
				}
			}
		}
		return text
	}
	for _, step := range []struct {
		flags []string
		want  string
	}{
		{nil, "recorder/parent low"},
		{[]string{"--subagent-model", "recorder/child-large"}, "recorder/parent low \"recorder/child-large\" -"},
		{nil, "recorder/parent low \"recorder/child-large\" -"},
		{[]string{"--set", "subagents.effort=high"}, "recorder/parent low \"recorder/child-large\" \"high\""},
		{[]string{"--set", "model=recorder/child", "--set", "effort=high"}, "recorder/child high \"recorder/child-large\" \"high\""},
		{nil, "recorder/child high \"recorder/child-large\" \"high\""},
		{[]string{"--set", "effort=high", "--effort", "low"}, "recorder/child low \"recorder/child-large\" \"high\""},
		{[]string{"--subagent-model", ""}, "recorder/child low \"\" \"high\""},
		{nil, "recorder/child low \"\" \"high\""},
	} {
		fixture.runReal(0, append(append([]string{"--trust"}, step.flags...), "task")...)
		if got := view(); got != step.want {
			t.Fatalf("%v: %s, want %s", step.flags, got, step.want)
		}
		if start := latestSettings(fixture, "primary").Start; len(start) != 0 {
			t.Fatal("a choice became a start value:", start)
		}
	}
	// The empty subagent model stands for the main model, which the run records.
	var model string
	if err := fixture.database().QueryRow(`SELECT subagent_model FROM runs ORDER BY rowid DESC LIMIT 1`).Scan(&model); err != nil || model != "child" {
		t.Fatal(model, err)
	}
	if settings, _ := fixture.runReal(0, "settings", "-c", fixture.status().ID, "get", "subagents.effort"); !strings.Contains(settings, "subagents.effort = high  (this conversation)") {
		t.Fatal(settings)
	}
	if status, _ := fixture.runReal(0, "status"); !strings.Contains(status, "Subagents: the main model, effort: high\n") {
		t.Fatal(status)
	}
	fixture.runReal(2, "retry", "--repeat", "--set", "model=recorder/parent")
}

// TestOnePromptFlagsLeaveNothing protects the flags that count once: they, the retention settings and a key command, which can hold a secret, never become start values, and uio says so for the key command.
func TestOnePromptFlagsLeaveNothing(t *testing.T) {
	fixture := setup(t)
	directory := t.TempDir()
	attachment := filepath.Join(directory, "note.txt")
	if err := os.WriteFile(attachment, []byte("note"), 0600); err != nil {
		t.Fatal(err)
	}
	_, diagnostic := fixture.run(0, "--trust", "--file", attachment, "--references", "--no-stdin", "--wait", "--output", filepath.Join(directory, "answer.txt"),
		"--set", "retention.inactive_days=1", "--set", "providers.openai.api_key_command=print-private-value", "first")
	message := latestSettings(fixture, "primary")
	if len(message.Start) != 0 || message.Subagents != nil || message.Effective["retention.inactive_days"] != 1.0 {
		t.Fatal(message.Start, message.Subagents)
	}
	if !strings.Contains(diagnostic, "--set providers.openai.api_key_command counts for this prompt only") || strings.Contains(diagnostic, "print-private-value") {
		t.Fatal(diagnostic)
	}
	_, diagnostic = fixture.run(0, "second")
	if message = latestSettings(fixture, "primary"); message.Effective["retention.inactive_days"] == 1.0 || strings.Contains(diagnostic, "started with") {
		t.Fatal(message.Effective["retention.inactive_days"], diagnostic)
	}
}

// TestStartValueHidesSettings protects how start values and changed settings files meet. The start value wins, also over a stricter file, and status and settings show it. Every other setting follows the file, and the start of the requests stays the same, so the prompt cache keeps working.
func TestStartValueHidesSettings(t *testing.T) {
	fixture := setup(t)
	server := answering(t)
	userSettings(fixture, server, "")
	fixture.runReal(0, "--trust", "--network", "--max-steps", "20", "--set", "checks.commands=echo sk-proj-abcdefghijklmnopqrstuvwxyz0123456789", "first")
	userSettings(fixture, server, "[limits]\nmax_steps = 7\ntimeout_seconds = 90\n[sandbox]\nnetwork = \"off\"\nwrite_paths = [\"/private/tmp\"]\n")
	fixture.runReal(0, "second")
	expectSetting(fixture, "start value", "limits.max_steps", 20.0)
	expectSetting(fixture, "start value", "sandbox.network", "proxy")
	expectSetting(fixture, "settings file", "limits.timeout_seconds", 90.0)
	if text := latestMessage(fixture).Text; strings.Count(text, "Sandbox changed. ") != 1 || !strings.Contains(text, "/private/tmp") {
		t.Fatal(text)
	}
	fixture.runReal(0, "third")
	if text := latestMessage(fixture).Text; text != "User request\nthird" {
		t.Fatal(text)
	}
	requests := server.snapshot()
	for index := 1; index < len(requests); index++ {
		_, earlier := requestParts(t, requests[index-1])
		_, later := requestParts(t, requests[index])
		if !strings.HasPrefix(later, strings.TrimSuffix(earlier, "]")) {
			t.Fatal("the start of the requests changed:", earlier, later)
		}
	}
	reference := fixture.status().ID
	settings, _ := fixture.runReal(0, "settings", "-c", reference)
	for _, line := range []string{"limits.max_steps = 20  (conversation start --max-steps, hides 7 in the user settings)", "sandbox.network = proxy  (conversation start --network, hides off in the user settings)", "limits.timeout_seconds = 90  (user)"} {
		if !strings.Contains(settings, line+"\n") {
			t.Fatal(line, settings)
		}
	}
	if settings, _ = fixture.runReal(0, "settings", "-c", reference, "--max-steps", "3", "get", "limits.max_steps"); !strings.Contains(settings, "limits.max_steps = 3  (flag --max-steps)") {
		t.Fatal(settings)
	}
	status, _ := fixture.runReal(0, "status")
	if !strings.Contains(status, "\nStarted with: --set checks.commands=") || !strings.Contains(status, " --max-steps 20 --network\n") || !strings.Contains(status, "network proxy") || strings.Contains(status, "sk-proj-") {
		t.Fatal(status)
	}
	status, _ = fixture.runReal(0, "status", "--json")
	var conversation struct {
		Start []core.StartValue `json:"conversation_start"`
	}
	if err := member(status, "conversation", &conversation); err != nil || len(conversation.Start) != 3 || conversation.Start[1] != (core.StartValue{Key: "limits.max_steps", Value: 20.0, Flag: "--max-steps"}) || strings.Contains(status, "sk-proj-") {
		t.Fatal(status, err)
	}
	preview, _ := fixture.runReal(0, "--dry-run", "--json", "preview")
	var limits struct {
		Steps int `json:"max_steps"`
	}
	if err := member(preview, "limits", &limits); err != nil || limits.Steps != 20 {
		t.Fatal(preview, err)
	}
	if preview, _ = fixture.runReal(0, "--new", "--dry-run", "--json", "preview"); member(preview, "limits", &limits) != nil || limits.Steps != 7 {
		t.Fatal("a new conversation previews the start values of the attached one:", preview)
	}
}

// TestToolsFlag protects --tools. It wins over settings that disable tools, means on without a value, takes a value only after =, uses the last one when it is repeated, and does not give a model tools that it does not support.
func TestToolsFlag(t *testing.T) {
	fixture := setup(t)
	writeConfig(fixture, "[tools]\nenabled = false\n")
	fixture.run(0, "--trust", "first")
	expectSetting(fixture, "settings file", "tools.enabled", false)
	fixture.run(0, "--trust", "--tools=on", "second")
	expectSetting(fixture, "--tools=on", "tools.enabled", true)
	fixture.run(0, "third")
	expectSetting(fixture, "after --tools=on", "tools.enabled", false)
	fixture.run(0, "--tools=off", "--tools", "fourth")
	expectSetting(fixture, "bare --tools", "tools.enabled", true)
	for _, testCase := range []struct{ flag, want string }{{"--tools=", "--tools requires a nonempty value after ="}, {"--tools=true", "--tools accepts on or off (default on)"}} {
		if _, diagnostic := fixture.run(2, testCase.flag, "task"); !strings.Contains(diagnostic, testCase.want) {
			t.Fatal(testCase, diagnostic)
		}
	}
	fixture.run(2, "--tools", "off", "task")
	if settings, _ := fixture.run(0, "settings", "--tools=on", "get", "tools.enabled"); !strings.Contains(settings, "tools.enabled = true  (flag --tools)") {
		t.Fatal(settings)
	}
}

// TestStartOfOtherConversations protects which conversation a start value belongs to. A fork has the values and choices of its boundary, a fork in another folder keeps only the choices, and a new, cleared or newly named conversation starts again, while --name of an existing one does not.
func TestStartOfOtherConversations(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "--name", "main", "--network", "--subagent-model", "fake/echo", "first")
	fixture.run(0, "continue", "main")
	var boundary string
	for _, event := range fixture.events() {
		if event.Kind == "run_finished" {
			boundary = event.Key
		}
	}
	fixture.run(0, "--subagent-model", "", "later choice")
	flags := func() (string, string) {
		message := latestSettings(fixture, "primary")
		chosen := "none"
		if message.Subagents["model"] != nil {
			chosen = *message.Subagents["model"]
		}
		return strings.Join(message.startFlags(), " "), chosen
	}
	expect := func(moment, start, chosen string) {
		t.Helper()
		if gotStart, gotChosen := flags(); gotStart != start || gotChosen != chosen {
			t.Fatalf("%s: start %q and subagent model %q, want %q and %q", moment, gotStart, gotChosen, start, chosen)
		}
	}
	fixture.run(0, "fork", "earlier", "--at", boundary)
	fixture.run(0, "--max-steps", "5", "in the fork")
	expect("fork", "--network", "fake/echo")
	expectSetting(fixture, "fork", "sandbox.network", "proxy")
	fixture.run(0, "--name", "main", "--max-steps", "5", "existing name")
	expect("existing name", "--network", "")

	root := fixture.workingDirectory
	other := filepath.Join(filepath.Dir(root), "other")
	if err := os.MkdirAll(other, 0700); err != nil {
		t.Fatal(err)
	}
	fixture.workingDirectory = other
	fixture.run(0, "continue", "earlier")
	fixture.run(0, "fork", "moved", "--here")
	if status, _ := fixture.run(0, "status"); strings.Contains(status, "Started with") {
		t.Fatal("a fork in another folder shows the start of its parent:", status)
	}
	fixture.run(0, "--trust", "--max-steps", "6", "moved")
	expect("fork --here", "--max-steps 6", "fake/echo")
	expectSetting(fixture, "fork --here", "sandbox.network", "off")
	fixture.run(0, "after the move")
	expect("second prompt after fork --here", "--max-steps 6", "fake/echo")

	fixture.workingDirectory = root
	fixture.run(0, "continue", "main")
	fixture.run(0, "--new", "--max-steps", "7", "new")
	expect("--new", "--max-steps 7", "none")
	fixture.run(0, "clear")
	fixture.run(0, "--max-steps", "8", "cleared")
	expect("clear", "--max-steps 8", "none")
	fixture.run(0, "--name", "fresh", "--max-steps", "9", "new name")
	expect("new name", "--max-steps 9", "none")
}

// TestOnlyStoredPromptsStart protects what counts as the start. A preview and a prompt that is refused before it is stored set nothing. A stored first prompt sets the values even when it fails or is cancelled.
func TestOnlyStoredPromptsStart(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--dry-run", "--trust", "--tools=off", "preview")
	fixture.run(2, "--tools=off", "/skill:missing explain")
	fixture.run(0, "--trust", "first")
	expectSetting(fixture, "after a refused prompt", "tools.enabled", true)

	fixture = setup(t)
	command, _ := paused(fixture, "after_admission", "cancelled")
	if err := command.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	// The exit code of an interrupted run is checked elsewhere.
	_ = command.Wait()
	fixture.run(0, "--max-steps", "5", "second")
	if start := latestSettings(fixture, "primary").Start; len(start) != 0 {
		t.Fatal("a prompt after the stored first one set the start values:", start)
	}

	fixture = setup(t)
	server := newChatServer(t, func(count int, _, _ string) chatReply {
		if count == 1 {
			return chatReply{status: 400, body: `{"error":{"message":"refused"}}`}
		}
		return chatReply{text: "ok"}
	})
	userSettings(fixture, server, "")
	fixture.runReal(1, "--trust", "--max-steps", "5", "fails")
	fixture.runReal(0, "second")
	expectSetting(fixture, "after a failed first prompt", "limits.max_steps", 5.0)
}

// TestTwoFirstPrompts protects two prompts that create the same named conversation at once. The one that takes the lease second loaded its settings before the conversation existed, so it reads the start again instead of setting its own.
func TestTwoFirstPrompts(t *testing.T) {
	fixture := setup(t)
	project := projectConfig(t, fixture.workingDirectory, "[limits]\nmax_steps = 12\n")
	command := fixture.command("--trust", "--wait", "--name", "shared", "--max-tokens", "900000", "second")
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var diagnostic bytes.Buffer
	command.Stderr = &diagnostic
	if err = command.Start(); err != nil {
		t.Fatal(err)
	}
	// uio reads its settings before its input. A write larger than the pipe holds returns only when uio reads, so its settings are loaded then.
	if _, err = input.Write(bytes.Repeat([]byte("input\n"), 20000)); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "--trust", "--name", "shared", "--network", "first")
	if err = os.WriteFile(project, []byte("[limits]\nmax_steps = 13\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = input.Close(); err != nil {
		t.Fatal(err)
	}
	if err = command.Wait(); err != nil {
		t.Fatal(err, diagnostic.String())
	}
	message := latestSettings(fixture, "primary")
	if flags := message.startFlags(); !slices.Equal(flags, []string{"--network"}) || message.Effective["sandbox.network"] != "proxy" || message.Effective["limits.max_tokens"] != 900000.0 || message.Effective["limits.max_steps"] != 13.0 {
		t.Fatal(flags, message.Effective["sandbox.network"], message.Effective["limits.max_tokens"], message.Effective["limits.max_steps"])
	}
	if !strings.Contains(diagnostic.String(), "this conversation started with --network\n") {
		t.Fatal(diagnostic.String())
	}
}

// TestRetryKeepsStart protects retry. It runs with the start values, never sets any, gives back tools or network only through its own flags, and does not renew extra access that a flag gave one prompt.
func TestRetryKeepsStart(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "--tools=off", "first")
	fixture.run(0, "retry", "--repeat", "--trust", "--tools=on", "--max-steps", "5")
	expectSetting(fixture, "retry --tools=on", "tools.enabled", true)
	fixture.run(0, "second")
	expectSetting(fixture, "prompt after a retry", "tools.enabled", false)
	expectSetting(fixture, "prompt after a retry", "limits.max_steps", 0.0)
	fixture.run(0, "--tools=on", "--network", "--max-steps", "4", "third")
	fixture.run(0, "retry", "--repeat")
	expectSetting(fixture, "retry of extra access", "tools.enabled", false)
	expectSetting(fixture, "retry of extra access", "sandbox.network", "off")
	expectSetting(fixture, "retry of a stricter limit", "limits.max_steps", 4.0)
	fixture.run(0, "--tools=on", "--no-stdin", "fourth")
	fixture.run(0, "retry", "--repeat", "--set", "sandbox.network=on")
	expectSetting(fixture, "retry --set", "sandbox.network", "on")
	if flags := latestSettings(fixture, "primary").startFlags(); !slices.Equal(flags, []string{"--tools=off"}) {
		t.Fatal(flags)
	}

	// The first prompt of a conversation is only stored by the prompt itself, so its retry has nothing to set either.
	fixture = setup(t)
	fixture.run(0, "--trust", "first")
	fixture.run(0, "retry", "--repeat", "--max-steps", "5")
	fixture.run(0, "second")
	expectSetting(fixture, "after a retry with a flag", "limits.max_steps", 0.0)
}

// TestCompactUsesStart protects uio compact: its run has the token limit that the conversation started with.
func TestCompactUsesStart(t *testing.T) {
	fixture := setup(t)
	server := answering(t)
	userSettings(fixture, server, "")
	fixture.runReal(0, "--trust", "--max-tokens", "900000", "--quiet", "first")
	fixture.runReal(0, "second")
	if _, diagnostic := fixture.runReal(0, "compact"); diagnostic == "" {
		t.Fatal("the start value of the verbosity silenced uio compact")
	}
	var limit int
	if err := fixture.database().QueryRow(`SELECT token_limit FROM runs WHERE intent='compaction' ORDER BY rowid DESC LIMIT 1`).Scan(&limit); err != nil || limit != 900000 {
		t.Fatal(limit, err)
	}
}

// TestSubagentStart protects the start values of a subagent. They stay for its later prompts and belong to it alone, but a later root run with stricter limits or a stricter sandbox still holds it to those. A new subagent is held to the root's sandbox in the same way, also with --new.
func TestSubagentStart(t *testing.T) {
	fixture := setup(t)
	fakeProvider := delegateRecorder(t, "")
	fakeProvider.configure(fixture, "[sandbox]\nnetwork = \"proxy\"\n")
	delegate := func(command string, rootFlags ...string) storedMessage {
		t.Helper()
		fakeProvider.mutex.Lock()
		fakeProvider.command = fmt.Sprintf(command, binary)
		fakeProvider.mutex.Unlock()
		fixture.runReal(0, append(append([]string{"--trust"}, rootFlags...), "root task")...)
		if output := toolOutput(fixture); strings.Contains(output, "error: ") {
			t.Fatal(output)
		}
		return latestSettings(fixture, "subagent")
	}
	child := delegate("%q --name worker --max-steps 30 --timeout 300 'first'")
	if flags := child.startFlags(); !slices.Equal(flags, []string{"--max-steps 30", "--timeout 300"}) || child.Effective["limits.max_steps"] != 30.0 || child.Effective["sandbox.network"] != "proxy" {
		t.Fatal(flags, child.Effective["limits.max_steps"])
	}
	if start := latestSettings(fixture, "primary").Start; len(start) != 0 {
		t.Fatal("the flags of a subagent became those of the root:", start)
	}
	if child = delegate("%q --name worker 'second'"); child.Effective["limits.max_steps"] != 30.0 || child.Effective["limits.timeout_seconds"] != 300.0 {
		t.Fatal(child.Effective["limits.max_steps"], child.Effective["limits.timeout_seconds"])
	}
	child = delegate("%q --name worker 'third'", "--max-steps", "10", "--network=off")
	if child.Effective["limits.max_steps"] != 10.0 || child.Effective["sandbox.network"] != "off" || len(child.Start) != 2 {
		t.Fatal(child.Effective["limits.max_steps"], child.Effective["sandbox.network"], child.Start)
	}
	if child = delegate("%q --new 'fresh'", "--network=off"); child.Effective["sandbox.network"] != "off" {
		t.Fatal("a new subagent has more network than its root run:", child.Effective["sandbox.network"], child.Origins["sandbox.network"])
	}
}

// TestConversationWithoutStart protects conversations from before uio kept start values. Their earlier flags were given for one prompt, so the settings files decide and a later flag does not become a start value.
func TestConversationWithoutStart(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "--max-steps", "5", "first")
	database := fixture.database()
	// An event cannot change, so the test lifts that rule to write what an older build stored.
	for _, statement := range []string{`DROP TRIGGER events_append_only`, `UPDATE events SET payload_json=json_remove(payload_json,'$.local_settings.conversation_start') WHERE kind='user_message'`} {
		if _, err := database.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	fixture.run(0, "--max-steps", "6", "second")
	fixture.run(0, "third")
	expectSetting(fixture, "older conversation", "limits.max_steps", 0.0)
	if start := latestSettings(fixture, "primary").Start; len(start) != 0 {
		t.Fatal(start)
	}
}
