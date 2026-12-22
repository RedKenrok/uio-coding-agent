package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGlobalMergeAndManualShadow protects the merge of project and global skill folders: a project skill shadows a global one of the same name even when only the project copy is manual-only, global skills carry the global scope, and a catalog limit produces warnings instead of failing.
func TestGlobalMergeAndManualShadow(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	directory := filepath.Join(root, "project")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(base, name, flag string) {
		t.Helper()
		skillDirectory := filepath.Join(base, name)
		if err := os.MkdirAll(skillDirectory, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(skillDirectory, "SKILL.md"), []byte("---\nname: "+name+"\ndescription: text\ndisable-model-invocation: "+flag+"\n---\nSECRET"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	project := filepath.Join(directory, ".agents", "skills")
	global := filepath.Join(root, "config", "uio", "skills")
	write(project, "review", "true")
	write(global, "review", "false")
	write(global, "release", "false")
	discovered, err := discover(directory, true)
	if err != nil || len(discovered.Skills) != 1 || len(discovered.ManualSkills) != 1 || discovered.Skills[0].Name != "release" || discovered.Skills[0].Scope != "global" {
		t.Fatal(discovered, err)
	}
	if discovered.GlobalSkillsPath != global || discovered.SkillsPath != project {
		t.Fatal(discovered)
	}
	if discovered.Skills[0].Path != global+"/release/SKILL.md" || strings.Contains(discovered.Skills[0].Description, "SECRET") {
		t.Fatal(discovered.Skills)
	}
	write(project, "build", "false")
	discovered, err = discoverLimits(directory, true, 65536, 1)
	if err != nil || len(discovered.Skills) != 1 || discovered.Skills[0].Name != "build" || len(discovered.ManualSkills) != 1 || len(discovered.Warnings) < 2 {
		t.Fatal(discovered, err)
	}
}

// TestNonGitDoesNotReadAncestors protects the project boundary of a directory that is not a Git checkout: instructions in a parent folder are never read, and instructions that are not a regular file are an error.
func TestNonGitDoesNotReadAncestors(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	subdirectory := filepath.Join(root, "sub")
	if err := os.Mkdir(subdirectory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	discovered, err := discover(subdirectory, false)
	if err != nil || discovered.AgentsPath != "" || discovered.Instructions != "" {
		t.Fatal(discovered, err)
	}
	if err := os.Mkdir(filepath.Join(subdirectory, "AGENTS.md"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := discover(subdirectory, false); err == nil {
		t.Fatal("accepted nonregular instructions")
	}
}

// TestMain points the global configuration folder at an empty directory, so the skill catalog tests do not depend on the account that runs the unit suite.
func TestMain(suite *testing.M) {
	directory, err := os.MkdirTemp("", "uio-session-test-config-")
	if err != nil {
		panic(err)
	}
	if err = os.Setenv("XDG_CONFIG_HOME", directory); err != nil {
		panic(err)
	}
	code := suite.Run()
	_ = os.RemoveAll(directory)
	os.Exit(code)
}

// TestLinkedCatalogsAndInstructionOrigins protects discovery through symbolic links: the working directory may be a link, instructions and skill catalogs may be links, and the recorded origin is the resolved path. A catalog entry whose target disappears is skipped with a warning.
func TestLinkedCatalogsAndInstructionOrigins(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	directory := filepath.Join(root, "real", "project")
	// Instructions and skills shared between projects live in the global skills folder, the one place outside a project that links may lead to.
	shared := filepath.Join(root, "config", "uio", "skills")
	for _, path := range []string{directory, shared, filepath.Join(directory, ".agents")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	origin := filepath.Join(shared, "instructions")
	if err := os.WriteFile(origin, []byte("real instructions"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(origin, filepath.Join(directory, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	body := filepath.Join(shared, "body")
	if err := os.WriteFile(body, []byte("---\nname: shared\ndescription: selected once\n---\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(shared, "shared"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(body, filepath.Join(shared, "shared", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(shared, filepath.Join(directory, ".agents", "skills")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(shared, "shared"), filepath.Join(shared, "linked-directory")); err != nil {
		t.Fatal(err)
	}
	lexical := filepath.Join(root, "lexical")
	if err := os.Mkdir(lexical, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lexical, "AGENTS.md"), []byte("wrong parent"), 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(lexical, "alias")
	if err := os.Symlink(directory, alias); err != nil {
		t.Fatal(err)
	}
	discovered, err := discover(alias, true)
	if err != nil || discovered.Instructions != "real instructions" || discovered.Discovery.AgentsOrigin != origin || len(discovered.Skills) != 1 || discovered.Skills[0].Scope != "project" || discovered.Skills[0].Origin != body {
		t.Fatal(discovered, err)
	}
	if err := os.Remove(body); err != nil {
		t.Fatal(err)
	}
	discovered, err = discover(alias, true)
	if err != nil || len(discovered.Skills) != 0 || len(discovered.Warnings) == 0 {
		t.Fatal(discovered, err)
	}
}

// TestAgentsSymlinkToConfigTomlRefused verifies that an AGENTS.md symlink pointing to ~/.config/uio/config.toml is refused even when tools are disabled.
func TestAgentsSymlinkToConfigTomlRefused(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	configHome := filepath.Join(root, "config")
	t.Setenv("XDG_CONFIG_HOME", configHome)
	uioConfigDir := filepath.Join(configHome, "uio")
	project := filepath.Join(root, "project")
	for _, folder := range []string{uioConfigDir, project} {
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	configFile := filepath.Join(uioConfigDir, "config.toml")
	if err := os.WriteFile(configFile, []byte("secret = \"value\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(configFile, filepath.Join(project, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	discovered, err := discover(project, false)
	if err != nil {
		t.Fatal(err)
	}
	if discovered.Instructions != "" {
		t.Fatalf("AGENTS.md symlink to config.toml must be refused, got %q", discovered.Instructions)
	}
	if !strings.Contains(strings.Join(discovered.Warnings, "\n"), "instructions refused") {
		t.Fatalf("expected refusal warning, got %v", discovered.Warnings)
	}
}

// TestGlobalBudgetAndBothShadowDirections protects the bounds of a catalog (a folder full of invalid skills cannot flood the warnings, and each list keeps its own limit) and the shadowing rule in both directions: a project skill keeps its automatic or manual kind over a global skill of the same name.
func TestGlobalBudgetAndBothShadowDirections(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	write := func(base, name string, manual bool) {
		t.Helper()
		directory := filepath.Join(base, name)
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
		text := fmt.Sprintf("---\nname: %s\ndescription: fixture\ndisable-model-invocation: %t\n---\n", name, manual)
		if err := os.WriteFile(filepath.Join(directory, "SKILL.md"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	project := filepath.Join(root, ".agents", "skills")
	global := filepath.Join(root, "config", "uio", "skills")
	for i := 0; i < 2000; i++ {
		directory := filepath.Join(project, fmt.Sprintf("invalid-%04d", i))
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write(global, "global", false)
	discovered, err := discover(root, true)
	if err != nil || len(discovered.Skills) != 1 || discovered.Skills[0].Scope != "global" || len(discovered.Warnings) > 33 {
		t.Fatal(discovered, err)
	}
	if err := os.RemoveAll(project); err != nil {
		t.Fatal(err)
	}
	write(project, "auto", false)
	write(global, "auto", true)
	write(project, "manual", true)
	write(global, "manual", false)
	for i := 0; i < 120; i++ {
		write(global, fmt.Sprintf("catalog-%03d", i), i%2 == 0)
	}
	discovered, err = discoverLimits(root, true, 65536, 40)
	if err != nil || len(discovered.Skills) != 40 || len(discovered.ManualSkills) != 40 || discovered.Skills[0].Name != "auto" || discovered.ManualSkills[0].Name != "manual" {
		t.Fatal(discovered, err)
	}
	for _, skill := range discovered.Skills {
		if skill.Name == "manual" {
			t.Fatal("manual project shadow became automatic")
		}
	}
	for _, skill := range discovered.ManualSkills {
		if skill.Name == "auto" {
			t.Fatal("automatic project shadow became manual")
		}
	}
}

// TestSkillLinkDecisions pins which linked, dangling and inaccessible skill entries enter the catalog, the diagnostic each skipped entry produces and the resolved_path an accepted entry records. The resolved path must always equal a full filepath.EvalSymlinks walk of the catalog path, whichever shortcut discovery takes to compute it.
func TestSkillLinkDecisions(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// A second temporary tree stands for a location outside everything discovery was asked to read.
	elsewhere, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	project := filepath.Join(root, "project")
	skills := filepath.Join(project, ".agents", "skills")
	// Links may lead into the uio settings folder, which holds what a user shares between projects.
	outside := filepath.Join(project, ".agents", "shared")
	for _, directory := range []string{skills, outside, filepath.Join(project, ".agents", "shared"), filepath.Join(outside, "real")} {
		if err := os.MkdirAll(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	header := func(name string) []byte {
		return []byte("---\nname: " + name + "\ndescription: fixture\n---\n")
	}
	file := func(path, name string) string {
		t.Helper()
		if err := os.WriteFile(path, header(name), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	link := func(target, path string) {
		t.Helper()
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	skillDirectory := func(name string) string {
		t.Helper()
		directory := filepath.Join(skills, name)
		if err := os.Mkdir(directory, 0700); err != nil {
			t.Fatal(err)
		}
		return directory
	}
	want := map[string]string{}
	skipped := map[string]string{}

	want["plain"] = file(filepath.Join(skillDirectory("plain"), "SKILL.md"), "plain")

	if err := os.MkdirAll(filepath.Join(root, "config", "uio", "skills"), 0o700); err != nil {
		t.Fatal(err)
	}
	want["absolute-link"] = file(filepath.Join(root, "config", "uio", "skills", "absolute.md"), "absolute-link")
	link(want["absolute-link"], filepath.Join(skillDirectory("absolute-link"), "SKILL.md"))

	want["relative-link"] = file(filepath.Join(project, ".agents", "shared", "relative.md"), "relative-link")
	link("../../shared/relative.md", filepath.Join(skillDirectory("relative-link"), "SKILL.md"))

	// SKILL.md links to a sibling link, which reaches the file through a linked directory.
	want["chained-link"] = file(filepath.Join(outside, "real", "chained.md"), "chained-link")
	link(filepath.Join(outside, "real"), filepath.Join(outside, "linked-real"))
	chained := skillDirectory("chained-link")
	link(filepath.Join(outside, "linked-real", "chained.md"), filepath.Join(chained, "hop"))
	link("hop", filepath.Join(chained, "SKILL.md"))

	// A linked file that leads outside the project and the settings folder is refused, because a repository or a sandboxed command could point it at a secret.
	refused := map[string]bool{"escaping-link": true}
	link(file(filepath.Join(elsewhere, "escaping.md"), "escaping-link"), filepath.Join(skillDirectory("escaping-link"), "SKILL.md"))

	// Linked skill directories are skipped silently wherever they point, even when dangling.
	if err := os.Mkdir(filepath.Join(outside, "linked-directory"), 0700); err != nil {
		t.Fatal(err)
	}
	file(filepath.Join(outside, "linked-directory", "SKILL.md"), "linked-directory")
	link(filepath.Join(outside, "linked-directory"), filepath.Join(skills, "linked-directory"))
	if err := os.Mkdir(filepath.Join(elsewhere, "escaping-directory"), 0700); err != nil {
		t.Fatal(err)
	}
	file(filepath.Join(elsewhere, "escaping-directory", "SKILL.md"), "escaping-directory")
	link(filepath.Join(elsewhere, "escaping-directory"), filepath.Join(skills, "escaping-directory"))
	link(filepath.Join(outside, "missing"), filepath.Join(skills, "dangling-directory"))
	file(filepath.Join(skills, "regular-file"), "regular-file")

	link(filepath.Join(outside, "missing.md"), filepath.Join(skillDirectory("dangling-link"), "SKILL.md"))
	skipped["dangling-link"] = "cannot open skill"
	link("SKILL.md", filepath.Join(skillDirectory("loop"), "SKILL.md"))
	skipped["loop"] = "cannot open skill"
	link(outside, filepath.Join(skillDirectory("directory-link"), "SKILL.md"))
	skipped["directory-link"] = "skill must be a regular file"
	skillDirectory("missing-file")
	skipped["missing-file"] = "cannot open skill"

	if os.Geteuid() != 0 {
		unreadable := file(filepath.Join(skillDirectory("unreadable"), "SKILL.md"), "unreadable")
		if err := os.Chmod(unreadable, 0); err != nil {
			t.Fatal(err)
		}
		skipped["unreadable"] = "cannot open skill"
		unsearchable := skillDirectory("unsearchable")
		file(filepath.Join(unsearchable, "SKILL.md"), "unsearchable")
		if err := os.Chmod(unsearchable, 0); err != nil {
			t.Fatal(err)
		}
		// The temporary directory cleanup cannot remove a directory it cannot search.
		t.Cleanup(func() { _ = os.Chmod(unsearchable, 0700) })
		skipped["unsearchable"] = "cannot open skill"
	}

	// Case-insensitive filesystems open a lowercase skill.md through the SKILL.md path. The catalog then records that requested spelling, exactly as a full walk reports it.
	lower := skillDirectory("lowercase")
	file(filepath.Join(lower, "skill.md"), "lowercase")
	if _, err := os.Stat(filepath.Join(lower, "SKILL.md")); err == nil {
		want["lowercase"] = filepath.Join(lower, "SKILL.md")
	} else {
		skipped["lowercase"] = "cannot open skill"
	}

	discovered, err := discover(project, true)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, skill := range append(discovered.Skills, discovered.ManualSkills...) {
		if skill.Path != filepath.Join(skills, skill.Name, "SKILL.md") {
			t.Errorf("%s: catalog path %q", skill.Name, skill.Path)
		}
		full, err := filepath.EvalSymlinks(skill.Path)
		if err != nil || skill.Origin != full {
			t.Errorf("%s: resolved_path %q, full resolution %q, %v", skill.Name, skill.Origin, full, err)
		}
		got[skill.Name] = skill.Origin
	}
	if len(got) != len(want) {
		t.Errorf("catalog %v, want %v", got, want)
	}
	for name, origin := range want {
		if got[name] != origin {
			t.Errorf("%s: resolved_path %q, want %q", name, got[name], origin)
		}
	}
	warnings := strings.Join(discovered.Warnings, "\n")
	for name, reason := range skipped {
		message := "invalid skill skipped: " + filepath.Join(skills, name, "SKILL.md") + ": " + reason
		if !strings.Contains(warnings, message) {
			t.Errorf("missing diagnostic %q in %q", message, warnings)
		}
	}
	for name := range refused {
		message := "skill refused: " + filepath.Join(skills, name, "SKILL.md") + " because it links to a file outside the project"
		if !strings.Contains(warnings, message) {
			t.Errorf("missing refusal %q in %q", message, warnings)
		}
	}
	if len(discovered.Warnings) != len(skipped)+len(refused) {
		t.Errorf("warnings %q, want one for each of %v and %v", discovered.Warnings, skipped, refused)
	}
}

// Discovery trusts openSkill's link report to skip the path walk, so the report must match Lstat for every kind of final component, an open must fail exactly when an ordinary open fails, and skillOrigin must then agree with a full filepath.EvalSymlinks walk.
func TestOpenSkillLinkReportMatchesFullResolution(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, "skill")
	for _, path := range []string{directory, filepath.Join(root, "target")} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{filepath.Join(directory, "plain"), filepath.Join(root, "target", "file")} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(directory, "directory"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"absolute":       filepath.Join(root, "target", "file"),
		"relative":       "../target/file",
		"chained":        "relative",
		"directory-link": "../target",
		"dangling":       "../target/missing",
		"loop":           "loop",
	} {
		if err := os.Symlink(target, filepath.Join(directory, name)); err != nil {
			t.Fatal(err)
		}
	}
	names := []string{"plain", "directory", "absolute", "relative", "chained", "directory-link", "dangling", "loop", "missing"}
	if os.Geteuid() != 0 {
		unreadable := filepath.Join(directory, "unreadable")
		if err := os.WriteFile(unreadable, nil, 0); err != nil {
			t.Fatal(err)
		}
		names = append(names, "unreadable")
	}
	for _, name := range names {
		path := filepath.Join(directory, name)
		skillFile, linked, err := openSkill(path)
		plain, plainErr := os.Open(path)
		if plainErr == nil {
			_ = plain.Close()
		}
		if (err == nil) != (plainErr == nil) {
			t.Errorf("%s: openSkill error %v, ordinary open error %v", name, err, plainErr)
		}
		if err != nil {
			continue
		}
		_ = skillFile.Close()
		info, err := os.Lstat(path)
		if err != nil || linked != (info.Mode()&os.ModeSymlink != 0) {
			t.Errorf("%s: link reported %t, Lstat %v, %v", name, linked, info, err)
		}
		got, gotErr := skillOrigin(path, linked)
		want, wantErr := filepath.EvalSymlinks(path)
		if got != want || gotErr != nil || wantErr != nil {
			t.Errorf("%s: skillOrigin %q, %v; EvalSymlinks %q, %v", name, got, gotErr, want, wantErr)
		}
	}
	// A link removed between the header read and resolution must still fail, which discovery reports as a skill it cannot resolve.
	if _, err := skillOrigin(filepath.Join(directory, "missing"), true); err == nil {
		t.Error("resolved a missing linked skill")
	}
}
