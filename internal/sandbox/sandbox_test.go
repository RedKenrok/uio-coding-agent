package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestLeftovers protects what cleanup removes: the folder of a project that no conversation works in, and a temporary, output or session folder of an old run, while a used project's home, young run folders and the folders of a run that is still active stay, however old they are.
func TestLeftovers(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data, used, gone := filepath.Join(base, "data"), filepath.Join(base, "used"), filepath.Join(base, "gone")
	for _, root := range []string{used, gone} {
		for _, folder := range []string{filepath.Join(ProjectFolder(data, root), "home"), filepath.Join(ProjectFolder(data, root), "tmp", "young"), filepath.Join(ProjectFolder(data, root), "tmp", "old"), filepath.Join(ProjectFolder(data, root), "tmp", "active")} {
			if err := os.MkdirAll(folder, 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.MkdirAll(used, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, run := range []string{"young", "old", "active"} {
		if err := os.MkdirAll(SessionFolder(data, run), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(data, "output", run), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * time.Hour)
	for _, folder := range []string{filepath.Join(ProjectFolder(data, used), "tmp", "old"), filepath.Join(data, "output", "old"), SessionFolder(data, "old"), filepath.Join(ProjectFolder(data, used), "tmp", "active"), filepath.Join(data, "output", "active"), SessionFolder(data, "active")} {
		if err := os.Chtimes(folder, old, old); err != nil {
			t.Fatal(err)
		}
	}
	leftovers := Leftovers(data, []string{used}, []string{"active"}, time.Now())
	want := []string{ProjectFolder(data, gone), filepath.Join(ProjectFolder(data, used), "tmp", "old"), filepath.Join(data, "output", "old"), SessionFolder(data, "old")}
	slices.Sort(leftovers)
	slices.Sort(want)
	if !slices.Equal(leftovers, want) {
		t.Fatalf("leftovers %v, want %v", leftovers, want)
	}
}

// TestBuildLinkedWorkTree protects the protected paths of a linked work tree: its hooks and configuration live in the main repository's Git directory, which the work tree's .git file only points to, and a command run from a subfolder still gets the whole work tree. It also checks that the user's extra paths are added, and a missing one skipped.
func TestBuildLinkedWorkTree(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main, tree := filepath.Join(base, "main"), filepath.Join(base, "tree")
	worktreeGit := filepath.Join(main, ".git", "worktrees", "tree")
	for _, folder := range []string{filepath.Join(main, ".git", "hooks"), worktreeGit, filepath.Join(tree, "sub")} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{filepath.Join(tree, ".git"): "gitdir: " + worktreeGit + "\n", filepath.Join(worktreeGit, "commondir"): "../..\n"} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("OPENAI_API_KEY", "secret")
	policy, err := Build(Options{WorkingDirectory: filepath.Join(tree, "sub"), DataDirectory: filepath.Join(base, "data"), Run: "run", ReadPaths: []string{main, filepath.Join(base, "missing")}, WritePaths: []string{filepath.Join(tree, "sub")}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(policy.ReadRoots, main) || slices.Contains(policy.ReadRoots, filepath.Join(base, "missing")) || !slices.Contains(policy.WriteRoots, filepath.Join(tree, "sub")) {
		t.Fatalf("extra paths: readable %v, writable %v", policy.ReadRoots, policy.WriteRoots)
	}
	if policy.Root != tree || !slices.Contains(policy.WriteRoots, tree) {
		t.Fatalf("root %q, writable %v", policy.Root, policy.WriteRoots)
	}
	for _, want := range []string{filepath.Join(main, ".git", "hooks"), filepath.Join(main, ".git", "config"), filepath.Join(tree, ".git"), filepath.Join(tree, ".agents", "uio.toml"), filepath.Join(tree, "HEAD")} {
		if !slices.Contains(policy.Protections().Paths, want) {
			t.Fatalf("%s is not protected: %v", want, policy.Protections().Paths)
		}
	}
	if environment := strings.Join(policy.Env, "\n"); strings.Contains(environment, "secret") || !strings.Contains(environment, "HOME="+policy.Home) {
		t.Fatalf("environment:\n%s", environment)
	}
}

// TestGitIdentity protects the commit identity of sandboxed commands: the user's Git configuration is not readable inside, so the policy reads the name and email the project sees and passes them on.
func TestGitIdentity(t *testing.T) {
	project, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	for _, arguments := range [][]string{{"init", "-q", "."}, {"config", "user.name", "Test Person"}, {"config", "user.email", "person@example.com"}} {
		command := exec.Command("git", arguments...)
		command.Dir = project
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", arguments, err, output)
		}
	}
	policy, err := Build(Options{WorkingDirectory: project, DataDirectory: filepath.Join(project, "data"), Run: "run"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"GIT_AUTHOR_NAME=Test Person", "GIT_COMMITTER_EMAIL=person@example.com"} {
		if !slices.Contains(policy.Environment(), want) {
			t.Fatalf("%s is missing: %v", want, policy.Environment())
		}
	}
}

// TestBuildGoRoot makes a Go on PATH usable wherever it is installed: the folder above its bin folder holds the standard library, so it must be readable, while a bin folder whose go program has no standard library next to it opens nothing.
func TestBuildGoRoot(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	// The Go installation is outside the home folder, as for the tests on GitHub's runners, which point HOME at a temporary folder.
	goInstallation, impostor := filepath.Join(base, "toolcache", "go"), filepath.Join(home, "other")
	for _, folder := range []string{filepath.Join(goInstallation, "bin"), filepath.Join(goInstallation, "src", "runtime"), filepath.Join(impostor, "bin"), filepath.Join(base, "project")} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, program := range []string{filepath.Join(goInstallation, "bin", "go"), filepath.Join(impostor, "bin", "go")} {
		if err := os.WriteFile(program, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", filepath.Join(goInstallation, "bin")+string(filepath.ListSeparator)+filepath.Join(impostor, "bin"))
	policy, err := Build(Options{WorkingDirectory: filepath.Join(base, "project"), DataDirectory: filepath.Join(base, "data"), Run: "run"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(policy.ReadRoots, goInstallation) || slices.Contains(policy.ReadRoots, impostor) {
		t.Fatalf("readable %v", policy.ReadRoots)
	}
}
