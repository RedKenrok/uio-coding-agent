package bash

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// newTestOutputFiles opens a folder of the test for at most limit bytes.
func newTestOutputFiles(t *testing.T, limit int64) *OutputFiles {
	t.Helper()
	files, err := NewOutputFiles(t.TempDir(), limit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = files.Close() })
	return files
}

// savedText reads the file that a reference names, the way a command reads it through the variable.
func savedText(t *testing.T, files *OutputFiles, reference string) string {
	t.Helper()
	name, found := strings.CutPrefix(reference, "$"+OutputVariable+"/")
	if !found {
		t.Fatalf("reference %q does not name a file", reference)
	}
	content, err := os.ReadFile(filepath.Join(files.Folder(), name))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

// folderNames lists the files that are in the folder now.
func folderNames(t *testing.T, files *OutputFiles) []string {
	t.Helper()
	entries, err := os.ReadDir(files.Folder())
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// TestOutputFilesInParallel protects outputs of commands that run at the same time: each gets a file of its own that only the user can read.
func TestOutputFilesInParallel(t *testing.T) {
	files := newTestOutputFiles(t, 1<<20)
	references := make([]string, 16)
	var group sync.WaitGroup
	for index := range references {
		group.Go(func() {
			output := files.create()
			for range 100 {
				output.write([]byte{byte('a' + index)})
			}
			references[index] = output.keep()
		})
	}
	group.Wait()
	for index, reference := range references {
		if got := savedText(t, files, reference); got != strings.Repeat(string(rune('a'+index)), 100) {
			t.Fatalf("%s holds %q", reference, got)
		}
	}
	info, err := os.Stat(filepath.Join(files.Folder(), "1.txt"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal(info, err)
	}
}

// TestOutputFilesRefuseLinks protects files elsewhere: uio writes outside the sandbox, so a link that a command placed at the next name must not lead the output to its target.
func TestOutputFilesRefuseLinks(t *testing.T) {
	files := newTestOutputFiles(t, 1<<20)
	target := filepath.Join(t.TempDir(), "target")
	for name, content := range map[string]string{target: "untouched", filepath.Join(files.Folder(), "2.txt"): "taken"} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(target, filepath.Join(files.Folder(), "1.txt")); err != nil {
		t.Fatal(err)
	}
	output := files.create()
	output.write([]byte("output"))
	if reference := output.keep(); reference != "$UIO_OUTPUT/3.txt" || savedText(t, files, reference) != "output" {
		t.Fatal(reference)
	}
	if content, err := os.ReadFile(target); err != nil || string(content) != "untouched" {
		t.Fatal(string(content), err)
	}
}

// TestOutputFilesLimit protects the disk: an output that does not fit is removed as a whole, and its bytes are free for the next one.
func TestOutputFilesLimit(t *testing.T) {
	files := newTestOutputFiles(t, 10)
	large := files.create()
	large.write([]byte("12345678"))
	large.write([]byte("90123"))
	large.write([]byte("dropped"))
	if reference := large.keep(); reference != "" || len(folderNames(t, files)) != 0 {
		t.Fatal(reference, folderNames(t, files))
	}
	fitting := files.create()
	fitting.write([]byte("1234567890"))
	if savedText(t, files, fitting.keep()) != "1234567890" {
		t.Fatal("the bytes of the removed file still count")
	}
	// A kept file stays, whatever is called on it later.
	fitting.discard()
	if len(folderNames(t, files)) != 1 || files.used.Load() != 10 {
		t.Fatal(folderNames(t, files), files.used.Load())
	}
}

// TestOutputFilesUnavailable protects commands from problems with the files: without a folder, or with one that is gone, nothing is kept and nothing fails.
func TestOutputFilesUnavailable(t *testing.T) {
	if _, err := NewOutputFiles(filepath.Join(t.TempDir(), "missing"), 10); err == nil {
		t.Fatal("a missing folder was opened")
	}
	var none *OutputFiles
	closed := newTestOutputFiles(t, 10)
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	for name, files := range map[string]*OutputFiles{"none": none, "closed": closed} {
		output := files.create()
		output.write([]byte("text"))
		if reference := output.keep(); reference != "" {
			t.Fatal(name, reference)
		}
		output.discard()
	}
	if none.Folder() != "" || none.Close() != nil {
		t.Fatal("nil files hold something")
	}
}
