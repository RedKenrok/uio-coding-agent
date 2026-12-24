package usecase

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/prompt"
	"github.com/RedKenrok/uio-coding-agent/internal/session"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// testDependencies opens a fresh store with one attached conversation and returns the dependencies a use case runs with, without tools and with a small step limit.
func testDependencies(t *testing.T) (Dependencies, store.Conversation) {
	t.Helper()
	// A provider key in the developer's shell would change which model a run without a configured model chooses.
	for _, variable := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "OPENROUTER_API_KEY"} {
		t.Setenv(variable, "")
	}
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	conversationStore, err := store.Open(context.Background(), directory, testStoreOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := conversationStore.Close(); err != nil {
			t.Error(err)
		}
	})
	conversation, err := conversationStore.Select(context.Background(), procinfo.Route{Key: "usecase-test"}, store.Selection{}, true)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := models.Load(config.Loaded{Settings: config.Defaults()})
	if err != nil {
		t.Fatal(err)
	}
	catalog.Tools.Enabled, catalog.Limits.MaxSteps = false, 7
	return Dependencies{Store: conversationStore, Catalog: catalog, Presentation: output.NewPresentation("plain", os.Stdout, os.Stderr, false)}, conversation
}

// testStoreOptions opens a store the way the application layer does for a prompt.
func testStoreOptions() store.Options {
	return store.Options{Prompt: prompt.Contract(8), Processes: procinfo.System{}}
}

// TestTrustQuestionNamesLoosenedSandbox protects the trust question of a project whose settings file loosens the sandbox: a cloned repository can ship that file, so the question names each loosened setting, and it says whether Bash runs in the sandbox.
func TestTrustQuestionNamesLoosenedSandbox(t *testing.T) {
	question := strings.Join(trustDetails(trustRequest{Directory: "/repo", Loosened: []string{"lets commands use the network (sandbox.network = true)"}, Sandboxed: true}, wholeRow), "\n")
	if !strings.Contains(question, "The project settings file lets commands use the network (sandbox.network = true).") || !strings.Contains(question, "in the shell sandbox") {
		t.Fatal(question)
	}
	if question = strings.Join(trustDetails(trustRequest{Directory: "/repo"}, wholeRow), "\n"); strings.Contains(question, "project settings file") || !strings.Contains(question, "with your permissions") {
		t.Fatal(question)
	}
}

// wholeRow leaves a line of the trust question as it is, for tests without a terminal to cut it to.
func wholeRow(text string) string { return text }

// TestTrustDetailsWarnsNonProjectAndListsFiles protects what the trust question names: trusting a parent folder holding multiple Git repos warns with the count (while a Git root does not), AGENTS.md shows its size but none of its text, and every skill shows its path, size and redacted description on one line.
func TestTrustDetailsWarnsNonProjectAndListsFiles(t *testing.T) {
	parent := t.TempDir()
	repoOne := filepath.Join(parent, "repo-one")
	repoTwo := filepath.Join(parent, "repo-two")
	for _, repo := range []string{repoOne, repoTwo} {
		if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	parentDetails := strings.Join(trustDetails(trustRequest{Directory: parent, Discovery: &session.Context{}, Sandboxed: true}, wholeRow), "\n")
	if !strings.Contains(parentDetails, "not a Git repository root; contains 2 Git repositories") {
		t.Fatalf("expected nested repo warning for parent folder:\n%s", parentDetails)
	}
	if !strings.Contains(parentDetails, "Instructions   none") {
		t.Fatalf("expected Instructions none without AGENTS.md:\n%s", parentDetails)
	}

	// A repository root with AGENTS.md and a skill shows no non-project warning.
	agentsPath := filepath.Join(repoOne, "AGENTS.md")
	agentsBody := "# Repo rules\nRun make test.\nAuthorization: Bearer supersecretvalue123\n"
	if err := os.WriteFile(agentsPath, []byte(agentsBody), 0o600); err != nil {
		t.Fatal(err)
	}
	skillsPath := filepath.Join(repoOne, ".agents", "skills")
	skillPath := filepath.Join(skillsPath, "deploy", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillPath, []byte("Deploy with make deploy.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var rows []string
	repoDetails := strings.Join(trustDetails(trustRequest{
		Directory: repoOne,
		Discovery: &session.Context{
			Git:              true,
			AgentsPath:       agentsPath,
			InstructionFiles: []session.InstructionFile{{Path: agentsPath, Scope: "project"}},
			SkillsPath:       skillsPath,
			Skills:           []core.Skill{{Name: "deploy", Scope: "project", Path: skillPath, Description: "Deploy the site.\nAuthorization: Bearer supersecretvalue123"}},
		},
		Sandboxed: true,
	}, func(text string) string { rows = append(rows, text); return text }), "\n")
	if strings.Contains(repoDetails, "not a Git repository root") {
		t.Fatalf("Git root must not show non-project warning:\n%s", repoDetails)
	}
	if !strings.Contains(repoDetails, "AGENTS.md (~") || strings.Contains(repoDetails, "Repo rules") {
		t.Fatalf("expected the size of AGENTS.md without its text:\n%s", repoDetails)
	}
	if !strings.Contains(repoDetails, "  Skills         1 in .agents/skills\n") || len(rows) != 1 || !strings.HasPrefix(rows[0], "    .agents/skills/deploy/SKILL.md (~") || !strings.Contains(rows[0], " tokens): Deploy the site. ") {
		t.Fatalf("expected one row for the skill:\n%s", repoDetails)
	}
	if strings.Contains(repoDetails, "supersecretvalue123") || !strings.Contains(repoDetails, "[redacted]") {
		t.Fatalf("expected the secret in the description redacted:\n%s", repoDetails)
	}
}
