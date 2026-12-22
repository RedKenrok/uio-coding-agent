package usecase

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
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
	question := strings.Join(trustDetails(trustRequest{Directory: "/repo", Loosened: []string{"lets commands use the network (sandbox.network = true)"}, Sandboxed: true}), "\n")
	if !strings.Contains(question, "The project settings file lets commands use the network (sandbox.network = true).") || !strings.Contains(question, "in the shell sandbox") {
		t.Fatal(question)
	}
	if question = strings.Join(trustDetails(trustRequest{Directory: "/repo"}), "\n"); strings.Contains(question, "project settings file") || !strings.Contains(question, "with your permissions") {
		t.Fatal(question)
	}
}

// TestTrustDetailsWarnsNonProjectAndPreviewsAgents protects Plan 2 items 2 and 3: trusting a parent folder holding multiple Git repos warns with the count (while a Git root does not), and project AGENTS.md shows its byte size and redacted first lines (while a repo without AGENTS.md shows none).
func TestTrustDetailsWarnsNonProjectAndPreviewsAgents(t *testing.T) {
	parent := t.TempDir()
	repoOne := filepath.Join(parent, "repo-one")
	repoTwo := filepath.Join(parent, "repo-two")
	for _, repo := range []string{repoOne, repoTwo} {
		if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	parentDetails := strings.Join(trustDetails(trustRequest{Directory: parent, Discovery: &session.Context{}, Sandboxed: true}), "\n")
	if !strings.Contains(parentDetails, "not a Git repository root; contains 2 Git repositories") {
		t.Fatalf("expected nested repo warning for parent folder:\n%s", parentDetails)
	}
	if !strings.Contains(parentDetails, "Instructions   none") {
		t.Fatalf("expected Instructions none without AGENTS.md:\n%s", parentDetails)
	}

	// A repository root with AGENTS.md shows no non-project warning and previews AGENTS.md size and redacted first lines.
	agentsPath := filepath.Join(repoOne, "AGENTS.md")
	agentsBody := "# Repo rules\nRun make test.\nAuthorization: Bearer supersecretvalue123\n"
	if err := os.WriteFile(agentsPath, []byte(agentsBody), 0o600); err != nil {
		t.Fatal(err)
	}
	repoDetails := strings.Join(trustDetails(trustRequest{
		Directory: repoOne,
		Discovery: &session.Context{
			Git:              true,
			AgentsPath:       agentsPath,
			InstructionFiles: []session.InstructionFile{{Path: agentsPath, Scope: "project"}},
		},
		Sandboxed: true,
	}), "\n")
	if strings.Contains(repoDetails, "not a Git repository root") {
		t.Fatalf("Git root must not show non-project warning:\n%s", repoDetails)
	}
	if !strings.Contains(repoDetails, "AGENTS.md (") || !strings.Contains(repoDetails, "# Repo rules") || !strings.Contains(repoDetails, "Run make test.") {
		t.Fatalf("expected AGENTS.md size and first lines:\n%s", repoDetails)
	}
	if strings.Contains(repoDetails, "supersecretvalue123") || !strings.Contains(repoDetails, "[redacted]") {
		t.Fatalf("expected secret token redacted in AGENTS.md preview:\n%s", repoDetails)
	}
}
