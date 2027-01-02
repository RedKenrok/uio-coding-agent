package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
)

// TestPackagesInSandbox protects the whole way of a downloaded package: the first command of a run finds the user's npm downloads in its private home, and cleanup removes that copy once the project had no turn for some days, while the conversation stays.
func TestPackagesInSandbox(t *testing.T) {
	fixture := setup(t)
	home := t.TempDir()
	environment := []string{"HOME=" + home}
	writeProject(t, fixture, map[string]string{"web/package-lock.json": "{}\n"})
	content := filepath.Join(home, ".npm", "_cacache", "content-v2")
	if err := os.MkdirAll(content, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(content, "package"), []byte("downloaded\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeProvider := delegateRecorder(t, "cat ~/.npm/_cacache/content-v2/package")
	fakeProvider.configure(fixture, "[sandbox]\nenabled = true\n")
	fixture.runRealEnvironment(0, environment, "--trust", "read the package")
	if result := toolOutput(fixture); !strings.Contains(result, "downloaded") {
		t.Fatal("the command did not find the package:", result)
	}
	copied := filepath.Join(sandbox.ProjectFolder(fixture.dataDirectory, fixture.workingDirectory), "home", ".npm", "_cacache")
	fixture.runRealEnvironment(0, environment, "cleanup")
	if _, err := os.Stat(copied); err != nil {
		t.Fatal("cleanup removed the cache of a project in use:", err)
	}
	backdate(fixture, sandbox.IdleCacheAge+time.Hour)
	if output, _ := fixture.runRealEnvironment(0, environment, "cleanup", "--dry-run", "--json"); !strings.Contains(output, copied) {
		t.Fatal("the dry run does not list the idle cache:", output)
	}
	fixture.runRealEnvironment(0, environment, "cleanup")
	if _, err := os.Stat(copied); !os.IsNotExist(err) {
		t.Fatal("cleanup kept the idle cache:", err)
	}
	var conversations int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM conversations`).Scan(&conversations); err != nil || conversations == 0 {
		t.Fatal("cleanup removed the conversation too:", conversations, err)
	}
}
