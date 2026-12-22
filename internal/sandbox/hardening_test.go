package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestBuildProtectsWritePathsAndNonGitRoots verifies that sibling repositories in sandbox.write_paths and non-Git folders protect .git, or its hooks and configuration, .envrc, the files of .vscode and .idea that run code, and .agents/uio.toml.
func TestBuildProtectsWritePathsAndNonGitRoots(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	nonGitRoot := filepath.Join(base, "plain")
	siblingRepo := filepath.Join(base, "sibling")
	for _, folder := range []string{nonGitRoot, filepath.Join(siblingRepo, ".git", "hooks")} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(siblingRepo, ".git", "config"), []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	policy, err := Build(Options{
		WorkingDirectory: nonGitRoot,
		DataDirectory:    t.TempDir(),
		Run:              "run1",
		Executable:       "/bin/true",
		WritePaths:       []string{siblingRepo},
	})
	if err != nil {
		t.Fatal(err)
	}
	protections := policy.Protections()
	for _, wanted := range []string{
		filepath.Join(nonGitRoot, ".git"),
		filepath.Join(siblingRepo, ".git", "hooks"),
		filepath.Join(siblingRepo, ".git", "config"),
		filepath.Join(siblingRepo, ".envrc"),
		filepath.Join(siblingRepo, ".vscode", "tasks.json"),
		filepath.Join(siblingRepo, ".idea", "workspace.xml"),
		filepath.Join(siblingRepo, ".agents", "uio.toml"),
	} {
		if !slices.Contains(protections.Paths, wanted) {
			t.Errorf("the protected paths miss %s", wanted)
		}
	}
	if !slices.Contains(policy.GitDirectories, filepath.Join(siblingRepo, ".git")) {
		t.Errorf("policy.GitDirectories missing sibling .git: %v", policy.GitDirectories)
	}
	if !slices.Contains(protections.Pinned, filepath.Join(siblingRepo, ".git")) {
		t.Errorf("the sibling .git is not pinned: %v", protections.Pinned)
	}
	if !slices.Contains(protections.Missing, filepath.Join(siblingRepo, ".vscode")) {
		t.Errorf("the missing .vscode can be created: %v", protections.Missing)
	}
}
