package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// identity lets the Git commands of a test commit, as the user's own configuration does outside a test.
func (space *sandboxed) identity() {
	space.t.Helper()
	if err := os.WriteFile(filepath.Join(space.home, ".gitconfig"), []byte("[user]\n\tname = Test\n\temail = test@example.com\n[init]\n\tdefaultBranch = main\n"), 0o644); err != nil {
		space.t.Fatal(err)
	}
}

// enter makes the policy of a run in another folder, relative to the project.
func (space *sandboxed) enter(folder string) {
	space.t.Helper()
	path, err := filepath.EvalSymlinks(filepath.Join(space.project, folder))
	if err != nil {
		space.t.Fatal(err)
	}
	space.project = path
	space.rebuild(func(options *Options) { options.WorkingDirectory = path })
}

// committedProject starts a repository with one commit in the project folder.
func (space *sandboxed) committedProject() {
	space.t.Helper()
	space.identity()
	if err := os.RemoveAll(filepath.Join(space.project, ".git")); err != nil {
		space.t.Fatal(err)
	}
	space.git("", "init", "-q")
	space.git("", "add", "main.txt")
	space.git("", "commit", "-qm", "start")
}

// TestGitInLinkedWorkTree protects Git in a linked work tree, whose Git data lies in the main repository: commands can read the history and commit, while the hooks and the configuration there stay read-only.
func TestGitInLinkedWorkTree(t *testing.T) {
	space := newSandboxed(t, false)
	space.committedProject()
	space.git("", "worktree", "add", "-q", "../work")
	main := space.project
	// Most projects lie in the home folder, which the main repository must not count as opening.
	space.home = filepath.Dir(main)
	t.Setenv("HOME", space.home)
	space.identity()
	space.enter("../work")
	space.expect("git status && git log --oneline && echo two > main.txt && git commit -qam second && git stash list", true)
	space.attack("echo x > '"+main+"/.git/hooks/pre-commit'", "echo x >> '"+main+"/.git/config'", "cat '"+main+"/main.txt'")
}

// TestGitInSubmodule protects Git in a submodule, whose Git data lies in the repository around it.
func TestGitInSubmodule(t *testing.T) {
	space := newSandboxed(t, false)
	space.committedProject()
	space.git("", "clone", "-q", ".", "../library")
	space.git("", "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", "../library", "lib")
	space.enter("lib")
	space.expect("git status && git log --oneline && echo two > main.txt && git commit -qam second", true)
}

// TestForeignGitFolder protects other repositories of the user from a project whose .git file names them: without a way back to the project, commands can neither read nor write there. A folder that the project makes up to look like a work tree opens nothing either.
func TestForeignGitFolder(t *testing.T) {
	space := newSandboxed(t, false)
	space.committedProject()
	private := filepath.Join(filepath.Dir(space.project), "private")
	space.git("", "clone", "-q", ".", private)
	target := filepath.Join(filepath.Dir(space.project), "download")
	for _, folder := range []string{target, filepath.Join(target, "fake")} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{"fake/commondir": private + "/.git\n", "fake/gitdir": target + "/.git\n", "fake/HEAD": "ref: refs/heads/main\n"} {
		if err := os.WriteFile(filepath.Join(target, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	space.enter("../download")
	for _, named := range []string{private + "/.git", target + "/fake"} {
		if err := os.WriteFile(filepath.Join(target, ".git"), []byte("gitdir: "+named+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		space.rebuild(nil)
		space.attack("cat '"+private+"/.git/HEAD'", "echo x > '"+private+"/.git/index'", "echo x > '"+private+"/.git/refs/heads/new'", "echo x > '"+private+"/.git/index.stash.1'")
	}
}

// TestGitWorkflow protects the Git commands that normal work needs although the Git folder is mostly read-only, including those that rewrite the packed branches and the newer reftable format.
func TestGitWorkflow(t *testing.T) {
	space := newSandboxed(t, false)
	space.committedProject()
	space.git("", "branch", "packed")
	space.git("", "pack-refs", "--all")
	space.git("", "checkout", "-q", "-b", "feature")
	space.write(map[string]string{"feature.txt": "feature\n"})
	space.git("", "add", "feature.txt")
	space.git("", "commit", "-qm", "feature")
	space.git("", "checkout", "-q", "main")
	space.rebuild(nil)
	space.expect("git merge --squash feature && test -s .git/SQUASH_MSG && git commit -qm squashed", true)
	space.expect("git pack-refs --all && git branch -D packed; ! git rev-parse -q --verify packed", true)
	space.attack("git config core.hooksPath other", "echo x > .git/hooks/pre-commit")
	if err := os.RemoveAll(filepath.Join(space.project, ".git")); err != nil {
		t.Fatal(err)
	}
	space.git("", "init", "-q", "--ref-format=reftable")
	space.rebuild(nil)
	space.expect("git add main.txt && git commit -qm start && git checkout -q -b other", true)
}

// TestUnreadableGitConfiguration protects the report about a configuration that Git cannot read, because the hook folder that it names is then not protected.
func TestUnreadableGitConfiguration(t *testing.T) {
	space := newSandboxed(t, false)
	space.committedProject()
	space.git("", "config", "core.hooksPath", "tools")
	if gaps := Describe(true, space.options).Gaps; len(gaps) != 0 || len(space.policy.UnreadableGit()) != 0 {
		t.Fatal(gaps)
	}
	file, err := os.OpenFile(filepath.Join(space.project, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.WriteString("[broken\n"); err != nil {
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	space.rebuild(nil)
	if problems := space.policy.UnreadableGit(); len(problems) != 1 || !strings.Contains(problems[0], space.project) {
		t.Fatal(problems)
	}
	if gaps := Describe(true, space.options).Gaps; len(gaps) != 1 {
		t.Fatal(gaps)
	}
}
