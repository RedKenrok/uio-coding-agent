package discovery

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestBoundaries protects the project boundary rules: a plain directory is its own boundary, the nearest Git marker wins, and GIT_DIR in the environment is ignored.
func TestBoundaries(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	subdirectory := filepath.Join(root, "repo", "src")
	if err := os.MkdirAll(subdirectory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("outer"), 0600); err != nil {
		t.Fatal(err)
	}
	paths, err := Locate(subdirectory)
	if err != nil || paths.Kind != "directory" || paths.Boundary != subdirectory || paths.Agents != "" {
		t.Fatal(paths, err)
	}
	repository := filepath.Dir(subdirectory)
	if err := os.Mkdir(filepath.Join(repository, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repository, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repository, ".git", "config"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repository, ".git", "objects"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repository, "AGENTS.md"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", root)
	t.Setenv("GIT_WORK_TREE", root)
	paths, err = Locate(subdirectory)
	if err != nil || paths.Boundary != repository || paths.Agents != filepath.Join(repository, "AGENTS.md") {
		t.Fatal(paths, err)
	}
	if err := os.Mkdir(filepath.Join(subdirectory, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subdirectory, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subdirectory, ".git", "config"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(subdirectory, ".git", "objects"), 0700); err != nil {
		t.Fatal(err)
	}
	paths, err = Locate(subdirectory)
	if err != nil || paths.Boundary != subdirectory || paths.Agents != "" {
		t.Fatal(paths, err)
	}
}

// TestLinkedStartsAndGitFiles protects resolving a symbolic link start to its real path, following a "gitdir:" file, and rejecting a malformed Git marker file.
func TestLinkedStartsAndGitFiles(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repository := filepath.Join(root, "repo")
	metadata := filepath.Join(root, "metadata")
	for _, directory := range []string{repository, metadata} {
		if err := os.Mkdir(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(metadata, "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repository, ".git"), []byte("gitdir: ../metadata\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(metadata, "objects"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(metadata, "config"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(repository, alias); err != nil {
		t.Fatal(err)
	}
	paths, err := Locate(alias)
	if err != nil || paths.Start != repository || paths.Boundary != repository || paths.Kind != "git" {
		t.Fatal(paths, err)
	}
	if err := os.WriteFile(filepath.Join(repository, ".git"), []byte("garbage"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Locate(alias); err == nil {
		t.Fatal("accepted malformed marker")
	}
}

// TestGlobalFolder protects the global folder choice (XDG_CONFIG_HOME, else the home directory), the absolute path requirement and that resolving never creates the folder.
func TestGlobalFolder(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	folder, origin, err := GlobalFolder()
	if err != nil || origin != "home" || folder != filepath.Join(os.Getenv("HOME"), ".config", "uio") {
		t.Fatal(folder, origin, err)
	}
	t.Setenv("XDG_CONFIG_HOME", "relative")
	if _, _, err := GlobalFolder(); err == nil {
		t.Fatal("accepted relative configuration folder")
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(os.Getenv("HOME"), "custom"))
	folder, origin, err = GlobalFolder()
	if err != nil || origin != "XDG_CONFIG_HOME" {
		t.Fatal(folder, origin, err)
	}
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Fatal("resolver created directory", err)
	}
}

// TestRealGitWorktreesAndBareRepositories checks the hand-written metadata reader against what real Git creates for repositories, linked worktrees, nested repositories and bare repositories.
func TestRealGitWorktreesAndBareRepositories(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("Git unavailable for real metadata fixtures")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run := func(arguments ...string) {
		t.Helper()
		command := exec.Command(git, arguments...)
		for _, value := range os.Environ() {
			if !strings.HasPrefix(value, "GIT_") {
				command.Env = append(command.Env, value)
			}
		}
		command.Env = append(command.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatal(arguments, string(output), err)
		}
	}
	repository := filepath.Join(root, "repo")
	run("init", "--quiet", repository)
	hooks := filepath.Join(root, "empty-hooks")
	if err := os.Mkdir(hooks, 0700); err != nil {
		t.Fatal(err)
	}
	run("-C", repository, "-c", "core.hooksPath="+hooks, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "--quiet", "--allow-empty", "-m", "fixture")
	worktree := filepath.Join(root, "worktree")
	run("-C", repository, "-c", "core.hooksPath="+hooks, "worktree", "add", "--quiet", "--detach", worktree)
	nested := filepath.Join(repository, "nested")
	run("init", "--quiet", nested)
	bare := filepath.Join(repository, "bare.git")
	run("init", "--quiet", "--bare", bare)
	t.Setenv("PATH", "")
	t.Setenv("GIT_DIR", repository)
	t.Setenv("GIT_WORK_TREE", repository)
	for _, testCase := range []struct{ start, kind string }{{repository, "git"}, {worktree, "git"}, {nested, "git"}, {bare, "directory"}} {
		paths, err := Locate(testCase.start)
		if err != nil || paths.Kind != testCase.kind || paths.Boundary != testCase.start {
			t.Fatal(paths, err, testCase)
		}
	}
}

// TestMarkerFailuresStayInsideSelectedProject protects against a broken or unreadable Git marker making discovery fall through to an outer project's AGENTS.md, which could apply the wrong rules.
func TestMarkerFailuresStayInsideSelectedProject(t *testing.T) {
	root := t.TempDir()
	writeGit := func(directory string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(directory, ".git", "objects"), 0700); err != nil {
			t.Fatal(err)
		}
		for name, value := range map[string]string{"HEAD": "ref: refs/heads/main\n", "config": "[core]\nrepositoryformatversion = 0\n"} {
			if err := os.WriteFile(filepath.Join(directory, ".git", name), []byte(value), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	writeGit(root)
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("outer"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"broken-target", "broken-link", "unreadable-head", "unreadable-config", "unreadable-objects"} {
		t.Run(kind, func(t *testing.T) {
			directory := filepath.Join(root, kind)
			writeGit(directory)
			switch kind {
			case "broken-target":
				if err := os.RemoveAll(filepath.Join(directory, ".git")); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(directory, ".git"), []byte("gitdir: missing\n"), 0600); err != nil {
					t.Fatal(err)
				}
			case "broken-link":
				if err := os.RemoveAll(filepath.Join(directory, ".git")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("missing", filepath.Join(directory, ".git")); err != nil {
					t.Fatal(err)
				}
			default:
				if os.Geteuid() == 0 {
					t.Skip("requires nonprivileged user")
				}
				name := strings.TrimPrefix(kind, "unreadable-")
				if name == "head" {
					name = "HEAD"
				}
				path := filepath.Join(directory, ".git", name)
				if err := os.Chmod(path, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(path, 0700) })
			}
			paths, err := Locate(directory)
			if err == nil || paths.Agents != "" {
				t.Fatal("selected invalid marker escaped to outer instructions", paths, err)
			}
		})
	}
}

// TestSubmoduleAndLinkedObjectMetadata protects support for submodule metadata, SHA-256 object names and an objects directory that is a symbolic link.
func TestSubmoduleAndLinkedObjectMetadata(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, "project", "submodule")
	metadata := filepath.Join(root, "project", ".git", "modules", "submodule")
	objects := filepath.Join(root, "shared-objects")
	for _, path := range []string{directory, metadata, objects} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for path, value := range map[string]string{filepath.Join(directory, ".git"): "gitdir: ../.git/modules/submodule\n", filepath.Join(metadata, "HEAD"): strings.Repeat("a", 64) + "\n", filepath.Join(metadata, "config"): "[extensions]\nobjectFormat = sha256\n"} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(objects, filepath.Join(metadata, "objects")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "AGENTS.md"), []byte("submodule"), 0600); err != nil {
		t.Fatal(err)
	}
	paths, err := Locate(directory)
	if err != nil || paths.Kind != "git" || paths.Boundary != directory {
		t.Fatal(paths, err)
	}
}
