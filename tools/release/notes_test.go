package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestFirstReleaseNotes isolates the first release from any tags in the developer's checkout.
func TestFirstReleaseNotes(t *testing.T) {
	t.Setenv("GIT_DIR", t.TempDir())
	for _, version := range []string{"v0.1.0-rc.1", "v0.1.0"} {
		command := exec.Command("sh", "tools/release-notes.sh", version)
		command.Dir = "../.."
		command.Env = append(os.Environ(), "GOFLAGS=-buildvcs=false")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", version, err, output)
		}
		notes := string(output)
		if strings.Contains(notes, "brew install") != (version == "v0.1.0") {
			t.Errorf("unexpected Homebrew instructions for %s: %s", version, notes)
		}
		for _, required := range []string{version + "/docs/installation.md", "schema 32", "#backups-and-restore"} {
			if !strings.Contains(notes, required) {
				t.Errorf("%s missing %q in %s", version, required, notes)
			}
		}
	}
}
