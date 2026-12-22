package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// permissionFile is one file of a diff report with the permission change it records.
type permissionFile struct {
	Path        string `json:"path"`
	Permissions *struct {
		Before  string `json:"before"`
		After   string `json:"after"`
		InPatch bool   `json:"in_patch"`
	} `json:"permissions"`
}

// TestDiffShowsPermissionOnlyChanges checks that a change of permission bits with the same content, which a Git tree cannot hold, appears in the JSON list, --name-only, the combined diff and the undo preview, and that a permission change between two runs breaks the chain of a combined diff.
func TestDiffShowsPermissionOnlyChanges(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"secret.txt": "s\n", "a.txt": "one\n"})
	if err := os.Chmod(filepath.Join(fixture.workingDirectory, "secret.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeProvider := delegateRecorder(t, "")
	fakeProvider.configure(fixture, "")
	prompt := func(command string) {
		t.Helper()
		fakeProvider.mutex.Lock()
		fakeProvider.command = command
		fakeProvider.mutex.Unlock()
		fixture.runReal(0, "--trust", "edit")
	}
	files := func(arguments ...string) []permissionFile {
		t.Helper()
		output, _ := fixture.run(0, append([]string{"diff", "--json"}, arguments...)...)
		var result struct{ Files []permissionFile }
		if err := json.Unmarshal([]byte(output), &result); err != nil {
			t.Fatal(output, err)
		}
		return result.Files
	}
	expect := func(view string, list []permissionFile) {
		t.Helper()
		if len(list) != 1 || list[0].Path != "secret.txt" || list[0].Permissions == nil || list[0].Permissions.Before != "0600" || list[0].Permissions.After != "0644" || list[0].Permissions.InPatch {
			t.Fatalf("%s must list the permission change: %+v", view, list)
		}
	}

	prompt("chmod 644 secret.txt")
	expect("the single-run diff", files())
	expect("the combined diff", files("--all"))
	for _, arguments := range [][]string{{"diff", "--name-only"}, {"diff", "--all", "--name-only"}} {
		if names, _ := fixture.run(0, arguments...); names != "secret.txt\n" {
			t.Fatalf("%v must name the file: %q", arguments, names)
		}
	}
	if _, stderr := fixture.run(0, "diff"); !strings.Contains(stderr, "permissions of secret.txt changed from 0600 to 0644") {
		t.Fatalf("the patch view must say what it cannot show: %q", stderr)
	}
	preview, _ := fixture.run(0, "undo", "--dry-run", "--json")
	if !strings.Contains(preview, `"path":"secret.txt"`) {
		t.Fatalf("the undo preview must list the file: %s", preview)
	}

	// A permission change by someone else between two runs on the same file breaks the chain.
	prompt("echo two > a.txt")
	if err := os.Chmod(filepath.Join(fixture.workingDirectory, "a.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	prompt("echo three > a.txt")
	output, _ := fixture.run(11, "diff", "--json", "--all")
	if !strings.Contains(output, `"conflicts":[{"path":"a.txt"`) {
		t.Fatalf("a permission change between runs must be a conflict: %s", output)
	}
}
