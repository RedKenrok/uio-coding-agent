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
	text := strings.Join(settingNotices(&initial, changed, true, "primary"), "\n")
	for _, expected := range []string{"tool timeout seconds changed: 600 -> 5", "9007199254740993", "max parallel commands changed: 8 -> 2"} {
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
	text = contextNotice(&previous, message, admission, true, nil)
	if !strings.Contains(text, "giving all needed context: uio --name anne '...'.") || strings.Contains(text, "& wait") || strings.Contains(text, "Current settings") || strings.Contains(text, "tool timeout") || strings.Contains(text, "User directory changed") {
		t.Fatal("newly available delegation is not concise", text)
	}
	previous.Context.Tools = true
	previous.Context.Settings.MaxSubagents = 4
	text = contextNotice(&previous, message, admission, true, nil)
	if !strings.Contains(text, "giving all needed context: uio --name anne '...'.") || strings.Contains(text, "& wait") {
		t.Fatal("changed delegation limit missing", text)
	}
}

// TestDelegationInstructions protects the delegation guidance for each limit: disabled for zero, an example without a parallel command for one, and the parallel example for more. No text names the limit or a model.
func TestDelegationInstructions(t *testing.T) {
	for maximumSubagents, want := range map[int]string{
		0: "Delegation is disabled this run; you cannot start subagents.",
		1: "Delegate with uio, giving all needed context: uio --name anne '...'. Reuse a name to follow up.",
		4: "Delegate with uio, giving all needed context and separate files or worktrees: uio --name anne '...' & uio --name bea '...' & wait. Reuse a name to follow up.",
	} {
		if text := Delegation(core.SubagentSettings{MaxSubagents: maximumSubagents, SubagentModel: "fake/echo"}); text != want {
			t.Fatalf("%d: %s", maximumSubagents, text)
		}
	}
}

// TestSystemPromptLengths protects the fixed system prompt: it holds the shared guidance, Bash process rules and apply_patch edit guidance without duplicating them in the first user message.
func TestSystemPromptLengths(t *testing.T) {
	for _, required := range []string{SharedGuidance, BashProcessGuidance(true), ShellEditGuidance} {
		if !strings.Contains(System, required) {
			t.Fatalf("system prompt missing %q:\n%s", required, System)
		}
	}
	t.Logf("system prompt: %d bytes; project context stays in initial user message", len(System))
}

// TestSubagentDefaultsAreNotAnnounced protects the first message and the notices from the settings of subagents that the guidance leaves out: another default model or effort, and another limit that allows the same commands, say nothing.
func TestSubagentDefaultsAreNotAnnounced(t *testing.T) {
	before := store.ContextSettings{SubagentModel: "fake/echo", MaxSubagents: 4}
	after := before
	after.SubagentEffort, after.MaxSubagents = "high", 3
	admission := core.Admission{Run: core.Run{RunIdentity: core.RunIdentity{WorkDir: "/repo"}}, Role: core.RolePrimary, SubagentSettings: core.SubagentSettings{MaxSubagents: 3, SubagentModel: "fake/echo", SubagentEffort: "high"}}
	previous := store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: before}}
	if text := contextNotice(&previous, store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: after}}, admission, true, nil); text != "" {
		t.Fatal(text)
	}
}

// TestToolAccessNoticesOnTransitionsOnly protects that tool access notices appear only when access changed since the previous message, and that a first message without access counts as a change from the declared tools.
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
	if text := request(nil, false, initial); strings.Count(text, RevokedNotice) != 1 || strings.Contains(text, GrantedNotice) {
		t.Fatal("first message without tools lacks one revoked notice", text)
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

// TestFirstMessagesShareProjectContext protects prompt caching: two conversations started in the same directory open with identical project context, and a subagent shares it up to the delegation guidance, so a provider can serve those bytes from the cache one of them wrote.
func TestFirstMessagesShareProjectContext(t *testing.T) {
	initial := &session.Context{
		Dir: "/repo", Tools: true, OS: "darwin", Arch: "arm64", Commands: []string{"git"},
		AgentsPath: "/repo/AGENTS.md", Instructions: "project instructions",
		Skills: []core.Skill{{Name: "local", Description: "Local work", Path: "/repo/.agents/skills/local/SKILL.md"}},
	}
	primary := core.Admission{Run: core.Run{RunIdentity: core.RunIdentity{WorkDir: "/repo"}}, Role: core.RolePrimary, SubagentSettings: core.SubagentSettings{MaxSubagents: 4}}
	child := core.Admission{Run: core.Run{RunIdentity: core.RunIdentity{WorkDir: "/repo"}}, Role: core.RoleSubagent}
	primaryText, primarySharedLength := Request(Admission{Message: store.Message{Cwd: "/repo", Text: "first"}, Initial: initial, Settings: primary, Tools: true})
	childText, childSharedLength := Request(Admission{Message: store.Message{Cwd: "/repo", Text: "second"}, Initial: initial, Settings: child, Tools: true})
	delegation := Delegation(primary.SubagentSettings) + "\n"
	context, childContext := Context(*initial, "", Delegation(primary.SubagentSettings)), Context(*initial, "", "")
	if primarySharedLength != len(context) || primaryText != context+"---\nUser request\nfirst" || childSharedLength != len(childContext) || childText != childContext+"---\nAgent request\nsecond" {
		t.Fatalf("first messages do not open with the project context:\n%s\n%s", primaryText, childText)
	}
	before, after, found := strings.Cut(context, delegation)
	if !found || before+after != childContext || strings.Contains(before, "---") {
		t.Fatal("the delegation guidance is not the last line before the project instructions", context)
	}
	if later, shared := Request(Admission{Previous: &store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true}}, Message: store.Message{Cwd: "/repo", Text: "next"}, Settings: primary, Tools: true}); shared != 0 || strings.Contains(later, "Pinned working directory") {
		t.Fatal("later message claims a shared context", shared, later)
	}
}

// TestSandboxText protects what the model learns about the sandbox: the first message describes it before the project instructions, and a later change or turning it off is announced once.
func TestSandboxText(t *testing.T) {
	sandbox := SandboxSummary(Sandbox{Network: "off", BuiltinDomains: true, WritePaths: []string{"/srv/shared"}})
	settings := store.ContextSettings{Model: "openai/model", Sandbox: sandbox}
	admission := core.Admission{Run: core.Run{RunIdentity: core.RunIdentity{WorkDir: "/repo"}}, Role: core.RoleSubagent}
	first := Admission{Message: store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: settings}}, Initial: &session.Context{Dir: "/repo"}, Settings: admission, Tools: true}
	if text, shared := Request(first); !strings.Contains(text, sandbox) || !strings.Contains(text[:shared], sandbox) || !strings.Contains(sandbox, "Also writable: /srv/shared.") || !strings.HasSuffix(sandbox, "Network access disallowed.") {
		t.Fatal("the project context lacks the sandbox text", text)
	}
	previous := store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: settings}}
	online := settings
	online.Sandbox = SandboxSummary(Sandbox{Network: "on", BuiltinDomains: true})
	if proxy := SandboxSummary(Sandbox{Network: "proxy", BuiltinDomains: true, AllowedDomains: []string{"example.com"}}); !strings.HasSuffix(proxy, "to package registries, example.com.") {
		t.Fatal("the proxy mode does not name the hosts", proxy)
	}
	if text := contextNotice(&previous, store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: online}}, admission, true, nil); !strings.Contains(text, "Sandbox changed. "+online.Sandbox) {
		t.Fatal("a sandbox change is not announced", text)
	}
	off := settings
	off.Sandbox = ""
	if text := contextNotice(&previous, store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: off}}, admission, true, nil); !strings.Contains(text, "Commands no longer run in a sandbox.") {
		t.Fatal("turning the sandbox off is not announced", text)
	}
	if text := contextNotice(&previous, store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: settings}}, admission, true, nil); strings.Contains(text, "andbox") {
		t.Fatal("an unchanged sandbox is announced", text)
	}
}

// TestBashProcessGuidance protects the Bash rules of the system prompt: bash_session follows the rule it makes an exception to, and a run without the command does not read about it.
func TestBashProcessGuidance(t *testing.T) {
	const with = "Use Bash. Each command starts fresh in the pinned directory. To keep variables, functions and cd for later commands, run scripts with bash_session <<'EOF', one at a time. Stdin is /dev/null. Verify current files.\n"
	const without = "Use Bash. Each command starts fresh in the pinned directory. Stdin is /dev/null. Verify current files.\n"
	for session, want := range map[bool]string{true: with, false: without} {
		if text := ContractFor(8, "none", session).System; !strings.Contains(text, want) {
			t.Errorf("session %t: %s", session, text)
		}
	}
}

// TestEditFormatGuidance protects the edit guidance: the system prompt carries the initial format, the first user message does not duplicate it, and a switch to a model with another format announces the new guidance while an unchanged format adds nothing.
func TestEditFormatGuidance(t *testing.T) {
	settings := store.ContextSettings{Model: "openai/model", EditFormat: "apply_patch"}
	admission := core.Admission{Run: core.Run{RunIdentity: core.RunIdentity{WorkDir: "/repo"}}, Role: core.RoleSubagent}
	if text := SystemText("apply_patch", true); !strings.Contains(text, EditGuidance("apply_patch")) || !strings.Contains(text, "*** Begin Patch") {
		t.Fatal("system prompt lacks the edit guidance", text)
	}
	first := Admission{Message: store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: settings}}, Initial: &session.Context{Dir: "/repo"}, Settings: admission, Tools: true}
	if text, _ := Request(first); strings.Contains(text, "*** Begin Patch") {
		t.Fatal("first user message duplicated system edit guidance", text)
	}
	previous := store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: settings}}
	switched := settings
	switched.Model, switched.EditFormat = "anthropic/model", "search_replace"
	text := contextNotice(&previous, store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: switched}}, admission, true, nil)
	if !strings.Contains(text, "Edit format changed to search_replace. "+EditGuidance("search_replace")) {
		t.Fatal("a format change is not announced", text)
	}
	if text = contextNotice(&previous, store.Message{Cwd: "/repo", Context: store.TurnContext{Tools: true, Settings: settings}}, admission, true, nil); strings.Contains(text, "Edit format") {
		t.Fatal("an unchanged format is announced", text)
	}
}

// TestEditFormatNone protects a run without apply_patch: its system prompt does not mention the command, a conversation that had it is told that it is gone, also when tools are granted in the same message, and one that gets it back receives the guidance.
func TestEditFormatNone(t *testing.T) {
	if text := ContractFor(8, "none", true).System; strings.Contains(text, "apply_patch") {
		t.Fatal("the system prompt names apply_patch", text)
	}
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
		if text := contextNotice(&previous, message(true, step.to), admission, true, nil); strings.Count(text, step.want) != 1 {
			t.Errorf("%s: %s", step.name, text)
		}
	}
	previous := message(true, "none")
	if text := contextNotice(&previous, message(true, "none"), admission, true, nil); text != "" {
		t.Error("an unchanged setting is announced", text)
	}
}
