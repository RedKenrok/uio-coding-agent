package bash

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestCollapseBlankLines protects trailing whitespace removal and the collapsing of blank line runs, including at the start and end.
func TestCollapseBlankLines(t *testing.T) {
	for _, testCase := range []struct{ input, want string }{
		{"a  \n\n\n\tb\t\n", "a\n\n\tb\n"},
		{"a\n\n", "a\n\n"},
		{"\n\n\na", "\na"},
		{"", ""},
	} {
		if got := collapseBlankLines(testCase.input); got != testCase.want {
			t.Errorf("collapseBlankLines(%q) = %q, want %q", testCase.input, got, testCase.want)
		}
	}
}

// TestFoldRepeats protects folding of identical lines and of families of similar lines, and that short runs stay as they are.
func TestFoldRepeats(t *testing.T) {
	identical := strings.Repeat("waiting\n", 5) + "done\n"
	if got := foldRepeats(identical); got != "waiting\n[repeated 4 more times]\ndone\n" {
		t.Fatalf("%q", got)
	}
	var builder strings.Builder
	for i := 1; i <= 40; i++ {
		fmt.Fprintf(&builder, "Downloading layer %d/40 sha256:%x\n", i, i*7919)
	}
	builder.WriteString("pulled\n")
	got := foldRepeats(builder.String())
	want := "Downloading layer 1/40 sha256:1eef\nDownloading layer 2/40 sha256:3dde\n[36 similar lines]\nDownloading layer 39/40 sha256:4b669\nDownloading layer 40/40 sha256:4d558\npulled\n"
	if got != want {
		t.Fatalf("%q", got)
	}
	short := "ok a 0.1s\nok b 0.2s\n"
	if foldRepeats(short) != short {
		t.Fatal("short runs must stay")
	}
}

// TestFoldRepeatsKeepsErrorLines protects that a failure in the middle of a long run of similar lines stays visible.
func TestFoldRepeatsKeepsErrorLines(t *testing.T) {
	var builder strings.Builder
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&builder, "step %d\n", i)
		if i == 10 {
			builder.WriteString("step 10 FAILED: disk full\n")
		}
	}
	if got := foldRepeats(builder.String()); !strings.Contains(got, "step 10 FAILED: disk full\n") || !strings.Contains(got, "similar lines") {
		t.Fatalf("%q", got)
	}
}

// FuzzFoldRepeats protects that no rewrite breaks valid UTF-8 and that folding never drops a line that mentions an error.
func FuzzFoldRepeats(f *testing.F) {
	for _, seed := range []string{"a  \n\n\nb\n", strings.Repeat("x 1\n", 8), "error 1\nerror 2\n"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		for _, apply := range []func(string) string{collapseBlankLines, foldRepeats} {
			got := apply(input)
			if utf8.ValidString(input) && !utf8.ValidString(got) {
				t.Fatalf("%q became invalid UTF-8: %q", input, got)
			}
		}
		// Every line that mentions an error must survive folding, at least once.
		got := foldRepeats(input)
		for _, line := range strings.Split(input, "\n") {
			if alarming(line) && !strings.Contains(got, line) {
				t.Fatalf("foldRepeats dropped %q from %q: %q", line, input, got)
			}
		}
	})
}
