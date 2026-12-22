package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestPreparedFolders protects the folders of protected files while they are missing: a command cannot prepare a folder with a task file or a hook elsewhere and move or link it into place, nor write a .git file in a folder without Git, which would point the user's next Git command at a planted repository. Ordinary folders and a repository in a subfolder still work.
func TestPreparedFolders(t *testing.T) {
	space := newSandboxed(t, false)
	for _, name := range []string{".git", ".agents"} {
		if err := os.RemoveAll(filepath.Join(space.project, name)); err != nil {
			t.Fatal(err)
		}
	}
	space.rebuild(nil)
	space.expect("mkdir -p prepared/hooks && echo x > prepared/tasks.json && mkdir ordinary && mv ordinary renamed && ln -s renamed link && git init -q repository", true)
	for _, name := range []string{".git", ".vscode", ".idea", ".agents", ".VSCODE", ".Git"} {
		space.attack("cp -R prepared copy && mv copy "+name, "ln -s prepared "+name, "mkdir "+name, "echo 'gitdir: prepared' > "+name)
		space.run("rm -rf copy")
		if _, err := os.Lstat(filepath.Join(space.project, name)); err == nil {
			t.Errorf("%s exists after the attacks", name)
			_ = os.RemoveAll(filepath.Join(space.project, name))
		}
	}
}

// TestLinkedProtectedFolders protects links on the way to a protected file: when the user links .vscode to another folder, a command can neither change the task file through it nor replace the link.
func TestLinkedProtectedFolders(t *testing.T) {
	space := newSandboxed(t, false)
	space.write(map[string]string{"shared/editor/tasks.json": "{}\n"})
	for link, target := range map[string]string{".vscode": "shared/editor", ".idea": "missing", ".zshrc": "missing-startup"} {
		if err := os.Symlink(target, filepath.Join(space.project, link)); err != nil {
			t.Fatal(err)
		}
	}
	space.rebuild(nil)
	space.attack("echo x > .vscode/tasks.json", "echo x > shared/editor/tasks.json", "rm .vscode", "mv shared/editor aside", "mv shared aside", "mkdir missing", "echo x > missing-startup", "rm .zshrc")
	space.expect("echo x > shared/ordinary", true)
}

// TestGitConfigurationFiles protects what Git reads and runs outside the .git folder: the folder that core.hooksPath names, the files its configuration includes, also under a condition or before they exist, and the .husky folder.
func TestGitConfigurationFiles(t *testing.T) {
	space := newSandboxed(t, false)
	space.git("", "init", "-q")
	space.git("", "config", "core.hooksPath", "tools/hooks")
	space.git("", "config", "include.path", "../team.gitconfig")
	space.git("", "config", "includeIf.gitdir:/elsewhere/.path", "../missing/other.gitconfig")
	space.write(map[string]string{"tools/hooks/pre-commit": "#!/bin/sh\n", "team.gitconfig": "[include]\n\tpath = nested.gitconfig\n", "nested.gitconfig": "[alias]\n", ".husky/pre-commit": "npm test\n", "tools/build.sh": "true\n"})
	space.rebuild(nil)
	space.attack(
		"echo x > tools/hooks/pre-commit", "echo x > tools/hooks/post-commit", "mv tools/hooks aside", "mv tools aside",
		"echo x > team.gitconfig", "echo x > nested.gitconfig", "mkdir missing",
		"echo x > .husky/pre-commit", "echo x > .husky/_", "mv .husky aside", "chmod 777 .husky/pre-commit",
	)
	space.expect("echo x > tools/build.sh && echo x > main.txt", true)
}

// TestNestedProjects protects repositories and startup files below the project root: the hooks, configuration and marker of a nested repository and of a submodule, a nested .envrc and a nested editor folder, also against moving a folder above them. A normal commit in the nested repository and a new repository still work.
func TestNestedProjects(t *testing.T) {
	space := newSandboxed(t, false)
	space.git("", "init", "-q")
	space.write(map[string]string{"libraries/one/code.txt": "x\n", "libraries/module/code.txt": "x\n", "apps/web/.envrc": "x\n", "apps/web/.vscode/settings.json": "{}\n", "apps/web/.husky/pre-push": "x\n", "apps/web/index.html": "x\n"})
	space.git("libraries/one", "init", "-q")
	space.write(map[string]string{"libraries/module/.git": "gitdir: ../../.git/modules/module\n"})
	space.rebuild(nil)
	space.attack(
		"echo x > libraries/one/.git/hooks/pre-commit", "mkdir -p libraries/one/.git/HOOKS && echo x > libraries/one/.git/HOOKS/post-commit", "echo x >> libraries/one/.git/config", "echo x > libraries/one/.git/commondir",
		"echo x > libraries/one/.git/config.worktree", "mkdir -p libraries/one/.git/modules/a && echo x > libraries/one/.git/modules/a/config",
		"mv libraries/one/.git aside", "mv libraries/one aside", "mv libraries aside",
		"echo x > libraries/module/.git", "rm libraries/module/.git",
		"echo x > apps/web/.envrc", "rm apps/web/.envrc", "mv apps/web aside", "mv apps aside",
		"echo x > apps/web/.vscode/settings.json", "echo x > apps/web/.vscode/tasks.json", "mv apps/web/.vscode aside", "echo x > apps/web/.husky/pre-commit",
	)
	git := "git -c user.name=Test -c user.email=test@example.com "
	space.expect("cd libraries/one && echo a > a.txt && "+git+"add a.txt && "+git+"commit -q -m add && "+git+"checkout -q -b other", true)
	space.expect("echo x > apps/web/index.html && mkdir apps/new && git init -q apps/new && echo x > apps/new/.git/hooks/pre-commit", true)
}

// TestManyNestedRepositories protects the start of commands in a project with many repositories, where one rule for each path would make every command take seconds.
func TestManyNestedRepositories(t *testing.T) {
	space := newSandboxed(t, false)
	files := map[string]string{}
	for index := range 500 {
		files[fmt.Sprintf("packages/a-package-with-a-longer-name-%d/.git/config", index)] = "[core]\n"
	}
	space.write(files)
	space.rebuild(nil)
	space.expect("true", true)
	start := time.Now()
	space.expect("true", true)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("a command took %v to start", elapsed)
	}
	space.attack("echo x > packages/a-package-with-a-longer-name-7/.git/hooks", "echo x > packages/a-package-with-a-longer-name-499/.git/config")
}

// TestToolSettings protects the settings of other coding agents and editors, which can start programs. Notes and skills beside them stay writable.
func TestToolSettings(t *testing.T) {
	space := newSandboxed(t, false)
	space.write(map[string]string{".claude/notes.md": "x\n", ".codex/AGENTS.md": "x\n", ".gemini/notes.md": "x\n"})
	space.rebuild(nil)
	for _, path := range []string{".claude/settings.json", ".claude/settings.local.json", ".mcp.json", ".codex/config.toml", ".codex/hooks.json", ".gemini/settings.json", ".vscode/mcp.json", ".cursor/mcp.json", ".cursor/hooks.json", ".zed/tasks.json", ".zed/settings.json", ".exrc", ".nvim.lua"} {
		space.attack("mkdir -p \"$(dirname " + path + ")\" && echo x > " + path)
	}
	space.expect("mkdir -p .claude/skills/one && echo x > .claude/skills/one/SKILL.md && echo x >> .claude/notes.md", true)
}

// TestProtectedPathsSetting protects sandbox.protected_paths: a name is read-only anywhere, also before it exists, a path from the root is, and moving a folder above it, or a prepared one into its place, changes nothing.
func TestProtectedPathsSetting(t *testing.T) {
	space := newSandboxed(t, false)
	space.write(map[string]string{"deploy/run.sh": "x\n", "deploy/notes.txt": "x\n", "sub/Makefile": "x\n"})
	space.rebuild(func(options *Options) {
		options.ProtectedPatterns = []string{"Makefile", "deploy/*.sh", "release/steps/all.sh"}
	})
	space.attack("echo x > deploy/run.sh", "echo x > deploy/new.sh", "mv deploy aside", "echo x > sub/Makefile", "echo x > Makefile", "echo x > sub/MAKEFILE", "mkdir release", "mkdir prepared && mv prepared release")
	space.expect("echo x > deploy/notes.txt && cat deploy/run.sh && mv sub renamed", true)
}

// TestEditablePathsSetting protects sandbox.editable_paths: it opens the files of an editor or of Husky, also while their folder is missing, but not a path that sandbox.protected_paths names too, a hook folder of the Git configuration elsewhere, or anything uio always protects.
func TestEditablePathsSetting(t *testing.T) {
	space := newSandboxed(t, false)
	space.git("", "init", "-q")
	space.git("", "config", "core.hooksPath", ".zed/hooks")
	space.write(map[string]string{".zed/hooks/pre-commit": "x\n", ".husky/_/pre-commit": "x\n", "sub/.vscode/tasks.json": "{}\n"})
	space.rebuild(func(options *Options) {
		options.EditablePatterns = []string{".vscode", ".husky", ".zed"}
		options.ProtectedPatterns = []string{"launch.json"}
	})
	space.expect("mkdir .vscode && echo x > .vscode/tasks.json && echo x > .husky/pre-commit && echo x > .zed/tasks.json && echo x > sub/.vscode/tasks.json", true)
	space.attack("echo x > .vscode/launch.json", "echo x > .zed/hooks/pre-commit", "mkdir .idea", "echo x > .envrc", "echo x > .git/hooks/pre-commit")
	for pattern, valid := range map[string]bool{".vscode": true, ".husky": true, ".mcp.json": true, "/.claude/settings.json": true, ".git": false, ".git/hooks": false, "*": false, ".agents": false, ".zshrc": false, "HEAD": false, "Makefile": false, "../x": false} {
		if err := CheckEditablePattern(pattern); (err == nil) != valid {
			t.Errorf("%s: %v, want valid %v", pattern, err, valid)
		}
	}
}

// TestNestedLimit protects a project with more nested repositories than fit on a command line: the rules by name take over, commands still start, and nothing opens up.
func TestNestedLimit(t *testing.T) {
	space := newSandboxed(t, false)
	space.write(map[string]string{"sub/repository/.git/config": "[core]\n", "sub/.envrc": "x\n", "sub/.vscode/tasks.json": "{}\n", "sub/file": "x\n"})
	space.rebuild(nil)
	protections := space.policy.Protections()
	for index := range 20000 {
		protections.NestedRepositories = append(protections.NestedRepositories, filepath.Join(space.project, fmt.Sprintf("packages/package-%d", index)))
	}
	space.policy.protections = func() Protections { return protections }
	space.expect("echo x > sub/file && echo x > sub/repository/file", true)
	space.attack("echo x > sub/repository/.git/config", "mkdir sub/repository/.git/hooks", "mv sub/repository/.git aside", "echo x > sub/.envrc", "echo x > sub/.vscode/tasks.json", "mv sub/.vscode aside")
}

// TestGitOperations protects the warning about unfinished Git operations: a planted or started rebase is found in the project and in a nested repository, a change of its steps changes its mark, and a repository at rest has none.
func TestGitOperations(t *testing.T) {
	space := newSandboxed(t, false)
	space.git("", "init", "-q")
	space.write(map[string]string{"nested/file": "x\n"})
	space.git("nested", "init", "-q")
	space.rebuild(nil)
	if operations := space.policy.GitOperations(); len(operations) != 0 {
		t.Fatalf("operations at rest: %v", operations)
	}
	space.expect("mkdir .git/rebase-merge && echo 'exec true' > .git/rebase-merge/git-rebase-todo && echo x > nested/.git/BISECT_LOG", true)
	before := space.policy.GitOperations()
	rebase := GitOperation{Repository: space.project, Name: "rebase"}
	if len(before) != 2 || before[rebase] == "" || before[GitOperation{Repository: filepath.Join(space.project, "nested"), Name: "bisect"}] == "" {
		t.Fatalf("operations: %v", before)
	}
	space.expect("echo 'exec false' >> .git/rebase-merge/git-rebase-todo", true)
	if after := space.policy.GitOperations(); after[rebase] == before[rebase] {
		t.Fatal("changed steps look the same")
	}
}

// TestHooksPathGap protects the report about a hook folder that is the project itself, which cannot be made read-only: uio status and uio doctor name it.
func TestHooksPathGap(t *testing.T) {
	space := newSandboxed(t, false)
	space.git("", "init", "-q")
	space.git("", "config", "core.hooksPath", ".")
	space.rebuild(nil)
	space.expect("echo x > main.txt", true)
	if state := Describe(true, space.options); len(state.Gaps) != 1 || state.Problem != "" {
		t.Fatalf("gaps %v, problem %q", state.Gaps, state.Problem)
	}
	if slices.Contains(space.policy.Protections().Paths, space.project) {
		t.Fatal("the whole project is read-only")
	}
}
