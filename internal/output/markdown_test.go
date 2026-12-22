package output

import (
	"os"
	"strings"
	"testing"
)

// TestMarkdownGolden renders a reference document at three widths and compares it with stored output, so a change to wrapping, lists, tables or code layout shows up as a reviewable diff. Set UIO_UPDATE_OUTPUT_FIXTURES=1 to rewrite the stored files. The presentation has no color, so the output must contain no escape sequences.
func TestMarkdownGolden(t *testing.T) {
	input, err := os.ReadFile("../../testdata/output/answer.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, width := range []int{80, 24, 4} {
		presentation := &Presentation{Theme: "light", stdoutSupport: support{supported: true}}
		got := presentation.renderMarkdown(string(input), width)
		path := "../../testdata/output/answer-" + widthLabel(width) + ".txt"
		if os.Getenv("UIO_UPDATE_OUTPUT_FIXTURES") == "1" {
			if err := os.WriteFile(path, []byte(got), 0600); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got != string(want) {
			t.Fatalf("width %d:\n%s", width, got)
		}
		if strings.Contains(got, "\x1b") {
			t.Fatal(got)
		}
	}
}

// widthLabel names the stored output file of a golden test width.
func widthLabel(width int) string {
	if width == 80 {
		return "80"
	}
	if width == 24 {
		return "24"
	}
	return "4"
}

// TestMarkdownFilteringAndLiteralCode protects the rule that model text cannot drive the terminal: control sequences written as entities are removed from prose and links, code keeps its literal content, and every escape sequence in the output comes from the renderer's own styles.
func TestMarkdownFilteringAndLiteralCode(t *testing.T) {
	for _, theme := range []string{"light", "dark"} {
		presentation := &Presentation{Theme: theme, stdoutSupport: support{supported: true, color: true, extended: true}}
		got := presentation.renderMarkdown("# hello &#27;[2J\n\n[x](https://example.test/&#27;[31m)\n\n```&#27;[2J\n\t  **literal** &amp; \\*\n```\n\n<i>visible</i>\n", 80)
		for _, hostile := range []string{"\x1b[2J", "\x1b[31m", "&#27;"} {
			if strings.Contains(got, hostile) {
				t.Fatal(got)
			}
		}
		if !strings.Contains(got, "\t  **literal** &amp; \\*") || !strings.Contains(got, "<i>visible</i>") {
			t.Fatal(got)
		}
		if strings.Count(got, "\x1b[") != 2*strings.Count(got, "\x1b[0m") {
			t.Fatal("untrusted controls", got)
		}
	}
}

// TestMarkdownWrappingCodeAndWidths protects wrapping by display width: wide characters count as two columns, wrapped list rows keep their indentation, and top-level code lines start at column 0 without wrapping.
func TestMarkdownWrappingCodeAndWidths(t *testing.T) {
	presentation := &Presentation{Theme: "light", stdoutSupport: support{supported: true}}
	got := presentation.renderMarkdown("- 界界 界界 界界\n\n```\n  long code stays on one line\n```\n", 10)
	if !strings.Contains(got, "- 界界\n  界界\n  界界") || !strings.Contains(got, "\n  long code stays on one line\n") || strings.Contains(got, "\n    long code") {
		t.Fatal(got)
	}
}

// TestUnicodeClustersRemainWhole protects text that is one visible character made of several code points (emoji sequences, flags, combining marks): cutting and wrapping must never split it.
func TestUnicodeClustersRemainWhole(t *testing.T) {
	for _, sample := range []string{"👩🏽‍💻", "🇳🇱", "界", "e\u0301"} {
		width := displayWidth(sample)
		if got := bounded(sample+"x", width); got != sample {
			t.Fatalf("split grapheme: %q", got)
		}
		got := wrap(sample+" "+sample, "", "", width)
		if got != sample+"\n"+sample {
			t.Fatalf("wrong wrapping: %q", got)
		}
	}
}

// TestDeclaredEmphasisAttributes protects the terminal allowlist for styles: italic and strikethrough are only emitted on terminals known to support them, while bold is used everywhere except the monochrome vt100.
func TestDeclaredEmphasisAttributes(t *testing.T) {
	for _, terminalName := range []string{"xterm-256color", "xterm", "linux", "rxvt", "vt100"} {
		presentation := &Presentation{Theme: "light", stdoutSupport: terminalSupport(terminalName, "", true, true)}
		got := presentation.renderMarkdown("**bold** *italic* ~~strike~~\n", 80)
		expected := terminalName == "xterm-256color" || terminalName == "xterm"
		if strings.Contains(got, "\x1b[3m") != expected || strings.Contains(got, "\x1b[9m") != expected {
			t.Fatal(terminalName, got)
		}
		if strings.Contains(got, "\x1b[1m") != (terminalName != "vt100") {
			t.Fatal(terminalName, got)
		}
	}
}
