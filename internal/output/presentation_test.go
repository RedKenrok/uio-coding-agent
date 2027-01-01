package output

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/creack/pty"
)

// summaryFinished is the end time of every run that the tests of this package summarize.
var summaryFinished = time.Date(2027, 1, 1, 18, 42, 0, 0, time.UTC)

// TestTerminalCapabilities protects the capability allowlist: layout and color need a known terminal name, a real terminal and an eligible stream, and NO_COLOR removes color but not layout.
func TestTerminalCapabilities(t *testing.T) {
	for _, testCase := range []struct {
		terminalName, noColor                     string
		tty, eligible, supported, color, extended bool
	}{
		{"xterm-256color", "", true, true, true, true, true},
		{"xterm", "", true, true, true, true, false},
		{"vt100", "", true, true, true, false, false},
		{"xterm-256color", "1", true, true, true, false, true},
		{"xterm-256color", "", false, true, false, false, false},
		{"xterm-256color", "", true, false, false, false, false},
		{"", "", true, true, false, false, false},
		{"dumb", "", true, true, false, false, false},
		{"invented", "", true, true, false, false, false},
	} {
		got := terminalSupport(testCase.terminalName, testCase.noColor, testCase.tty, testCase.eligible)
		if got.supported != testCase.supported || got.color != testCase.color || got.extended != testCase.extended {
			t.Fatalf("%+v: %+v", testCase, got)
		}
	}
}

// terminalPair opens a pseudo-terminal, 48 columns wide, so tests can use its slave as a real terminal stream and read what was written from its master.
func terminalPair(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = master.Close(); _ = slave.Close() })
	if err := pty.Setsize(master, &pty.Winsize{Cols: 48, Rows: 30}); err != nil {
		t.Fatal(err)
	}
	return master, slave
}

// terminalRead runs the writing callback while a goroutine drains the master side, and returns everything up to the END_SAMPLE marker the callback must write last. The marker is how the test knows the terminal has delivered all output. Line endings are normalized so expectations can use newlines.
func terminalRead(t *testing.T, master *os.File, write func()) string {
	t.Helper()
	done := make(chan string, 1)
	go func() {
		var received strings.Builder
		chunk := make([]byte, 4096)
		for {
			count, err := master.Read(chunk)
			received.Write(chunk[:count])
			if strings.Contains(received.String(), "END_SAMPLE") || err != nil {
				done <- received.String()
				return
			}
		}
	}()
	write()
	select {
	case text := <-done:
		return strings.ReplaceAll(text, "\r\n", "\n")
	case <-time.After(5 * time.Second):
		t.Fatal("terminal read timed out")
		return ""
	}
}

// TestPresentationDescriptorsAndPalette protects the decoration of stderr and the purity of stdout for every theme: hostile escape sequences are removed, colors follow the theme and NO_COLOR, and a redirected stdout receives the raw answer.
func TestPresentationDescriptorsAndPalette(t *testing.T) {
	for _, theme := range []string{"light", "dark", "plain"} {
		for _, noColor := range []string{"", "disabled"} {
			t.Run(theme+noColor, func(t *testing.T) {
				t.Setenv("TERM", "xterm-256color")
				t.Setenv("NO_COLOR", noColor)
				t.Setenv("CLICOLOR_FORCE", "1")
				master, slave := terminalPair(t)
				pipeReader, pipeWriter, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = pipeReader.Close(); _ = pipeWriter.Close() }()
				presentation := NewPresentation(theme, pipeWriter, slave, true)
				got := terminalRead(t, master, func() {
					if err := presentation.Line(Warning, "uio: first\x1b]0;hostile\a\nsecond\x1b[2J"); err != nil {
						t.Fatal(err)
					}
					if err := presentation.Line(Error, "uio: failure"); err != nil {
						t.Fatal(err)
					}
					if err := presentation.Answer("# Raw answer\n"); err != nil {
						t.Fatal(err)
					}
					_ = presentation.Line(Metadata, "END_SAMPLE")
				})
				_ = pipeWriter.Close()
				raw, _ := io.ReadAll(pipeReader)
				if string(raw) != "# Raw answer\n" {
					t.Fatal(string(raw))
				}
				if strings.Contains(got, "hostile") || strings.Contains(got, "2J") {
					t.Fatal(got)
				}
				styled := theme != "plain" && noColor == ""
				if strings.Contains(got, "\x1b[") != styled {
					t.Fatal(got)
				}
				if styled {
					warning, errorColor := "130", "160"
					if theme == "dark" {
						warning, errorColor = "214", "203"
					}
					for _, expected := range []string{"\x1b[38;5;" + warning + "mfirst\x1b[0m\n", "\x1b[38;5;" + warning + "msecond\x1b[0m\n", "\x1b[38;5;" + errorColor + "merror: failure\x1b[0m\n"} {
						if !strings.Contains(got, expected) {
							t.Fatal(got, expected)
						}
					}
				}
			})
		}
	}
}

// TestMarkdownDescriptorFallback protects the choice between rendered Markdown and raw text: stdout renders Markdown only when it is an eligible terminal, and a pipe on stderr never receives escape sequences.
func TestMarkdownDescriptorFallback(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "")
	for _, eligible := range []bool{true, false} {
		master, slave := terminalPair(t)
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = reader.Close(); _ = writer.Close() }()
		presentation := NewPresentation("dark", slave, writer, eligible)
		got := terminalRead(t, master, func() {
			_ = presentation.Answer("# Heading\n")
			_ = presentation.Line(Error, "uio: failure")
			_, _ = slave.WriteString("END_SAMPLE")
		})
		_ = writer.Close()
		received, _ := io.ReadAll(reader)
		if strings.Contains(string(received), "\x1b") {
			t.Fatal(string(received))
		}
		if strings.Contains(got, "\x1b[1;38;5;75m# Heading\x1b[0m") != eligible {
			t.Fatal(got)
		}
		if strings.Contains(got, "\x1b") != eligible {
			t.Fatal(got)
		}
	}
}

// TestCompletionSummary protects the closing line of a run for every verbosity: nothing when quiet, one compact line without a cost, and a labeled list with the full model name when verbose.
func TestCompletionSummary(t *testing.T) {
	t.Setenv("LC_ALL", "en_US.UTF-8")
	cost := 0.000420
	cached := int64(400)
	usage := core.Usage{Input: 500, Output: 80, Cached: &cached}
	last := core.Usage{Input: 300, Output: 40}
	footer := func(cost *float64) Footer {
		return Footer{Model: "anthropic/claude-opus-5-6", Effort: "high", Usage: usage, Cost: cost, Window: 272_000, Last: &last}
	}
	for _, testCase := range []struct {
		level, status string
		steps         int
		cost          *float64
		want          string
	}{
		{"quiet", "completed", 3, &cost, ""},
		{"compact", "completed", 3, &cost, "0.9s 18:42 anthropic/opus-5.6/high ↹3 ↑500 ↓80 ↻400/80.0% ○0.1%/272k\n"},
		{"tools", "failed", 1, nil, "failed 0.9s 18:42 anthropic/opus-5.6/high ↹1 ↑500 ↓80 ↻400/80.0% ○0.1%/272k\n"},
		{"tools", "cancelled", 0, nil, "cancelled 0.9s 18:42 anthropic/opus-5.6/high ↹0 ↑500 ↓80 ↻400/80.0% ○0.1%/272k\n"},
		{"verbose", "completed", 3, &cost, "Time: 0.9s\nFinished: 2027-01-01 18:42\nModel: anthropic/claude-opus-5-6\nEffort: high\nTurns: 3\nInput tokens: 500\nOutput tokens: 80\nCached tokens: 400\nCache hit rate: 80.0%\nCache write tokens: unknown\nBilled tokens: 180\nEstimated cost: <$0.001\nContext: 0.1% of 272k\n"},
	} {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		presentation := NewPresentation("light", writer, writer, true)
		err = presentation.Summary(testCase.level, testCase.steps, 920*time.Millisecond, summaryFinished, footer(testCase.cost), testCase.status)
		_ = writer.Close()
		received, _ := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil || string(received) != testCase.want {
			t.Fatalf("%s: %q %v", testCase.level, received, err)
		}
	}
}

// TestCompactPresentationCleanup protects the terminal state after a compact run in every theme: the status line is cleared before the answer, every color is closed, and a status line is cut to the narrowed terminal width without counting control sequences.
func TestCompactPresentationCleanup(t *testing.T) {
	for _, theme := range []string{"light", "dark", "plain"} {
		for _, noColor := range []string{"", "1"} {
			t.Setenv("TERM", "xterm-256color")
			t.Setenv("NO_COLOR", noColor)
			master, slave := terminalPair(t)
			presentation := NewPresentation(theme, slave, slave, true)
			presentation.StartActivity("compact", true)
			got := terminalRead(t, master, func() {
				presentation.Waiting()
				presentation.ToolStarted(core.Command{Call: core.Call{Name: "bash", ID: "1"}, Count: 1, Text: "echo 界界界界界界界界界界界界界界界界界界界界界界界界界"})
				_ = presentation.Line(Warning, "uio: warning\nsecond line")
				_ = pty.Setsize(master, &pty.Winsize{Cols: 12, Rows: 30})
				presentation.ResizeActivity()
				presentation.CloseActivity()
				presentation.ResizeActivity()
				_ = presentation.Answer("Answer\n")
				_, _ = slave.WriteString("END_SAMPLE")
			})
			// A blank line separates the warning from the answer, after the activity line is cleared.
			if !strings.Contains(got, eraseStatus+"\nAnswer") || strings.Contains(got, "\x1b[2KEND_SAMPLE") {
				t.Fatal(got)
			}
			if strings.Count(got, "\x1b[38;") != strings.Count(got, "\x1b[0m") {
				t.Fatal("unclosed style", got)
			}
			for _, line := range strings.Split(got, "\r\x1b[2K") {
				if strings.HasPrefix(textutil.Clean(line), "uio: bash") && displayWidth(strings.Split(line, "\r")[0]) > 47 {
					t.Fatal("width includes controls", line)
				}
			}
		}
	}
}

// TestTranscriptSamples compares a full run transcript with a stored sample per theme, so a change to spacing, color or wording shows up as a reviewable diff. Set UIO_UPDATE_OUTPUT_FIXTURES=1 to rewrite the samples.
func TestTranscriptSamples(t *testing.T) {
	for _, theme := range []string{"plain", "light", "dark"} {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		presentation := &Presentation{Theme: theme, unicode: true, stdout: writer, stderr: writer, stdoutSupport: support{supported: theme != "plain", color: theme != "plain", extended: true}, stderrSupport: support{supported: true, color: theme != "plain", extended: true}}
		for _, command := range []string{"rg -n Parse internal/", "go test ./..."} {
			presentation.blockLine(Metadata, "> "+command)
			presentation.blockLine(Metadata, "< exit 0 (~340 tokens, 0.4s)")
			presentation.closeBlock()
		}
		_ = presentation.Line(Warning, "uio: instructions truncated; review the omitted files")
		if err := presentation.Answer("# Updated the parser\n\nAll tests pass. **Ready to review.**\n\n```go\nreturn nil\n```\n"); err != nil {
			t.Fatal(err)
		}
		cost := 0.000420
		_ = presentation.Summary("tools", 3, 920*time.Millisecond, summaryFinished, Footer{Model: "chatgpt/gpt-6.3-astra", Effort: "medium", Usage: core.Usage{Input: 500, Output: 80}, Cost: &cost, Window: 272_000, Last: &core.Usage{Input: 300, Output: 40}}, "completed")
		_ = presentation.Summary("tools", 1, 920*time.Millisecond, summaryFinished, Footer{Usage: core.Usage{Input: 500, Output: 80}}, "failed")
		_ = presentation.Line(Error, "uio: provider connection failed")
		_ = writer.Close()
		received, _ := io.ReadAll(reader)
		_ = reader.Close()
		path := "../../testdata/output/transcript-" + theme + ".ansi"
		if os.Getenv("UIO_UPDATE_OUTPUT_FIXTURES") == "1" {
			if err := os.WriteFile(path, received, 0600); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(received) != string(want) {
			t.Fatalf("%s:\n%s", theme, received)
		}
	}
}

// TestDifferentTerminalsHaveIndependentPresentation protects the split between streams: with stdout and stderr on different terminals the status line is not redrawn in place, the answer is styled for stdout, and the diagnostic for stderr.
func TestDifferentTerminalsHaveIndependentPresentation(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "")
	stdoutMaster, stdoutSlave := terminalPair(t)
	stderrMaster, stderrSlave := terminalPair(t)
	presentation := NewPresentation("light", stdoutSlave, stderrSlave, true)
	presentation.StartActivity("compact", true)
	if presentation.activity.replace {
		t.Fatal("separate terminals enabled replacement")
	}
	answer := terminalRead(t, stdoutMaster, func() {
		presentation.Waiting()
		_ = presentation.Answer("# Heading\n")
		_, _ = stdoutSlave.WriteString("END_SAMPLE")
	})
	diagnostic := terminalRead(t, stderrMaster, func() {
		_ = presentation.Line(Error, "uio: provider failed")
		_, _ = stderrSlave.WriteString("END_SAMPLE")
	})
	presentation.CloseActivity()
	if strings.Contains(answer, "\x1b[2K") || !strings.Contains(answer, "\x1b[1;38;5;25m# Heading\x1b[0m") || !strings.Contains(diagnostic, "\x1b[38;5;160merror: provider failed\x1b[0m") {
		t.Fatal(answer, diagnostic)
	}
}

// TestPresentationWriteFailureDoesNotEmitMore protects the failure state: after a write fails the error is kept and reported by Err, and later writes return the same error without touching the broken descriptor again.
func TestPresentationWriteFailureDoesNotEmitMore(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = reader.Close()
	_ = writer.Close()
	presentation := NewPresentation("light", writer, writer, true)
	err = presentation.Line(Warning, "first\nsecond")
	if err == nil || presentation.Err() == nil {
		t.Fatal("write error lost")
	}
	// The same failure value must come back, not a new error that wraps it.
	if got := presentation.Line(Error, "another"); got != err { //nolint:errorlint
		t.Fatal("repeated write after failure", got)
	}
}
