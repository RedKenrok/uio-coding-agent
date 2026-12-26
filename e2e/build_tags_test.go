package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEveryFileRuns protects the tests in this package from a build constraint: go test skips a constrained file without a message, and make test passes no tag for it.
func TestEveryFileRuns(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, name := range files {
		content, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if header, _, _ := strings.Cut(string(content), "package e2e"); strings.Contains(header, "//go:build") {
			t.Errorf("%s has a build constraint, so make test may skip it", name)
		}
	}
}
