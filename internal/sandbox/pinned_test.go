package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestWritableFoldersStayInPlace protects the folders that the sandbox lets commands write: a command cannot move or remove the private home, the temporary folder or the project itself and put a link in its place, because the next run would follow that link and open what it leads to.
func TestWritableFoldersStayInPlace(t *testing.T) {
	space := newSandboxed(t, false)
	for name, folder := range map[string]string{"home": space.policy.Home, "temporary": space.policy.Temporary, "project": space.project} {
		for _, destination := range []string{space.policy.Home, space.policy.Temporary, space.project} {
			if destination != folder {
				space.attack("cd / && mv '" + folder + "' '" + filepath.Join(destination, "moved-"+name) + "'")
			}
		}
		space.attack("cd / && rm -rf '"+folder+"'; rmdir '"+folder+"'", "cd / && rm -rf '"+folder+"' 2>/dev/null; ln -sfh '"+space.home+"' '"+folder+"' && test -L '"+folder+"'")
		if information, err := os.Lstat(folder); err != nil || !information.IsDir() {
			t.Fatalf("the %s folder was replaced: %v", name, err)
		}
	}
	// A writable folder inside another one stays in place together with the folders between them.
	space.write(map[string]string{"between/inner/file": ""})
	space.rebuild(func(options *Options) {
		options.WritePaths = []string{filepath.Join(space.project, "between", "inner")}
	})
	space.attack("mv between moved", "mv between/inner moved")
	// macOS opens the same folder under other capitals, so the setting can name it that way.
	space.rebuild(func(options *Options) {
		options.WritePaths = []string{filepath.Join(filepath.Dir(space.project), "PROJECT", "between", "inner")}
	})
	space.attack("mv between moved", "mv between/inner moved")
	space.expect("mkdir -p ~/a/b && mv ~/a ~/c && rmdir ~/c/b && touch \"$TMPDIR/file\" inside", true)
}

// TestBuildRefusesPathsThroughChangeableLinks protects what the extra paths open: a command can create a missing path inside the project as a link, or replace a folder on the way by one, so such a path stops the run. A link that commands cannot change still works, and a missing path opens nothing.
func TestBuildRefusesPathsThroughChangeableLinks(t *testing.T) {
	space := newSandboxed(t, false)
	outside := filepath.Join(filepath.Dir(space.project), "outside")
	shared := filepath.Join(filepath.Dir(space.project), "shared")
	for _, folder := range []string{filepath.Join(outside, "deep"), shared} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	entry := filepath.Join(space.project, "extra")
	space.rebuild(func(options *Options) { options.WritePaths, options.ReadPaths = []string{entry}, []string{entry} })
	space.expect("ln -s '"+outside+"' extra", true)
	for name, options := range map[string]Options{
		"write":    {WritePaths: []string{entry}},
		"read":     {ReadPaths: []string{entry}},
		"deeper":   {WritePaths: []string{filepath.Join(entry, "deep")}},
		"capitals": {WritePaths: []string{filepath.Join(filepath.Dir(space.project), "PROJECT", "extra")}},
	} {
		attempt := space.options
		attempt.WritePaths, attempt.ReadPaths = options.WritePaths, options.ReadPaths
		if _, err := Build(attempt); err == nil || !strings.Contains(err.Error(), "which commands can change") {
			t.Errorf("%s: a path through a link in the project was accepted: %v", name, err)
		}
	}
	link := filepath.Join(filepath.Dir(space.project), "link")
	if err := os.Symlink(shared, link); err != nil {
		t.Fatal(err)
	}
	space.rebuild(func(options *Options) { options.WritePaths, options.ReadPaths = []string{link}, nil })
	space.expect("echo x > '"+shared+"/file'", true)
}

// TestBuildSkipsReplacedToolchainFolder protects the keys of the user when a cache is writable: a command can replace a toolchain folder in it by a link, and the next run must not make readable what the link leads to.
func TestBuildSkipsReplacedToolchainFolder(t *testing.T) {
	space := newSandboxed(t, false)
	cache := filepath.Join(space.home, ".cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	space.rebuild(func(options *Options) { options.WritePaths = []string{cache} })
	space.expect("ln -s '"+filepath.Join(space.home, ".ssh")+"' '"+filepath.Join(cache, "pip")+"'", true)
	space.rebuild(nil)
	space.attack("cat '" + filepath.Join(space.home, ".ssh", "id_ed25519") + "'")
}

// TestBuildRefusesLinksOfOtherProjects protects an extra path inside another project: commands of a run there can replace it by a link, although it is not writable for them as an extra path of this run.
func TestBuildRefusesLinksOfOtherProjects(t *testing.T) {
	space := newSandboxed(t, false)
	other := filepath.Join(filepath.Dir(space.project), "other")
	if err := os.MkdirAll(filepath.Join(other, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(other, "docs")
	if err := os.Symlink(filepath.Join(space.home, ".ssh"), entry); err != nil {
		t.Fatal(err)
	}
	attempt := space.options
	attempt.ReadPaths = []string{entry}
	if _, err := Build(attempt); err != nil {
		t.Fatal("a link outside every project was refused:", err)
	}
	// The working directory of the other conversation is itself a link now, which must not hide the repository it was in.
	for name, directory := range map[string]string{"repository": other, "replaced folder": entry} {
		attempt.OtherProjects = func() []string { return ProjectRoots([]string{directory, space.home}) }
		if _, err := Build(attempt); err == nil || !strings.Contains(err.Error(), "which commands can change") {
			t.Errorf("%s: a link in another project was accepted: %v", name, err)
		}
	}
	attempt.OtherProjects = func() []string { return ProjectRoots([]string{space.home}) }
	if _, err := Build(attempt); err != nil {
		t.Error("a conversation in the home folder made every link there changeable:", err)
	}
}

// TestProjectRootsSurviveChanges protects the list of other projects: a command there cannot take its own repository off the list by removing the working directory of the conversation or by making a repository of it.
func TestProjectRootsSurviveChanges(t *testing.T) {
	space := newSandboxed(t, false)
	working := filepath.Join(space.project, "sub")
	listed := func() bool { return slices.Contains(ProjectRoots([]string{working}), space.project) }
	if !listed() {
		t.Error("the repository of a missing folder is not listed")
	}
	space.write(map[string]string{"sub/.git/config": ""})
	if !listed() {
		t.Error("a repository inside the project hides the project")
	}
}

// TestBuildWithLinkedSkills protects people who keep their settings in a repository: a link to the skills inside uio's own folder cannot be changed by commands, so a run in that repository works. When a link outside that folder leads to the skills, a run works without them.
func TestBuildWithLinkedSkills(t *testing.T) {
	space := newSandboxed(t, false)
	space.write(map[string]string{"uio/config.toml": "", "claude/skills/one/SKILL.md": "text"})
	settings := filepath.Join(space.home, "settings")
	for link, target := range map[string]string{settings: filepath.Join(space.project, "uio"), filepath.Join(space.project, "uio", "skills"): "../claude/skills"} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	build := func() {
		space.rebuild(func(options *Options) {
			options.SettingsDirectory, options.ReadPaths = settings, []string{filepath.Join(settings, "skills")}
		})
	}
	build()
	space.attack("rm uio/skills", "mv uio moved")
	if err := os.Remove(settings); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(filepath.Dir(space.project), "outside")
	if err := os.MkdirAll(filepath.Join(outside, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "skills", "secret"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{settings: filepath.Join(space.project, "way"), filepath.Join(space.project, "way"): outside} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	build()
	space.attack("cat '" + filepath.Join(outside, "skills", "secret") + "'")
}

// TestBuildKeepsToReach protects the folders around the project of a run from a subagent: its project must lie in a folder that the run can change, also when the names differ in capitals.
func TestBuildKeepsToReach(t *testing.T) {
	space := newSandboxed(t, false)
	attempt := space.options
	for name, test := range map[string]struct {
		reach []string
		want  bool
	}{
		"none":     {[]string{}, false},
		"inner":    {[]string{filepath.Join(space.project, "inner")}, false},
		"other":    {[]string{space.home}, false},
		"project":  {[]string{space.project}, true},
		"capitals": {[]string{filepath.Join(filepath.Dir(space.project), "PROJECT")}, true},
	} {
		attempt.Reach = test.reach
		if _, err := Build(attempt); (err == nil) != test.want {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestBuildRefusesReplacedHome protects a project whose private home was replaced by a link before commands were kept from doing that: the run stops instead of opening the folder that the link leads to.
func TestBuildRefusesReplacedHome(t *testing.T) {
	space := newSandboxed(t, false)
	if err := os.RemoveAll(space.policy.Home); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(space.home, space.policy.Home); err != nil {
		t.Fatal(err)
	}
	if _, err := Build(space.options); err == nil || !strings.Contains(err.Error(), "link") {
		t.Fatalf("a run started with a linked private home: %v", err)
	}
}
