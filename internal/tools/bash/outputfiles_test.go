package bash

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/tokens"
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

// finished runs data through a capture and finish the way Launch does, in writes of the size that drain uses, and returns the result with the files that stay.
func finished(t *testing.T, tool Tool, command, data string) core.Result {
	t.Helper()
	capture := Capture{Limit: 256 << 10, files: tool.Files}
	for part := range slices.Chunk([]byte(data), 8192) {
		// Capture always returns a nil error.
		_, _ = capture.Write(part)
	}
	result := tool.finish(core.Result{Status: core.ToolCompleted}, core.Command{Text: command, Count: 1}, arguments{}, &capture, 0)
	capture.file.discard()
	if capture.raw != nil && len(capture.raw) > capture.Limit && !capture.media {
		t.Fatal("the capture holds more text in memory than its limit")
	}
	return result
}

// markerReference finds the file that the marker of a cut excerpt names.
var markerReference = regexp.MustCompile(`omitted, about \d+ tokens; whole output until this run ends: (\$UIO_OUTPUT/\d+\.txt)\]`)

// TestCutOutputIsSaved protects the promise of the marker: the file holds exactly the printed bytes, on both sides of the size at which the capture moves them out of memory, and the excerpt with the name of the file stays within the token limit.
func TestCutOutputIsSaved(t *testing.T) {
	for _, family := range families {
		for _, size := range []int{128 << 10, 256<<10 - 1, 256 << 10, 256<<10 + 1, 3 << 20} {
			files := newTestOutputFiles(t, 16<<20)
			data := strings.Repeat("0123456789abcde\n", size/16+1)[:size-4] + "\x1b[0m"
			result := finished(t, Tool{Files: files, ModelTokens: 512, Tokenizer: family}, "make", data)
			match := markerReference.FindStringSubmatch(result.ModelOutput)
			if match == nil || result.SavedOutput != "" || tokens.Count(family, result.ModelOutput) > 512 {
				t.Fatalf("%s %d: %q %q", family, size, result.SavedOutput, result.ModelOutput)
			}
			if savedText(t, files, match[1]) != data {
				t.Fatalf("%s %d: the file does not hold the printed bytes", family, size)
			}
		}
	}
}

// TestLabelNamesSavedOutput protects the outputs whose excerpt has no marker, but still lacks something: the result names the file for the label.
func TestLabelNamesSavedOutput(t *testing.T) {
	long := "[{\"body\":\"" + strings.Repeat("words and more words ", 4000) + "\"}]\n"
	for name, testCase := range map[string]struct {
		tool Tool
		data string
	}{
		"shortened strings":       {Tool{ModelTokens: 1024, Minify: MinifyAuto}, long},
		"folded and dropped text": {Tool{ModelTokens: 1024, Minify: MinifyAuto}, strings.Repeat("the same line\n", 40000)},
		"limit too small":         {Tool{ModelTokens: 100}, long},
	} {
		files := newTestOutputFiles(t, 16<<20)
		testCase.tool.Files = files
		result := finished(t, testCase.tool, "make", testCase.data)
		if result.SavedOutput == "" || strings.Contains(result.ModelOutput, OutputVariable) || savedText(t, files, result.SavedOutput) != testCase.data {
			t.Fatalf("%s: %q %.300q", name, result.SavedOutput, result.ModelOutput)
		}
	}
}

// TestCompleteOutputLeavesNoFile protects results that need no file: output the model sees in full, output that only lossless transforms changed, binary output, also when it turns binary late, and output over the limit of the run. Their text is the same as without files.
func TestCompleteOutputLeavesNoFile(t *testing.T) {
	text := strings.Repeat("0123456789abcde\n", 20000)
	for name, testCase := range map[string]struct {
		limit int64
		tool  Tool
		data  string
	}{
		"complete":       {16 << 20, Tool{Minify: MinifyAuto}, "short\n"},
		"lossless":       {16 << 20, Tool{Minify: MinifyAuto}, "{\n" + strings.Repeat("  \"key\":  1,\n", 200) + "  \"last\": 1\n}\n"},
		"binary":         {16 << 20, Tool{}, "\x00\x01" + text},
		"late binary":    {16 << 20, Tool{}, text + "\x00" + text},
		"over the limit": {300 << 10, Tool{}, text},
	} {
		plain := finished(t, testCase.tool, "make", testCase.data)
		files := newTestOutputFiles(t, testCase.limit)
		testCase.tool.Files = files
		result := finished(t, testCase.tool, "make", testCase.data)
		if result.ModelOutput != plain.ModelOutput || result.SavedOutput != "" || len(folderNames(t, files)) != 0 || files.used.Load() != 0 {
			t.Fatalf("%s: %v %q %.300q", name, folderNames(t, files), result.SavedOutput, result.ModelOutput)
		}
	}
}
