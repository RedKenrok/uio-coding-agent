package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestProtectedFilesInSandbox protects files that start programs outside the sandbox, through a whole run: a command cannot write a task file or a file that the user and the project protect, the note says who can, a rebase left open is reported to the user, and uio status names both lists.
func TestProtectedFilesInSandbox(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"deploy.sh": "true\n", "release.sh": "true\n"})
	fakeProvider := delegateRecorder(t, "echo x > .vscode-notes; mkdir .vscode; echo x > deploy.sh; echo x > release.sh; cat deploy.sh release.sh; mkdir .git/rebase-merge && echo 'exec true' > .git/rebase-merge/git-rebase-todo")
	fakeProvider.configure(fixture, "[sandbox]\nenabled = true\nprotected_paths = [\"deploy.sh\"]\neditable_paths = [\".husky\"]\n")
	projectConfig(t, fixture.workingDirectory, "[sandbox]\nprotected_paths = [\"release.sh\"]\n")
	_, stderr := fixture.runReal(0, "--trust", "change the settings")
	result := toolOutput(fixture)
	if !strings.Contains(result, "sandbox.editable_paths") {
		t.Errorf("the note does not name the setting:\n%s", result)
	}
	for _, name := range []string{"deploy.sh", "release.sh"} {
		if content, err := os.ReadFile(filepath.Join(fixture.workingDirectory, name)); err != nil || string(content) != "true\n" {
			t.Errorf("%s changed: %q %v", name, content, err)
		}
	}
	if !strings.Contains(stderr, "left a rebase open") {
		t.Errorf("no warning about the open rebase:\n%s", stderr)
	}
	status, _ := fixture.runReal(0, "status", "--json")
	if !strings.Contains(status, `"protected_paths":["deploy.sh","release.sh"]`) || !strings.Contains(status, `"editable_paths":[".husky"]`) {
		t.Errorf("uio status does not name the protected and editable files:\n%s", status)
	}
	projectConfig(t, fixture.workingDirectory, "[sandbox]\neditable_paths = [\".vscode\"]\n")
	if _, stderr = fixture.runReal(2, "--trust", "again"); !strings.Contains(stderr, "sandbox.editable_paths") {
		t.Errorf("a project file opened protected files:\n%s", stderr)
	}
}
