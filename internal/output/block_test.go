package output

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// blockRun plays two bash calls and a progress line through a presentation that writes to a file, with stderr capabilities chosen by the caller. It returns what the file received, so tests can compare plain and tinted layouts of the same events.
func blockRun(t *testing.T, stream support) string {
	t.Helper()
	file, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	presentation := &Presentation{Theme: "light", stdout: file, stderr: file, stderrSupport: stream}
	presentation.activity.level = "tools"
	for _, exitCode := range []int{0, 2} {
		command := core.Command{Call: core.Call{ID: "01a10b2cd10e798dbf42e942d9bca4f6", Name: "bash"}, Count: 1, Text: "go  test\n./..."}
		presentation.ToolStarted(command)
		presentation.ToolFinished(core.Finished{Command: command, Result: core.Result{Status: core.ToolCompleted, ExitCode: exitCode, Output: "ok\nok\n", Bytes: 6, DurationMS: 1500}}, nil)
	}
	if err = presentation.Line(Metadata, "uio: 2 steps"); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(written)
}

// TestToolBlockPlain protects the redirected layout: only the "> " and "< " prefixes mark a call, with no padding lines and no color, so logs stay compact.
func TestToolBlockPlain(t *testing.T) {
	got := blockRun(t, support{})
	want := "> go test ./...\n< exit 0 (~6 tokens, 1.5 s)\n> go test ./...\n< exit 2 (~6 tokens, 1.5 s)\n2 steps\n"
	if got != want {
		t.Fatalf("%q", got)
	}
}

// TestToolBlockTintSharesPadding protects the terminal layout: an empty line sets the first block apart from the shell prompt, consecutive blocks share one tinted padding line, and a failed exit is shown in the error color.
func TestToolBlockTintSharesPadding(t *testing.T) {
	got := blockRun(t, support{supported: true, color: true, extended: true})
	padding := "\x1b[48;5;254m\x1b[K\x1b[0m\n"
	// Each block closes as soon as its result is shown, and the next block reuses that line, so two calls need three padding lines. The summary drops the uio prefix on a terminal.
	if strings.Count(got, padding) != 3 || !strings.HasPrefix(got, "\n"+padding) || strings.Contains(got, padding+"\n") || !strings.Contains(got, padding+"\x1b[38;5;240m2 steps") {
		t.Fatalf("%q", got)
	}
	if !strings.Contains(got, "\x1b[38;5;160m < exit 2") {
		t.Fatalf("failed exit not highlighted: %q", got)
	}
}

// TestResultSummary protects the line below a command: it estimates the tokens of the excerpt the model reads, not of the full output, adds those of images, and falls back to the byte total when only that was stored.
func TestResultSummary(t *testing.T) {
	image := core.Media{MediaType: "image/png", Width: 1000, Height: 1000}
	for _, testCase := range []struct {
		result core.Result
		want   string
	}{
		{core.Result{Status: core.ToolCompleted, Output: strings.Repeat("full ", 1000), ModelOutput: "a", Bytes: 5000, DurationMS: 1200}, "exit 0 (~1 token, 1.2 s)"},
		{core.Result{Status: core.ToolCompleted, Output: "head", Bytes: 3 << 20, DurationMS: 12}, "exit 0 (3.0 MiB, 0.0 s)"},
		{core.Result{Status: core.ToolCompleted, ModelOutput: "a", Bytes: 1, Media: []core.Media{image}}, "exit 0 (" + EstimatedTokens(1+image.EstimatedTokens()) + ", 0.0 s)"},
		{core.Result{Status: core.ToolCompleted, ExitCode: 137, Signal: "SIGKILL"}, "exit 137, SIGKILL (no output, 0.0 s)"},
		{core.Result{Status: core.ToolNotRun}, "not run (no output, 0.0 s)"},
	} {
		if got := resultSummary(testCase.result, nil); got != testCase.want {
			t.Errorf("got %q, want %q", got, testCase.want)
		}
	}
}

// TestTintedRowFillsEveryCell protects the padding arithmetic: every cell up to the terminal width is painted, wide characters count as two cells, and wrapped text is padded to the end of its last row.
func TestTintedRowFillsEveryCell(t *testing.T) {
	background := "\x1b[48;5;254m"
	for _, testCase := range []struct {
		text  string
		width int
		want  string
	}{
		{"", 6, background + "      \x1b[0m\n"},
		{"> ls", 8, background + " > ls   \x1b[0m\n"},
		{"> 界", 6, background + " > 界 \x1b[0m\n"},
		{"> abcdef", 4, background + " > abcdef   \x1b[0m\n"},
		{"> ls", 0, background + " > ls\x1b[K\x1b[0m\n"},
	} {
		if got := tintedRow(background, "", testCase.text, testCase.width); got != testCase.want {
			t.Errorf("%q at %d: %q", testCase.text, testCase.width, got)
		}
	}
}

// TestCommandListShowsResultsInFinishOrder protects the command list layout: one start line per command in list order, then each result in the order the commands finished, with the position that ties it to its start line.
func TestCommandListShowsResultsInFinishOrder(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	presentation := &Presentation{Theme: "plain", stdout: file, stderr: file}
	presentation.activity.level = "tools"
	call := core.Call{ID: "call", Name: "bash"}
	commands := call.CommandList([]string{"sleep 2; echo a", "false", "echo c"})
	for _, command := range commands {
		presentation.ToolStarted(command)
	}
	for _, position := range []int{2, 0, 1} {
		exitCode := 0
		if position == 1 {
			exitCode = 1
		}
		presentation.ToolFinished(core.Finished{Command: commands[position], Result: core.Result{Status: core.ToolCompleted, ExitCode: exitCode, DurationMS: 100}}, nil)
	}
	written, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	want := "> [1/3] sleep 2; echo a\n> [2/3] false\n> [3/3] echo c\n< [3/3] exit 0 (no output, 0.1 s)\n< [1/3] exit 0 (no output, 0.1 s)\n< [2/3] exit 1 (no output, 0.1 s)\n"
	if string(written) != want {
		t.Fatalf("%q", written)
	}
}
