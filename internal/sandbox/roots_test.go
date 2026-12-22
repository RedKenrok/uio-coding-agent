package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

// TestWideRootsRefused protects the user's private files against a run started too high up: the home folder, a folder above it and / hold keys, other projects and uio's own data, so no policy is made for them, while a folder inside home works.
func TestWideRootsRefused(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "users", "home")
	project := filepath.Join(home, "project")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	for _, folder := range []string{home, filepath.Dir(home), base, "/"} {
		options := Options{WorkingDirectory: folder, DataDirectory: filepath.Join(base, "data"), Run: "run"}
		if _, err := Build(options); err == nil {
			t.Errorf("a run in %s was allowed", folder)
		}
		if state := Describe(true, options); state.Problem == "" {
			t.Errorf("uio status reports no problem for %s", folder)
		}
	}
	if _, err := Build(Options{WorkingDirectory: project, DataDirectory: filepath.Join(base, "data"), Run: "run"}); err != nil {
		t.Errorf("a folder inside home was refused: %v", err)
	}
}

// TestStrayHomeRepository protects against a .git in the home folder, or above it, making the whole home folder the project of every folder below it. A folder with a repository of its own keeps that repository as its project.
func TestStrayHomeRepository(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	plain, repository := filepath.Join(home, "plain", "sub"), filepath.Join(home, "repository")
	for _, folder := range []string{filepath.Join(home, ".git"), plain, filepath.Join(repository, ".git"), filepath.Join(repository, "sub")} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	for directory, want := range map[string]string{plain: plain, filepath.Join(repository, "sub"): repository} {
		if root, err := ProjectRoot(directory); err != nil || root != want {
			t.Errorf("the root of %s is %s (%v), want %s", directory, root, err, want)
		}
	}
}

// TestPrivateFoldersUnderWidePaths protects uio's database and settings when sandbox.read_paths and sandbox.write_paths name a folder that contains them: a command cannot read, change or move them, while its private home and the global skills stay usable.
func TestPrivateFoldersUnderWidePaths(t *testing.T) {
	space := newSandboxed(t, false)
	base := filepath.Dir(space.project)
	data, settings := filepath.Join(base, "share", "uio"), filepath.Join(base, "config", "uio")
	for path, content := range map[string]string{filepath.Join(data, "uio.db"): "conversations", filepath.Join(settings, "config.toml"): "model = \"x\"\n", filepath.Join(settings, "skills", "one", "SKILL.md"): "skill\n"} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	space.policy = space.build(Options{WorkingDirectory: space.project, DataDirectory: data, SettingsDirectory: settings, Run: "wide", Executable: space.executable, ReadPaths: []string{base, data, filepath.Join(settings, "skills")}, WritePaths: []string{base, settings}})
	space.expect("echo x > "+filepath.Join(base, "ordinary"), true)
	space.expect("echo x > \"$HOME/file\" && echo x > \"$TMPDIR/file\" && cat \"$HOME/file\"", true)
	space.expect("cat "+filepath.Join(settings, "skills", "one", "SKILL.md"), true)
	for _, script := range []string{
		"cat " + filepath.Join(data, "uio.db"),
		"echo x > " + filepath.Join(data, "uio.db"),
		"cat " + filepath.Join(settings, "config.toml"),
		"echo x > " + filepath.Join(settings, "config.toml"),
		"echo x > " + filepath.Join(settings, "skills", "one", "SKILL.md"),
		"mv " + data + " " + filepath.Join(base, "moved"),
		"mv " + filepath.Dir(data) + " " + filepath.Join(base, "moved-parent"),
		"mv " + filepath.Dir(settings) + " " + filepath.Join(base, "moved-settings"),
	} {
		space.expect(script, false)
	}
}
