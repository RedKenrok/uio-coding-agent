package prompt

import (
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/session"
)

// TestLabeledContextAndRelativePaths protects the project context content: environment, guidance, instruction file, and skills listed with paths relative to the working directory, under one heading.
func TestLabeledContextAndRelativePaths(t *testing.T) {
	snapshot := session.Context{
		Dir: "/home/me/project", Tools: true, OS: "darwin", Arch: "arm64",
		AgentsPath: "/home/me/project/AGENTS.md", Instructions: "project instructions",
		Skills: []core.Skill{
			{Name: "local", Description: "Local work", Path: "/home/me/project/.agents/skills/local/SKILL.md"},
			{Name: "personal", Description: "Personal work", Path: "/home/me/.agents/skills/personal/SKILL.md"},
		},
	}
	text := Context(snapshot)
	for _, expected := range []string{"Environment: darwin/arm64", "Pinned working directory: /home/me/project", "---\nAGENTS.md\n", "- [local](.agents/skills/local/SKILL.md) Local work", "- [personal](../.agents/skills/personal/SKILL.md) Personal work"} {
		if !strings.Contains(text, expected) {
			t.Fatal(expected, text)
		}
	}
	if strings.Contains(text, SharedGuidance) || strings.Contains(text, BashProcessGuidance) {
		t.Fatal("fixed harness guidance must live in the system prompt, not the user context", text)
	}
	if strings.Contains(text, "<session>") || strings.Count(text, "If relevant read the file") != 1 {
		t.Fatal(text)
	}
}

// TestInstructionSectionLayout protects the exact layout of the context, that the role-specific text is kept apart from it so providers can cache the shared prefix, and that a missing AGENTS.md or disabled tools change the text as documented.
func TestInstructionSectionLayout(t *testing.T) {
	snapshot := session.Context{
		Dir: "/repo", Tools: true, OS: "darwin", Arch: "arm64",
		Commands:   []string{"uio", "bash", "head"},
		AgentsPath: "/repo/AGENTS.md", Instructions: "project instructions\n",
		Skills: []core.Skill{{Name: "local", Description: "Local work", Path: "/repo/.agents/skills/local/SKILL.md"}},
	}
	delegation := "Delegate via uio in Bash. Maximum concurrent subagents: 4."
	shared, specific := Opening(snapshot, delegation)
	want := "Environment: darwin/arm64\nPinned working directory: /repo\nNon-exhaustive list of available Bash commands: uio, bash, head.\n---\nAGENTS.md\nproject instructions\n---\nIf relevant read the file\n- [local](.agents/skills/local/SKILL.md) Local work\n"
	if shared != want || specific != "---\n"+delegation+"\n" {
		t.Fatalf("unexpected context layout:\n%s%s", shared, specific)
	}
	instructionSection := strings.SplitN(shared, "---\n", 2)[0]
	if strings.Contains(instructionSection, "\n\n") || strings.Contains(instructionSection, "AGENTS.md") || strings.Contains(shared, "Tool access: enabled") {
		t.Fatal("instructions have redundant spacing or misplaced guidance", shared)
	}
	// A subagent or summary target opens with the same bytes and no role-specific text.
	if other, specific := Opening(snapshot, ""); other != shared || specific != "" {
		t.Fatal("role changed the shared context", other, specific)
	}
	snapshot.AgentsPath = ""
	if text := Context(snapshot); !strings.Contains(text, "---\nAGENTS.md\nNo AGENTS.md was discovered.\n") {
		t.Fatal("missing instruction file not stated", text)
	}
	snapshot.Tools = false
	shared, specific = Opening(snapshot, delegation)
	if strings.Contains(shared, RevokedNotice) || specific != "---\n"+RevokedNotice+"\n" || strings.Contains(shared+specific, "Use Bash.") || strings.Contains(shared+specific, "Non-exhaustive") || strings.Contains(shared+specific, "Delegate via") || strings.Contains(shared, "AGENTS.md") {
		t.Fatal("disabled context contains tool-use instructions", shared, specific)
	}
}

// TestSkillInvocation protects the explicit skill note: the skill path is named, an unknown skill is refused, and a subagent cannot invoke a manual-only skill.
func TestSkillInvocation(t *testing.T) {
	catalog := []core.Skill{{Name: "demo", Description: "Review", Path: "/project/.agents/skills/demo/SKILL.md", DisableModelInvocation: true}}
	note, err := SkillInvocation("demo", catalog, false)
	if err != nil || !strings.Contains(note, "Read /project/.agents/skills/demo/SKILL.md") {
		t.Fatal(note, err)
	}
	if _, err := SkillInvocation("demo", catalog, true); err == nil {
		t.Fatal("subagent invoked manual-only skill")
	}
	if _, err := SkillInvocation("missing", catalog, false); err == nil {
		t.Fatal("unknown skill accepted")
	}
	catalog[0].DisableModelInvocation = false
	if _, err := SkillInvocation("demo", catalog, true); err != nil {
		t.Fatal(err)
	}
}

// TestShellEditGuidance protects that the system prompt explains git apply and sed only to a model without apply_patch, so no model reads about two ways to edit files.
func TestShellEditGuidance(t *testing.T) {
	if !strings.Contains(System, ShellEditGuidance) || strings.Contains(System, "apply_patch") {
		t.Fatal("the default system prompt lacks the shell guidance or names apply_patch", System)
	}
	for _, format := range []string{"apply_patch", "search_replace"} {
		if text := SystemText(format); strings.Contains(text, "git apply") || strings.Contains(text, "sed -i") {
			t.Fatal(format, text)
		}
	}
}
