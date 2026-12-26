package config

import (
	"path/filepath"
	"strings"
	"testing"
)

// hintText renders hints as name:source pairs so one comparison covers order and sources.
func hintText(hints []Hint) string {
	parts := make([]string, len(hints))
	for i, hint := range hints {
		parts[i] = hint.Name + ":" + hint.Source
	}
	return strings.Join(parts, " ")
}

// TestHintsMergeBuiltinUserAndProject protects how the built-in executable hints combine with the user and project lists: alphabetical order, duplicates, replacement by the project list and the switch that turns the built-in commands off.
func TestHintsMergeBuiltinUserAndProject(t *testing.T) {
	directory := t.TempDir()
	user := filepath.Join(directory, "user.toml")
	project := filepath.Join(directory, "project.toml")
	builtin := "ast-grep:optional awk:core bash:required bash_session:provided cat:core fd:optional find:core grep:core head:core jq:optional patch:core pgrep:optional rg:optional sd:optional sed:core tail:core uio:provided"
	for _, test := range []struct {
		name, user, project, want string
	}{
		{"defaults", "", "", builtin},
		{"user additions sorted in, duplicates dropped", "[tools]\nexecutable_hints = ['git', 'rg', 'gh', 'Rscript']\n", "", strings.NewReplacer(" grep:core", " gh:user git:user grep:core", " sd:optional", " Rscript:user sd:optional").Replace(builtin)},
		{"project list replaces user list", "[tools]\nexecutable_hints = ['make']\n", "[tools]\nexecutable_hints = ['gh']\n", strings.Replace(builtin, " grep:core", " gh:project grep:core", 1)},
		{"with apply_patch", "[tools]\napply_patch = true\n", "", "apply_patch:provided " + builtin},
		{"without bash_session", "[tools]\nbash_session = false\n", "", strings.Replace(builtin, " bash_session:provided", "", 1)},
		{"empty project list adds nothing", "[tools]\nexecutable_hints = ['make']\n", "[tools]\nexecutable_hints = []\n", builtin},
	} {
		writeConfig(t, user, test.user)
		writeConfig(t, project, test.project)
		loaded, err := LoadPaths(user, project)
		if err != nil {
			t.Fatal(test.name, err)
		}
		if got := hintText(loaded.Hints()); got != test.want {
			t.Errorf("%s:\n got %s\nwant %s", test.name, got, test.want)
		}
	}
}
