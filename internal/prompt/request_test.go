package prompt

import (
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/session"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// TestContextSettingNotices protects which setting changes are shown to the model: none for initial settings, tool and subagent settings only when they apply to the role and tool access, and exact large numbers.
func TestContextSettingNotices(t *testing.T) {
	initial := store.ContextSettings{Model: "provider/model", MaxSteps: 50, MaxSubagents: 4, ToolTimeout: 600, MaxParallel: 8}
	if notices := settingNotices(nil, initial, true, "primary"); len(notices) != 0 {
		t.Fatal("initial settings add noise", notices)
	}
	changed := initial
	changed.MaxSubagents = 1
	changed.ToolTimeout = 5
	changed.MaxParallel = 2
	changed.TokenBudget = 9007199254740993
	changed.MaxSteps = 0
	text := strings.Join(settingNotices(&initial, changed, true, "primary"), "\n")
	for _, expected := range []string{"tool timeout seconds changed: 600 -> 5", "token budget changed: no limit -> 9007199254740993", "max steps changed: 50 -> no limit", "max parallel commands changed: 8 -> 2"} {
		if !strings.Contains(text, expected) {
			t.Fatal(text, expected)
		}
	}
	if text := strings.Join(settingNotices(&initial, changed, false, "primary"), "\n"); strings.Contains(text, "tool timeout") || strings.Contains(text, "subagent") || strings.Contains(text, "parallel") {
		t.Fatal("disabled context exposes tool constraints", text)
	}
	if text := strings.Join(settingNotices(&initial, changed, true, "subagent"), "\n"); strings.Contains(text, "subagent") || strings.Contains(text, "Delegate") {
		t.Fatal("child context exposes delegation preferences", text)
	}
	previous := store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: false, Settings: changed}}
	message := store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: changed}}
	admission := core.Admission{Run: core.Run{RunIdentity: core.RunIdentity{WorkDir: "/repo"}}, Role: core.RolePrimary, SubagentSettings: core.SubagentSettings{MaxSubagents: 1}}
	text = contextNotice(Admission{Previous: &previous, Message: message, Settings: admission, Tools: true})
	if !strings.Contains(text, "giving all needed context: uio --name anne '...'.") || strings.Contains(text, "& wait") || strings.Contains(text, "Current settings") || strings.Contains(text, "tool timeout") || strings.Contains(text, "User directory changed") {
		t.Fatal("newly available delegation is not concise", text)
	}
	previous.Context.Tools = true
	previous.Context.Settings.MaxSubagents = 4
	text = contextNotice(Admission{Previous: &previous, Message: message, Settings: admission, Tools: true})
	if !strings.Contains(text, "giving all needed context: uio --name anne '...'.") || strings.Contains(text, "& wait") {
		t.Fatal("changed delegation limit missing", text)
	}
}

// TestDelegationInstructions protects the delegation guidance for each limit: disabled for zero, an example without a parallel command for one, and the parallel example for more. The text names the limit and no model.
func TestDelegationInstructions(t *testing.T) {
	for maximumSubagents, want := range map[int]string{
		0: "Delegation is disabled this run; you cannot start subagents.",
		1: "Delegate with uio, giving all needed context: uio --name anne '...'. Reuse a name to follow up. Only 1 subagent can be active at a time.",
		4: "Delegate with uio, giving all needed context and separate files or worktrees: uio --name anne '...' & uio --name bea '...' & wait. Reuse a name to follow up. Up to 4 subagents can be active at a time.",
	} {
		if text := Delegation(core.SubagentSettings{MaxSubagents: maximumSubagents, SubagentModel: "fake/echo"}); text != want {
			t.Fatalf("%d: %s", maximumSubagents, text)
		}
	}
}

// TestSubagentSettingsNotices protects what a message says about changed subagent settings: another default model or effort says nothing, another limit is named alone, and the whole guidance returns only when its example changes.
func TestSubagentSettingsNotices(t *testing.T) {
	before := store.ContextSettings{SubagentModel: "fake/echo", MaxSubagents: 4}
	previous := store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: before}}
	for maximum, want := range map[int]string{
		4: "",
		3: "Context changes\nUp to 3 subagents can be active at a time.\n---\n",
		1: "Context changes\n" + Delegation(core.SubagentSettings{MaxSubagents: 1}) + "\n---\n",
	} {
		after := before
		after.SubagentEffort, after.MaxSubagents = "high", maximum
		admission := core.Admission{Run: core.Run{RunIdentity: core.RunIdentity{WorkDir: "/repo"}}, Role: core.RolePrimary, SubagentSettings: core.SubagentSettings{MaxSubagents: maximum, SubagentModel: "fake/echo", SubagentEffort: "high"}}
		if text := contextNotice(Admission{Previous: &previous, Message: store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: after}}, Settings: admission, Tools: true}); text != want {
			t.Fatalf("limit %d: %q, want %q", maximum, text, want)
		}
	}
}

// TestToolAccessNoticesOnTransitionsOnly protects that tool access notices appear only when access changed since the previous message, and that a first message says nothing, because the system prompt states the access that a conversation starts with.
func TestToolAccessNoticesOnTransitionsOnly(t *testing.T) {
	admission := core.Admission{Run: core.Run{RunIdentity: core.RunIdentity{WorkDir: "/repo"}}, Role: core.RolePrimary}
	message := func(tools bool) store.Message {
		return store.Message{Cwd: "/repo", Text: "next", Context: store.TurnContext{Tools: tools}}
	}
	request := func(previous *store.Message, tools bool, initial *session.Context) string {
		text, _ := Request(Admission{Previous: previous, Message: message(tools), Initial: initial, Settings: admission, Tools: tools})
		return text
	}
	initial := &session.Context{Dir: "/repo"}
	if text := request(nil, false, initial); text != "User request\nnext" {
		t.Fatal("first message without tools announces access", text)
	}
	if text := request(nil, true, initial); strings.Contains(text, RevokedNotice) || strings.Contains(text, GrantedNotice) {
		t.Fatal("first message with tools announces access", text)
	}
	for _, step := range []struct {
		before, after bool
		want          string
	}{{true, true, ""}, {true, false, RevokedNotice}, {false, false, ""}, {false, true, GrantedNotice}} {
		previous := message(step.before)
		text := request(&previous, step.after, nil)
		for _, notice := range []string{RevokedNotice, GrantedNotice} {
			if strings.Contains(text, notice) != (notice == step.want) {
				t.Fatalf("%v -> %v: %q", step.before, step.after, text)
			}
		}
		if step.want == "" && text != "User request\nnext" {
			t.Fatalf("unchanged access added text: %q", text)
		}
	}
}

// TestAccessChange protects the note on tool access in a compacted start: it uses the text of the notices, compares the access with what the frozen texts say, and is empty when they still hold or when the latest message already carries the notice. A conversation from before the system prompt named the sandbox has its summary in the opening notes.
func TestAccessChange(t *testing.T) {
	summary := func(network string) string { return SandboxSummary(Sandbox{Network: network}) }
	rules := func(sandbox string) Rules {
		return Rules{Directory: "/repo", Role: core.RolePrimary, Settings: store.ContextSettings{Sandbox: sandbox, EditFormat: "none"}, Subagents: core.SubagentSettings{MaxSubagents: 4}}
	}
	withTools := SystemText(true, rules(summary("off")))
	withoutTools := SystemText(false, rules(""))
	grant := GrantedNotice + "\n" + rules(summary("off")).Text()
	for name, step := range map[string]struct {
		frozen, notes string
		tools         bool
		sandbox       string
		want          string
	}{
		"unchanged":                {withTools, "", true, summary("off"), ""},
		"looser":                   {withTools, "", true, summary("on"), "Sandbox changed. " + summary("on")},
		"looser, quoted":           {withTools, "Context changes\nSandbox changed. " + summary("on") + "\n---\n", true, summary("on"), ""},
		"off":                      {withTools, "", true, "", SandboxOffNotice},
		"turned on":                {SystemText(true, rules("")), "", true, summary("off"), "Sandbox changed. " + summary("off")},
		"never on":                 {SystemText(true, rules("")), "", true, "", ""},
		"revoked":                  {withTools, "", false, summary("on"), RevokedNotice},
		"revoked, quoted":          {withTools, "Context changes\n" + RevokedNotice + "\n---\n", false, summary("off"), ""},
		"never granted":            {withoutTools, "", false, summary("off"), ""},
		"granted":                  {withoutTools, "", true, summary("off"), grant},
		"granted, quoted":          {withoutTools, "Context changes\n" + grant + "\n---\n", true, summary("off"), ""},
		"granted again":            {withoutTools, "Context changes\n" + GrantedNotice + " Use the supplied tool definition.\n---\n", true, summary("off"), grant},
		"old conversation":         {"Old rules.\n" + summary("off") + "\n", "", true, summary("off"), ""},
		"old start without tools":  {"Old rules.\nContext changes\n" + RevokedNotice + "\n---\n", "", false, "", ""},
		"old start, later granted": {"Old rules.\nContext changes\n" + RevokedNotice + "\n---\n", "", true, summary("off"), grant},
	} {
		if got := AccessChange(step.frozen, step.notes, Access{Tools: step.tools, Rules: rules(step.sandbox)}); got != step.want {
			t.Errorf("%s: got %q, want %q", name, got, step.want)
		}
	}
}

// TestFirstMessagesShareProjectContext protects prompt caching: conversations started in the same directory, also by a subagent, open with identical project context, and the message holds nothing else but the request.
func TestFirstMessagesShareProjectContext(t *testing.T) {
	initial := &session.Context{
		Dir: "/repo", Tools: true, OS: "darwin", Arch: "arm64", Commands: []string{"git"},
		AgentsPath: "/repo/AGENTS.md", Instructions: "project instructions",
		Skills: []core.Skill{{Name: "local", Description: "Local work", Path: "/repo/.agents/skills/local/SKILL.md"}},
	}
	primary := core.Admission{Run: core.Run{RunIdentity: core.RunIdentity{WorkDir: "/repo"}}, Role: core.RolePrimary, SubagentSettings: core.SubagentSettings{MaxSubagents: 4}}
	child := core.Admission{Run: core.Run{RunIdentity: core.RunIdentity{WorkDir: "/repo"}}, Role: core.RoleSubagent}
	settings := store.TurnContext{Tools: true, Settings: store.ContextSettings{Sandbox: "Commands run in a sandbox.", Checks: []string{"make test"}, EditFormat: "none", MaxSubagents: 4}}
	context := Context(*initial)
	for label, admission := range map[string]core.Admission{"User request\n": primary, "Agent request\n": child} {
		text, shared := Request(Admission{Message: store.Message{Cwd: "/repo", Text: "first", Context: settings}, Initial: initial, Settings: admission, Tools: true})
		if shared != len(context) || text != context+"---\n"+label+"first" {
			t.Fatal("the first message holds more than the project context and the request:", text)
		}
	}
	if text, shared := Request(Admission{Message: store.Message{Cwd: "/repo", Text: "first", Context: settings}, Initial: &session.Context{Dir: "/repo"}, Settings: primary, Tools: true}); shared != 0 || text != "User request\nfirst" {
		t.Fatal("a project without instructions has a context:", shared, text)
	}
	if later, shared := Request(Admission{Previous: &store.Message{Cwd: "/repo", Context: settings}, Message: store.Message{Cwd: "/repo", Text: "next", Context: settings}, Settings: primary, Tools: true}); shared != 0 || later != "User request\nnext" {
		t.Fatal("later message claims a shared context", shared, later)
	}
}

// TestGrantedRules protects when a message carries the full tool rules: at the first grant of a conversation that started without them, once and with the skills. A later grant stays short, and one in a fork in another folder leaves the rules to the notice of that fork.
func TestGrantedRules(t *testing.T) {
	settings := store.ContextSettings{BashPath: "/bin/bash", BashVersion: "3.2", EditFormat: "none", Sandbox: "Commands run in a sandbox.", Images: true, Checks: []string{"make test"}}
	admission := core.Admission{Run: core.Run{RunIdentity: core.RunIdentity{WorkDir: "/repo"}}, Role: core.RolePrimary, SubagentSettings: core.SubagentSettings{MaxSubagents: 4}}
	granted := &session.Context{Dir: "/repo", Tools: true, Commands: []string{"bash"}, Skills: []core.Skill{{Name: "local", Description: "Local work", Path: "/repo/.agents/skills/local/SKILL.md"}}}
	rules := Rules{Directory: "/repo", Commands: granted.Commands, Settings: settings, Role: admission.Role, Subagents: admission.SubagentSettings}
	message := store.Message{Cwd: "/repo", Text: "next", Context: store.TurnContext{Tools: true, Settings: settings}}
	previous := &store.Message{Cwd: "/repo", Context: store.TurnContext{Settings: store.ContextSettings{EditFormat: "apply_patch", MaxSubagents: 4}}}
	first := "Context changes\n" + GrantedNotice + "\n" + rules.Text() + "\nIf relevant read the file\n- [local](.agents/skills/local/SKILL.md) Local work\n---\n"
	for _, before := range []*store.Message{previous, nil} {
		if text := contextNotice(Admission{Previous: before, Message: message, GrantedDiscovery: granted, Rules: rules, Settings: admission, Tools: true}); text != first {
			t.Fatal(text)
		}
	}
	if text := contextNotice(Admission{Previous: previous, Message: message, Rules: rules, Settings: admission, Tools: true}); strings.Contains(text, "Use Bash") || !strings.Contains(text, GrantedNotice+" Use the supplied tool definition") || !strings.Contains(text, settings.Sandbox) {
		t.Fatal("a later grant repeats the rules or lacks the sandbox:", text)
	}
	message.ProjectNotice = &core.Notice{}
	if text := contextNotice(Admission{Previous: previous, Message: message, Rules: rules, Settings: admission, Tools: true}); text != "Context changes\n"+GrantedNotice+"\n---\n" {
		t.Fatal("a moved fork repeats what its notice holds:", text)
	}
}

// TestBashVersionNotice protects that a change of the Bash version is announced once, and that a conversation that was never told a version, or a version that cannot be read, stays silent.
func TestBashVersionNotice(t *testing.T) {
	admission := core.Admission{Run: core.Run{RunIdentity: core.RunIdentity{WorkDir: "/repo"}}, Role: core.RoleSubagent}
	for _, step := range []struct {
		path, before, after, want string
	}{
		{"/opt/homebrew/bin/bash", "5.3", "3.2", "Bash is now version 3.2."},
		{"/opt/homebrew/bin/bash", "5.3", "5.3", ""},
		{"/opt/homebrew/bin/bash", "5.3", "", ""},
		{"/wrapper", "", "5.3", "Bash is now version 5.3."},
		{"", "", "5.3", ""},
	} {
		previous := store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: store.ContextSettings{BashPath: step.path, BashVersion: step.before}}}
		message := store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: store.ContextSettings{BashPath: "/bin/bash", BashVersion: step.after}}}
		text := contextNotice(Admission{Previous: &previous, Message: message, Settings: admission, Tools: true})
		if step.want == "" && text != "" || step.want != "" && text != "Context changes\n"+step.want+"\n---\n" {
			t.Errorf("%+v: %q", step, text)
		}
	}
}

// TestSandboxText protects what the model learns about the sandbox after the system prompt described it: a later change or turning it off is announced once, also when tools come back in the same message.
func TestSandboxText(t *testing.T) {
	sandbox := SandboxSummary(Sandbox{Network: "off", BuiltinDomains: true, WritePaths: []string{"/srv/shared"}})
	if !strings.Contains(sandbox, "Also writable: /srv/shared.") || !strings.HasSuffix(sandbox, "Network access disallowed.") {
		t.Fatal(sandbox)
	}
	if proxy := SandboxSummary(Sandbox{Network: "proxy", BuiltinDomains: true, AllowedDomains: []string{"example.com"}}); !strings.HasSuffix(proxy, "to package registries, example.com.") {
		t.Fatal("the proxy mode does not name the hosts", proxy)
	}
	admission := core.Admission{Run: core.Run{RunIdentity: core.RunIdentity{WorkDir: "/repo"}}, Role: core.RoleSubagent}
	online := SandboxSummary(Sandbox{Network: "on", BuiltinDomains: true})
	for _, step := range []struct {
		hadTools    bool
		after, want string
	}{{true, online, "Sandbox changed. " + online}, {true, "", SandboxOffNotice}, {false, "", SandboxOffNotice}, {true, sandbox, ""}} {
		previous := store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: step.hadTools, Settings: store.ContextSettings{Sandbox: sandbox}}}
		message := store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: store.ContextSettings{Sandbox: step.after}}}
		text := contextNotice(Admission{Previous: &previous, Message: message, Settings: admission, Tools: true})
		if step.want == "" && text != "" || strings.Count(text, step.want) != 1 && step.want != "" {
			t.Errorf("%+v: %q", step, text)
		}
	}
}

// TestEditFormatGuidance protects the edit guidance: a switch to a model with another format announces the new guidance while an unchanged format adds nothing.
func TestEditFormatGuidance(t *testing.T) {
	settings := store.ContextSettings{Model: "openai/model", EditFormat: "apply_patch"}
	admission := core.Admission{Run: core.Run{RunIdentity: core.RunIdentity{WorkDir: "/repo"}}, Role: core.RoleSubagent}
	previous := store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: settings}}
	switched := settings
	switched.Model, switched.EditFormat = "anthropic/model", "search_replace"
	text := contextNotice(Admission{Previous: &previous, Message: store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: switched}}, Settings: admission, Tools: true})
	if !strings.Contains(text, "Edit format changed to search_replace. "+EditGuidance("search_replace")) {
		t.Fatal("a format change is not announced", text)
	}
	if text = contextNotice(Admission{Previous: &previous, Message: store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: settings}}, Settings: admission, Tools: true}); strings.Contains(text, "Edit format") {
		t.Fatal("an unchanged format is announced", text)
	}
}

// TestEditFormatNone protects a run without apply_patch: a conversation that had it is told that it is gone, also when tools are granted in the same message, and one that gets it back receives the guidance.
func TestEditFormatNone(t *testing.T) {
	admission := core.Admission{Run: core.Run{RunIdentity: core.RunIdentity{WorkDir: "/repo"}}, Role: core.RoleSubagent}
	message := func(tools bool, format string) store.Message {
		return store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: tools, Settings: store.ContextSettings{EditFormat: format}}}
	}
	for _, step := range []struct {
		name     string
		hadTools bool
		from, to string
		want     string
	}{
		{"removed", true, "apply_patch", "none", PatchRemovedNotice},
		{"removed while tools are granted", false, "apply_patch", "none", PatchRemovedNotice},
		{"restored", true, "none", "search_replace", EditGuidance("search_replace")},
	} {
		previous := message(step.hadTools, step.from)
		if text := contextNotice(Admission{Previous: &previous, Message: message(true, step.to), Settings: admission, Tools: true}); strings.Count(text, step.want) != 1 {
			t.Errorf("%s: %s", step.name, text)
		}
	}
	previous := message(true, "none")
	if text := contextNotice(Admission{Previous: &previous, Message: message(true, "none"), Settings: admission, Tools: true}); text != "" {
		t.Error("an unchanged setting is announced", text)
	}
}
