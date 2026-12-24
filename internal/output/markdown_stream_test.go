package output

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/creack/pty"
)

// TestTerminalThemeUsesBaseColorsWithoutBackground protects the default "terminal" theme: it uses only dim, bold and the 16 base ANSI colors with no 256-color codes and no background fill.
func TestTerminalThemeUsesBaseColorsWithoutBackground(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	presentation := &Presentation{
		Theme:         "terminal",
		stdout:        writer,
		stderr:        writer,
		stdoutSupport: support{supported: true, color: true, extended: true, emphasis: true},
		stderrSupport: support{supported: true, color: true, extended: true, emphasis: true},
	}
	presentation.blockLine(Metadata, "> go test ./...")
	presentation.blockLine(Error, "< exit 1 (~20 tokens, 0.1s)")
	presentation.closeBlock()
	_ = presentation.Line(Warning, "uio: check warning")
	if err := presentation.Answer("## Section\n\nUse `apply_patch` and **bold**.\n\n```python\ndef f():\n    return 1\n```\n"); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	gotBytes, _ := io.ReadAll(reader)
	_ = reader.Close()
	got := string(gotBytes)
	if strings.Contains(got, "\x1b[48;") || strings.Contains(got, "\x1b[38;5;") {
		t.Fatalf("terminal theme emitted 256-color or background fill: %q", got)
	}
	for _, want := range []string{"\x1b[2m> go test", "\x1b[31m< exit 1", "\x1b[33mcheck warning", "\x1b[1;34m## Section\x1b[0m", "\x1b[36mapply_patch\x1b[0m", "\x1b[1mbold\x1b[0m", "\ndef f():\n    return 1\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("terminal theme output missing %q:\n%q", want, got)
		}
	}
}

// TestLiveMarkdownStreamingMatchesWholeRenderAndKeepsPartialOnCancel protects Plan 4 item 2: Markdown answers stream block by block as headings, paragraphs, code blocks, lists and tables finish, final output matches whole-turn rendering, and interrupting mid-answer leaves already-shown blocks intact.
func TestLiveMarkdownStreamingMatchesWholeRenderAndKeepsPartialOnCancel(t *testing.T) {
	document := "# Overview\n\nFirst paragraph with `code` and **bold**.\n\n```python\ndef add(a, b):\n    return a + b\n```\n\n- first item\n- second item\n\n| Key | Value |\n| --- | --- |\n| one | 1 |\n| two | 2 |\n\nFinal line."
	whole := (&Presentation{Theme: "terminal", stdoutSupport: support{supported: true, color: true, extended: true, emphasis: true}}).renderMarkdown(document, 80)

	for _, chunkSize := range []int{1, 7, 29, 128} {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		presentation := &Presentation{
			Theme:         "terminal",
			stdout:        writer,
			stderr:        writer,
			stdoutSupport: support{supported: true, color: true, extended: true, emphasis: true},
			stderrSupport: support{supported: true, color: true, extended: true, emphasis: true},
		}
		answer := presentation.NewAnswer(context.Background(), AnswerOptions{Level: "tools", Interactive: true, TTY: true})
		var firstStreamed []byte
		streamedEarly := false
		for pos := 0; pos < len(document); pos += chunkSize {
			end := min(pos+chunkSize, len(document))
			answer.Text(document[pos:end])
			if !streamedEarly && answer.markdown.printed && end < len(document) {
				streamedEarly = true
			}
		}
		if !streamedEarly {
			t.Fatalf("chunkSize %d: expected blocks to stream before Turn finished", chunkSize)
		}
		if err := answer.Turn(document, true); err != nil {
			t.Fatal(err)
		}
		answer.Close()
		_ = writer.Close()
		gotBytes, _ := io.ReadAll(reader)
		_ = reader.Close()
		_ = firstStreamed
		got := strings.TrimRight(string(gotBytes), "\n") + "\n"
		// The first text of a run starts below an empty row.
		want := "\n" + strings.TrimRight(whole, "\n") + "\n"
		if got != want {
			t.Fatalf("chunkSize %d mismatch:\ngot:\n%q\nwant:\n%q", chunkSize, got, want)
		}
	}

	// Simulate Ctrl+C mid-answer: blocks already printed remain on stdout even without calling Turn.
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	presentation := &Presentation{
		Theme:         "terminal",
		stdout:        writer,
		stderr:        writer,
		stdoutSupport: support{supported: true, color: true, extended: true, emphasis: true},
		stderrSupport: support{supported: true, color: true, extended: true, emphasis: true},
	}
	answer := presentation.NewAnswer(ctx, AnswerOptions{Level: "tools", Interactive: true, TTY: true})
	answer.Text("# First Heading\n\nCompleted paragraph.\n\nUnfinished third ")
	cancel()
	answer.Close()
	_ = writer.Close()
	partialBytes, _ := io.ReadAll(reader)
	_ = reader.Close()
	partial := string(partialBytes)
	if !strings.Contains(partial, "# First Heading") || !strings.Contains(partial, "Completed paragraph.") {
		t.Fatalf("expected already-streamed blocks to stay on interrupt, got %q", partial)
	}
}

// TestCommandPreviewHeredocAndApplyPatch protects readable command summaries for heredocs and apply_patch invocations across all three patch formats.
func TestCommandPreviewHeredocAndApplyPatch(t *testing.T) {
	heredoc := "cat <<'EOF' > script.sh\n#!/bin/sh\necho one\necho two\nEOF"
	if got := CommandPreview(heredoc); got != "cat <<'EOF' > script.sh (heredoc, 3 lines)" {
		t.Fatalf("heredoc preview = %q", got)
	}
	oneLineHeredoc := "cat <<EOF\nonly one\nEOF"
	if got := CommandPreview(oneLineHeredoc); got != "cat <<EOF (heredoc, 1 line)" {
		t.Fatalf("one-line heredoc preview = %q", got)
	}
	envelope := "apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: internal/a.go\n@@\n-old\n+new\n*** Add File: internal/b.go\n+hi\n*** End Patch\nEOF"
	if got := CommandPreview(envelope); got != "apply_patch internal/a.go, internal/b.go" {
		t.Fatalf("envelope patch preview = %q", got)
	}
	searchReplace := "apply_patch --check <<'EOF'\nsrc/app.py\n<<<<<<< SEARCH\na\n=======\nb\n>>>>>>> REPLACE\nEOF"
	if got := CommandPreview(searchReplace); got != "apply_patch --check src/app.py" {
		t.Fatalf("search_replace patch preview = %q", got)
	}
	unified := "apply_patch <<'EOF'\n--- a/old.txt\n+++ b/old.txt\n@@ -1 +1 @@\n-a\n+b\nEOF"
	if got := CommandPreview(unified); got != "apply_patch old.txt" {
		t.Fatalf("unified patch preview = %q", got)
	}
	plain := "go test ./..."
	if got := CommandPreview(plain); got != plain {
		t.Fatalf("plain command preview = %q", got)
	}
	_ = core.Command{}
}

// TestStartPagerOnTTY protects piping history output through $PAGER on a terminal and handling early pager exit cleanly.
func TestStartPagerOnTTY(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = master.Close(); _ = slave.Close() }()
	presentation := NewPresentation("terminal", slave, slave, true)
	finish, started := presentation.StartPager(`sed 's/^/PAGED:/'`)
	if !started {
		t.Fatal("expected pager to start on PTY")
	}
	got := terminalRead(t, master, func() {
		presentation.Println("hello history")
		if err := finish(); err != nil {
			t.Errorf("pager finish error: %v", err)
		}
		_, _ = slave.WriteString("END_SAMPLE")
	})
	if !strings.Contains(got, "PAGED:hello history") {
		t.Fatalf("expected paged output, got %q", got)
	}
}
