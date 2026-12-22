package applypatch

import (
	"errors"
	"strings"
	"testing"
)

// TestMessyInputApplies protects the leniency the parser promises: each patch below is the same edit (two becomes 2 in a.txt) written the way models actually send it, wrapped, decorated or slightly off, and each must apply exactly that edit.
func TestMessyInputApplies(t *testing.T) {
	envelope := "*** Begin Patch\n*** Update File: a.txt\n one\n-two\n+2\n three\n*** End Patch\n"
	block := "a.txt\n<<<<<<< SEARCH\ntwo\n=======\n2\n>>>>>>> REPLACE\n"
	unified := "--- a/a.txt\n+++ b/a.txt\n@@ -1,3 +1,3 @@\n one\n-two\n+2\n three\n"
	for name, patch := range map[string]string{
		"plain envelope":              envelope,
		"fenced envelope":             "```diff\n" + envelope + "```\n",
		"fence inside heredoc":        "apply_patch <<'EOF'\n```\n" + envelope + "```\nEOF\n",
		"heredoc inside fence":        "```bash\napply_patch <<\"PATCH\"\n" + envelope + "PATCH\n```\n",
		"heredoc with dash":           "<<-EOF\n" + envelope + "EOF\n",
		"byte order mark":             "\ufeff" + envelope,
		"CRLF patch":                  strings.ReplaceAll(envelope, "\n", "\r\n"),
		"escaped newlines":            strings.ReplaceAll(envelope, "\n", `\n`),
		"no begin line":               strings.TrimPrefix(envelope, "*** Begin Patch\n"),
		"spaces around markers":       " \t*** Begin Patch \n  *** Update File:   a.txt  \n one\n-two\n+2\n three\n   *** End Patch\t\n",
		"blank lines between parts":   "\n\n*** Begin Patch\n\n*** Update File: a.txt\n@@\n one\n-two\n+2\n three\n\n*** End Patch\n\n\n",
		"unified numbers after @@":    "*** Begin Patch\n*** Update File: a.txt\n@@ -1,3 +1,3 @@\n one\n-two\n+2\n three\n*** End Patch\n",
		"quoted path":                 "*** Begin Patch\n*** Update File: \"a.txt\"\n-two\n+2\n*** End Patch\n",
		"backticked path":             "*** Begin Patch\n*** Update File: `a.txt`\n-two\n+2\n*** End Patch\n",
		"context without its space":   "*** Begin Patch\n*** Update File: a.txt\n-two\n+2\n\n*** End Patch\n",
		"anchor then context":         "*** Begin Patch\n*** Update File: a.txt\n@@ one\n-two\n+2\n*** End Patch\n",
		"plain block":                 block,
		"block with heading path":     "### a.txt\n<<<<<<< SEARCH\ntwo\n=======\n2\n>>>>>>> REPLACE\n",
		"block with bold path":        "**a.txt**:\n```text\n<<<<<<< SEARCH\ntwo\n=======\n2\n>>>>>>> REPLACE\n```\n",
		"markers without space":       "a.txt\n<<<<<<<SEARCH\ntwo\n=======\n2\n>>>>>>>REPLACE\n",
		"nine-character markers":      "a.txt\n<<<<<<<<< SEARCH\ntwo\n=========\n2\n>>>>>>>>> REPLACE\n",
		"block trailing spaces":       "a.txt\n<<<<<<< SEARCH  \ntwo   \n=======  \n2\n>>>>>>> REPLACE  \n",
		"fenced block":                "```\n" + block + "```\n",
		"git diff":                    "diff --git a/a.txt b/a.txt\nindex 3b18e51..a1b2c3d 100644\n" + unified,
		"unified without prefixes":    "--- a.txt\t2026-01-01 00:00:00\n+++ a.txt\t2026-01-02 00:00:00\n@@ -2 +2 @@\n-two\n+2\n",
		"unified wrong numbers":       "--- a/a.txt\n+++ b/a.txt\n@@ -40,7 +40,7 @@ func main\n one\n-two\n+2\n three\n",
		"unified blank without space": "--- a/a.txt\n+++ b/a.txt\n@@\n-two\n+2\n three\n",
		"fenced unified":              "```diff\n" + unified + "```\n",
	} {
		t.Run(name, func(t *testing.T) {
			space := newWorkspace(t, map[string]string{"a.txt": "one\ntwo\nthree\n"})
			space.expect(patch, 0, "Updated a.txt", map[string]string{"a.txt": "one\n2\nthree\n"})
		})
	}
}

// TestNearMissesAreRefused protects the other side of the leniency: input whose meaning is not certain is refused with a message that says what to fix, and nothing is written.
func TestNearMissesAreRefused(t *testing.T) {
	for name, testCase := range map[string]struct{ patch, message string }{
		"cut off envelope":        {"*** Begin Patch\n*** Update File: a.txt\n-two\n+2\n", "does not end with *** End Patch"},
		"text after end":          {"*** Begin Patch\n*** Update File: a.txt\n-two\n+2\n*** End Patch\nDone!\n", "text after *** End Patch"},
		"marker before begin":     {"*** Move to: b.txt\n", "unrecognized patch"},
		"move without update":     {"*** Begin Patch\n*** Add File: b.txt\n*** Move to: c.txt\n*** End Patch\n", "*** Move to: must follow *** Update File: directly"},
		"end of file alone":       {"*** Begin Patch\n*** Update File: a.txt\n*** End of File\n*** End Patch\n", "*** End of File must close a hunk"},
		"lines after end of file": {"*** Begin Patch\n*** Update File: a.txt\n-three\n+3\n*** End of File\n-one\n*** End Patch\n", "no lines may follow *** End of File"},
		"empty path":              {"*** Begin Patch\n*** Update File:   \n-two\n+2\n*** End Patch\n", "the file path is missing"},
		"delete with lines":       {"*** Begin Patch\n*** Delete File: a.txt\n-one\n*** End Patch\n", "*** Delete File: takes no lines"},
		"stray replace marker":    {"a.txt\n>>>>>>> REPLACE\n<<<<<<< SEARCH\ntwo\n=======\n2\n>>>>>>> REPLACE\n", "outside a block"},
		"nested search":           {"a.txt\n<<<<<<< SEARCH\ntwo\n<<<<<<< SEARCH\n=======\n2\n>>>>>>> REPLACE\n", "a new <<<<<<< SEARCH before"},
		"diff without hunks":      {"--- a/a.txt\n+++ b/a.txt\n", "has no hunks"},
		"hunk before header":      {"--- a/a.txt\n@@ -1 +1 @@\n-one\n+1\n", "a hunk before the --- and +++ lines"},
		"both sides dev null":     {"--- /dev/null\n+++ /dev/null\n@@\n+x\n", "both sides are /dev/null"},
		"prose":                   {"Here is the change you asked for: replace two with 2.", "unrecognized patch"},
		"only a heredoc":          {"<<'EOF'\nEOF\n", "the patch is empty"},
		"only a fence":            {"```\n```\n", "the patch is empty"},
	} {
		t.Run(name, func(t *testing.T) {
			space := newWorkspace(t, map[string]string{"a.txt": "one\ntwo\nthree\n"})
			space.expect(testCase.patch, ExitUsage, testCase.message, map[string]string{"a.txt": "one\ntwo\nthree\n"})
		})
	}
}

// TestContentThatLooksLikeMarkers protects file content that resembles the syntax: added and removed lines that start with *** or @@, a diff of a diff, and SEARCH text with conflict markers that are not alone on their line.
func TestContentThatLooksLikeMarkers(t *testing.T) {
	space := newWorkspace(t, map[string]string{"notes.md": "*** important\n@@ marker\n-- dashes\n", "patch.diff": "--- a/x\n+++ b/x\n"})
	space.expect("*** Begin Patch\n*** Update File: notes.md\n-*** important\n+*** urgent\n @@ marker\n--- dashes\n+++ pluses\n*** End Patch\n", 0, "Updated notes.md", map[string]string{"notes.md": "*** urgent\n@@ marker\n++ pluses\n"})
	space.expect("--- a/patch.diff\n+++ b/patch.diff\n@@ -1,2 +1,2 @@\n---- a/x\n+--- a/y\n +++ b/x\n", 0, "Updated patch.diff", map[string]string{"patch.diff": "--- a/y\n+++ b/x\n"})
	space.expect("notes.md\n<<<<<<< SEARCH\n@@ marker\n=======\n<<< not a marker >>>\n>>>>>>> REPLACE\n", 0, "Updated notes.md", map[string]string{"notes.md": "*** urgent\n<<< not a marker >>>\n++ pluses\n"})
}

// roundTripLines is the vocabulary of FuzzRoundTrip: repeated lines make hunks ambiguous, and indented, blank and marker-like lines test that content never reads as syntax.
var roundTripLines = []string{"alpha", "beta", "", "    gamma", "\tdelta", "x = 1", "alpha", "*** note", "-dash", "+plus", " lead", "@@ at", "<<< angle", "trailing  "}

// pickLines turns fuzz bytes into lines of the vocabulary.
func pickLines(data []byte, limit int) []string {
	var lines []string
	for _, value := range data {
		if len(lines) == limit {
			break
		}
		lines = append(lines, roundTripLines[int(value)%len(roundTripLines)])
	}
	return lines
}

// blockPart writes lines as the part of a search_replace block, each ending in a newline, so a part with no lines writes nothing.
func blockPart(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// FuzzRoundTrip writes one random edit in each of the three formats and checks that each applies exactly that edit, or is refused because its old lines fit at more than one place. A parser that misreads any content line fails here.
func FuzzRoundTrip(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6}, uint8(2), uint8(1), []byte{9, 10})
	f.Add([]byte{7, 8, 9, 10, 11, 12, 13}, uint8(0), uint8(3), []byte{})
	f.Add([]byte{1, 1, 1, 1}, uint8(3), uint8(1), []byte{2})
	f.Fuzz(func(t *testing.T, fileBytes []byte, start, removed uint8, addedBytes []byte) {
		lines := pickLines(fileBytes, 40)
		if len(lines) == 0 {
			return
		}
		position := int(start) % len(lines)
		count := min(int(removed)%4, len(lines)-position)
		added := pickLines(addedBytes, 4)
		before := lines[max(0, position-2):position]
		after := lines[position+count : min(len(lines), position+count+2)]
		old := append(append(append([]string{}, before...), lines[position:position+count]...), after...)
		if len(old) == 0 || (count == 0 && len(added) == 0) {
			return
		}
		result := append(append(append([]string{}, lines[:position]...), added...), lines[position+count:]...)
		// Removing every line leaves an empty file, not a file with one empty line.
		expected := ""
		if len(result) > 0 {
			expected = strings.Join(result, "\n") + "\n"
		}
		var hunk strings.Builder
		for _, line := range before {
			hunk.WriteString(" " + line + "\n")
		}
		for _, line := range lines[position : position+count] {
			hunk.WriteString("-" + line + "\n")
		}
		for _, line := range added {
			hunk.WriteString("+" + line + "\n")
		}
		for _, line := range after {
			hunk.WriteString(" " + line + "\n")
		}
		replacement := append(append(append([]string{}, before...), added...), after...)
		patches := map[Format]string{
			FormatApplyPatch:    "*** Begin Patch\n*** Update File: f.txt\n@@\n" + hunk.String() + "*** End Patch\n",
			FormatUnified:       "--- a/f.txt\n+++ b/f.txt\n@@ -1 +1 @@\n" + hunk.String(),
			FormatSearchReplace: "f.txt\n<<<<<<< SEARCH\n" + strings.Join(old, "\n") + "\n=======\n" + blockPart(replacement) + ">>>>>>> REPLACE\n",
		}
		content := strings.Join(lines, "\n") + "\n"
		for format, patch := range patches {
			changes, parsed, err := Parse(patch)
			if err != nil || parsed != format || len(changes) != 1 || len(changes[0].Hunks) != 1 {
				t.Fatalf("%s did not parse: %v\n%s", format, err, patch)
			}
			current := &state{file: parseDocument(content)}
			hunk := changes[0].Hunks[0]
			if hunk.block() {
				_, err = current.placeBlock("f.txt", hunk, 1)
			} else {
				_, err = current.placeHunk("f.txt", hunk)
			}
			var notFit *NotFitError
			switch {
			case errors.As(err, &notFit) && strings.Contains(notFit.Message, " fits at lines "):
				// The old lines also occur elsewhere, so refusing is the correct answer.
			case err != nil:
				t.Fatalf("%s: %v\npatch:\n%s\nfile:\n%s", format, err, patch, content)
			case current.file.String() != expected:
				t.Fatalf("%s applied %q, want %q\npatch:\n%s", format, current.file.String(), expected, patch)
			}
		}
	})
}
