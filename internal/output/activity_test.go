package output

import (
	"io"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/creack/pty"
)

// TestActivityCompactTerminal protects the live status line on a shared terminal: it is redrawn in place, a warning interrupts it cleanly, escape sequences in a command never reach the terminal, and no status text is left behind after clearing.
func TestActivityCompactTerminal(t *testing.T) {
	t.Setenv("TERM", "xterm")
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = master.Close(); _ = slave.Close() }()
	if err = pty.Setsize(master, &pty.Winsize{Cols: 24, Rows: 30}); err != nil {
		t.Fatal(err)
	}
	presentation := NewPresentation("plain", slave, slave, true)
	presentation.StartActivity("compact", true)
	if !presentation.activity.replace {
		t.Fatal("replacement disabled")
	}
	done := make(chan []byte, 1)
	go func() {
		var result strings.Builder
		buffer := make([]byte, 4096)
		for {
			count, readError := master.Read(buffer)
			result.Write(buffer[:count])
			if strings.Count(result.String(), "\x1b[2K") >= 5 && strings.HasSuffix(result.String(), eraseStatus) || readError != nil {
				done <- []byte(result.String())
				return
			}
		}
	}()
	presentation.Waiting()
	presentation.ToolStarted(core.Command{Call: core.Call{ID: "3", Name: "bash"}, Count: 1, Text: "echo 界界界界界界界界界界界界\x1b[31m"})
	_ = presentation.Line(Warning, "important warning")
	presentation.ClearActivity()
	var received []byte
	select {
	case received = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("terminal read timed out")
	}
	text := string(received)
	if strings.Count(text, "\x1b[2K") < 4 || !strings.Contains(text, "important warning") || strings.Contains(text, "31m") {
		t.Fatal(text)
	}
	if !strings.HasSuffix(text, eraseStatus) {
		t.Fatal("residual activity", text)
	}
}

// TestCompactFallbackAndSecretPreview protects two promises: a redirected stream gets no status line at all, and a command preview never shows credentials, escape sequences or line breaks.
func TestCompactFallbackAndSecretPreview(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	presentation := NewPresentation("plain", writer, writer, true)
	presentation.StartActivity("compact", true)
	presentation.Waiting()
	presentation.ToolStarted(core.Command{Call: core.Call{Name: "bash"}, Count: 1})
	presentation.ClearActivity()
	_ = writer.Close()
	received, _ := io.ReadAll(reader)
	if len(received) != 0 {
		t.Fatal(string(received))
	}
	text := Preview("TOKEN=foo curl https://user:pass@example.test/v1?key=thing\n echo done\x1b[31m")
	for _, secret := range []string{"foo", "user:pass", "thing", "31m", "\n"} {
		if strings.Contains(text, secret) {
			t.Fatal(text)
		}
	}
	if bounded("a界b", 3) != "a界" {
		t.Fatal("wide rune width")
	}
}

// TestCustomCredentialEnvironmentIsRedacted protects redaction of variables the user names in settings: their values are hidden in shown commands even though no built-in pattern matches them.
func TestCustomCredentialEnvironmentIsRedacted(t *testing.T) {
	t.Setenv("CUSTOM_CREDENTIAL", "custom-private-value")
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	presentation := NewPresentation("plain", writer, writer, false)
	presentation.StartActivity("tools", false, "CUSTOM_CREDENTIAL")
	presentation.ToolStarted(core.Command{Call: core.Call{ID: "3", Name: "bash"}, Count: 1, Text: "echo custom-private-value"})
	_ = writer.Close()
	received, _ := io.ReadAll(reader)
	if strings.Contains(string(received), "custom-private-value") || !strings.Contains(string(received), "[redacted]") {
		t.Fatal(string(received))
	}
}

// TestToolsLevelShowsLiveStatusLine protects the tools verbosity on a shared terminal: tool blocks and the status line both appear, the status line follows the block, and none is left behind after the run closes.
func TestToolsLevelShowsLiveStatusLine(t *testing.T) {
	t.Setenv("TERM", "xterm")
	master, slave := terminalPair(t)
	presentation := NewPresentation("plain", slave, slave, true)
	presentation.StartActivity("tools", true)
	if !presentation.LiveActivity() {
		t.Fatal("tools level on a shared terminal has no live status line")
	}
	command := core.Command{Call: core.Call{ID: "1", Name: "bash"}, Count: 1, Text: "go test ./..."}
	got := terminalRead(t, master, func() {
		presentation.Waiting()
		presentation.ModelFinished()
		presentation.ToolStarted(command)
		presentation.ToolFinished(core.Finished{Command: command, Result: core.Result{Output: "ok\n", DurationMS: 5}}, nil)
		presentation.CloseActivity()
		_, _ = slave.WriteString("END_SAMPLE")
	})
	block := strings.Index(got, "> go test ./...")
	status := strings.LastIndex(got, eraseLine+"\n")
	if block < 0 || status < block || !strings.Contains(got, "< exit 0") {
		t.Fatal(got)
	}
	if !strings.HasSuffix(got, eraseStatus+"END_SAMPLE") {
		t.Fatal("status line left behind", got)
	}
}

// TestActivityDescription protects the status line text: the time of the whole run and a spinner, followed only by work that no other line shows, which is a compaction or the command of a subagent.
func TestActivityDescription(t *testing.T) {
	now := time.Now()
	progress := &activity{started: now.Add(-1500 * time.Millisecond)}
	if got := progress.describe(now, 80); got != "1.5s ." {
		t.Fatal(got)
	}
	progress.compacting = true
	if got := progress.describe(now, 80); got != "1.5s compacting the history ." {
		t.Fatal(got)
	}
	progress.compacting = false
	progress.running = []runningCommand{{call: "1", text: "sleep 5"}, {call: "2", text: "uio --name helper task"}}
	progress.frame = spinnerTicks
	if got := progress.describe(now, 80); got != "1.5s .." {
		t.Fatal(got)
	}
	progress.subagents = []SubagentCommand{{Name: "helper", ParentCallID: "2", CallName: "bash", Command: "make"}}
	if got := progress.describe(now, 80); got != "1.5s helper: make .." {
		t.Fatal(got)
	}
	// A narrow terminal cuts the command, not the spinner.
	if got := progress.describe(now, 16); got != "1.5s helper: .." {
		t.Fatal(got)
	}
	// A frame stays for several ticks, and the first one follows the last.
	progress.subagents = nil
	for frame, want := range map[int]string{spinnerTicks - 1: "1.5s .", 2 * spinnerTicks: "1.5s ...", 3 * spinnerTicks: "1.5s ."} {
		progress.frame = frame
		if got := progress.describe(now, 80); got != want {
			t.Fatal(frame, got)
		}
	}
}

// screenRows replays terminal output on an endless screen and returns its rows without trailing empty ones. It knows only the controls the renderer emits: carriage return, newline, erase line, cursor up and colors.
func screenRows(t *testing.T, output string) []string {
	t.Helper()
	rows, row, column := [][]rune{nil}, 0, 0
	for len(output) > 0 {
		if strings.HasPrefix(output, "\x1b[") {
			end := strings.IndexAny(output, "mKA")
			switch sequence := output[2 : end+1]; {
			case sequence == "2K":
				rows[row] = nil
			case sequence == "1A":
				row = max(0, row-1)
			case !strings.HasSuffix(sequence, "m"):
				t.Fatalf("unexpected control %q", sequence)
			}
			output = output[end+1:]
			continue
		}
		character, size := utf8.DecodeRuneInString(output)
		output = output[size:]
		switch character {
		case '\r':
			column = 0
		case '\n':
			// The terminal writes a newline as carriage return and line feed, which terminalRead shortens.
			column = 0
			if row++; row == len(rows) {
				rows = append(rows, nil)
			}
		default:
			for len(rows[row]) <= column {
				rows[row] = append(rows[row], ' ')
			}
			rows[row][column] = character
			column++
		}
	}
	var lines []string
	for _, line := range rows {
		lines = append(lines, string(line))
	}
	return strings.Split(strings.TrimRight(strings.Join(lines, "\n"), "\n"), "\n")
}

// TestStatusLineKeepsItsPlace protects the layout of a run on a terminal. An empty row always sets the status line apart from the output above it, the result of a command lands directly below its call, and redraws leave no extra rows behind.
func TestStatusLineKeepsItsPlace(t *testing.T) {
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "")
	t.Setenv("LC_ALL", "C")
	master, slave := terminalPair(t)
	presentation := NewPresentation("terminal", slave, slave, true)
	presentation.StartActivity("tools", true)
	command := core.Command{Call: core.Call{ID: "1", Name: "bash"}, Count: 1, Text: "sleep 60"}
	elapsed := regexp.MustCompile(`[0-9]+\.[0-9]s \.{1,3}`)
	var output string
	check := func(name string, step func(), want ...string) {
		t.Helper()
		output += strings.TrimSuffix(terminalRead(t, master, func() {
			step()
			_, _ = slave.WriteString("END_SAMPLE")
		}), "END_SAMPLE")
		got := elapsed.ReplaceAllString(strings.Join(screenRows(t, output), "\n"), "TIME")
		if got != strings.Join(want, "\n") {
			t.Fatalf("%s:\n%s", name, got)
		}
	}
	check("waiting", func() { presentation.Waiting(); presentation.TickActivity() }, "", "TIME")
	check("commentary", func() {
		presentation.ModelFinished()
		_ = presentation.Answer("Starting a pause.\n")
		presentation.showActivity()
	}, "", "Starting a pause.", "", "TIME")
	check("running", func() { presentation.ToolStarted(command); presentation.TickActivity() }, "", "Starting a pause.", "", "> sleep 60", "", "TIME")
	check("finished", func() {
		presentation.ToolFinished(core.Finished{Command: command, Result: core.Result{Status: core.ToolCompleted, DurationMS: 60100}}, nil)
		presentation.Waiting()
	}, "", "Starting a pause.", "", "> sleep 60", "< exit 0 (no output, 60.1s)", "", "TIME")
	check("done", func() {
		presentation.CloseActivity()
		_ = presentation.Answer("Done!\n")
		_ = presentation.Summary("tools", 2, 67900*time.Millisecond, summaryFinished, Footer{Model: "chatgpt/gpt-6.3-astra", Effort: "medium", Usage: core.Usage{Input: 1400, Output: 66}}, "completed")
	}, "", "Starting a pause.", "", "> sleep 60", "< exit 0 (no output, 60.1s)", "", "Done!", "", "67.9s 18:42 chatgpt/astra-6.3/medium turns 2 in 1.4k out 66")
}

// TestActivityTickAndStreamingKeepLineHidden protects streamed model text: while it streams, neither a tick nor a phase change may redraw the status line, because the text can end mid-line and the redraw would erase it.
func TestActivityTickAndStreamingKeepLineHidden(t *testing.T) {
	t.Setenv("TERM", "xterm")
	master, slave := terminalPair(t)
	presentation := NewPresentation("plain", slave, slave, true)
	presentation.StartActivity("tools", true)
	got := terminalRead(t, master, func() {
		presentation.Waiting()
		presentation.StreamingText()
		presentation.TickActivity()
		presentation.Responding()
		_, _ = slave.WriteString("partial")
		presentation.ModelFinished()
		presentation.TickActivity()
		_, _ = slave.WriteString("END_SAMPLE")
	})
	if !strings.HasSuffix(got, eraseStatus+"partialEND_SAMPLE") {
		t.Fatal(got)
	}
}
