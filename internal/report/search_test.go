package report

import (
	"os"
	"path/filepath"
	"testing"
)

// TestInside protects the --project filter: a conversation started in the project or below it is kept, a sibling folder whose name starts the same is not, and a working directory written through a symbolic link is compared after resolving it.
func TestInside(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(root, "project")
	if err = os.MkdirAll(filepath.Join(project, "lib"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err = os.Symlink(project, link); err != nil {
		t.Fatal(err)
	}
	for directory, want := range map[string]bool{
		project:                         true,
		filepath.Join(project, "lib"):   true,
		filepath.Join(link, "lib"):      true,
		filepath.Join(root, "project2"): false,
		root:                            false,
		"":                              false,
	} {
		if inside(directory, project) != want {
			t.Errorf("inside(%q) = %v", directory, !want)
		}
	}
}
