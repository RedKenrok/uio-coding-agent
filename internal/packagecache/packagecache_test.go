package packagecache

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// put writes a file with its folders and gives it an age.
func put(t *testing.T, path, content string, age time.Duration) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	moment := time.Now().Add(-age)
	if err := os.Chtimes(path, moment, moment); err != nil {
		t.Fatal(err)
	}
}

// TestCopyNew protects which files are copied: missing ones and ones that are newer in the user's folder. The work of a command in the private folder stays, links and other parts are left out, and a part that does not exist is no error.
func TestCopyNew(t *testing.T) {
	user, private := t.TempDir(), filepath.Join(t.TempDir(), "private")
	put(t, filepath.Join(user, "data", "a", "missing"), "user", time.Hour)
	put(t, filepath.Join(user, "data", "updated"), "user", time.Hour)
	put(t, filepath.Join(private, "data", "updated"), "private", 2*time.Hour)
	put(t, filepath.Join(user, "data", "changed"), "user", 2*time.Hour)
	put(t, filepath.Join(private, "data", "changed"), "private", time.Hour)
	put(t, filepath.Join(user, "other", "file"), "user", time.Hour)
	if err := os.Symlink(filepath.Join(user, "other", "file"), filepath.Join(user, "data", "link")); err != nil {
		t.Fatal(err)
	}
	var diagnostics bytes.Buffer
	for range 2 {
		if code := Main([]string{user, private, "data", "absent"}, &diagnostics); code != 0 {
			t.Fatalf("exit %d: %s", code, diagnostics.String())
		}
	}
	for name, want := range map[string]string{"data/a/missing": "user", "data/updated": "user", "data/changed": "private", "data/link": "", "other/file": "", "absent": ""} {
		content, err := os.ReadFile(filepath.Join(private, name))
		if string(content) != want || (err != nil) != (want == "") {
			t.Errorf("%s holds %q (%v), want %q", name, content, err, want)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(private, "data")); err != nil || len(entries) != 3 {
		t.Errorf("the private folder holds %v (%v)", entries, err)
	}
	// A file that cannot be read stops neither the other files nor the next part.
	put(t, filepath.Join(user, "data", "a", "first"), "user", time.Hour)
	if err := os.Chmod(filepath.Join(user, "data", "a", "first"), 0); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(user, "data", "b"), "user", time.Hour)
	if code := Main([]string{user, private, "data", "other"}, &diagnostics); code != 1 {
		t.Errorf("a file that cannot be read gives exit %d", code)
	}
	for _, name := range []string{"data/b", "other/file"} {
		if _, err := os.Stat(filepath.Join(private, name)); err != nil {
			t.Errorf("one bad file stopped the copy: %v", err)
		}
	}
	if code := Main([]string{user, private}, &diagnostics); code != 2 {
		t.Errorf("a call without a part exits with %d", code)
	}
}
