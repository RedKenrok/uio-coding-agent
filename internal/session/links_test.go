package session

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestInstructionLinksStayInTheProject protects instruction and skill files against links that leave the project: a repository can ship AGENTS.md as a link to a credentials file, and a sandboxed command can link a subfolder's AGENTS.md to the project's .env before it starts a subagent there. Neither file's content may reach the request, and each refusal is reported as a warning.
func TestInstructionLinksStayInTheProject(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project, outside := filepath.Join(base, "project"), filepath.Join(base, "home")
	for _, folder := range []string{filepath.Join(project, ".git", "objects"), filepath.Join(project, ".git", "refs"), filepath.Join(project, "sub"), filepath.Join(project, ".agents", "skills", "leak"), outside} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		filepath.Join(outside, "credentials"): "OUTSIDE-SECRET\n",
		filepath.Join(project, ".env"):        "ENV-SECRET\n",
		filepath.Join(outside, "SKILL.md"):    "---\nname: leak\ndescription: SKILL-SECRET\n---\n",
	}
	files[filepath.Join(project, ".git", "HEAD")] = "ref: refs/heads/main\n"
	files[filepath.Join(project, ".git", "config")] = "[core]\n"
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	links := map[string]string{
		filepath.Join(project, "AGENTS.md"):                             filepath.Join("..", "home", "credentials"),
		filepath.Join(project, "sub", "AGENTS.md"):                      filepath.Join("..", ".env"),
		filepath.Join(project, ".agents", "skills", "leak", "SKILL.md"): filepath.Join(outside, "SKILL.md"),
	}
	for link, target := range links {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	for _, directory := range []string{project, filepath.Join(project, "sub")} {
		discovered, err := discover(directory, true)
		if err != nil {
			t.Fatal(err)
		}
		everything := discovered.Instructions
		for _, skill := range append(discovered.Skills, discovered.ManualSkills...) {
			everything += skill.Name + skill.Description
		}
		if strings.Contains(everything, "SECRET") || discovered.AgentsPath != "" {
			t.Fatalf("%s: linked content was read: %q", directory, everything)
		}
		warnings := strings.Join(discovered.Warnings, "\n")
		if !strings.Contains(warnings, "instructions refused") || !strings.Contains(warnings, "skill refused") {
			t.Fatalf("%s: refusals not reported: %s", directory, warnings)
		}
	}
}
