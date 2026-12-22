package snapshot

import (
	"context"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
)

// TestUntrackedCredentialsStayOut keeps keys that Git does not track out of the snapshot store and out of the comparison that a command can read, with and without Git, while a key in the repository can still be undone.
func TestUntrackedCredentialsStayOut(t *testing.T) {
	ctx := context.Background()
	for _, git := range []bool{true, false} {
		project := t.TempDir()
		writeFiles(t, project, map[string]string{"main.go": "old\n", "testdata/test.key": "fixture\n"})
		want := "main.go"
		if git {
			gitIn(t, project, "init", "-q")
			gitIn(t, project, "add", "-A")
			want = "main.go\ntestdata/test.key"
		}
		writeFiles(t, project, map[string]string{"server.key": "first-secret\n", "certs/a b.pem": "first-secret\n"})
		store, err := Open(ctx, t.TempDir(), project, sandbox.Hidden{Builtin: true})
		if err != nil {
			t.Fatal(err)
		}
		before, err := store.Take(ctx, "run", "before")
		if err != nil {
			t.Fatal(err)
		}
		if files, err := store.run(ctx, nil, "ls-tree", "-r", "--name-only", before.Tree); err != nil || files != want {
			t.Errorf("git %v: the snapshot holds %q, %v", git, files, err)
		}
		if len(before.Uncovered) != 0 || !before.Metadata.IsExcluded("server.key") {
			t.Errorf("git %v: uncovered %v, excluded %v", git, before.Uncovered, before.Metadata.Excluded)
		}
		writeFiles(t, project, map[string]string{"main.go": "new\n", "server.key": "second-secret\n"})
		changes, patch, err := store.Current(ctx, before.Tree, FormatPatch, nil)
		if err != nil || len(changes) != 1 || strings.Contains(patch, "secret") {
			t.Errorf("git %v: %v %v %s", git, err, changes, patch)
		}
	}
}
