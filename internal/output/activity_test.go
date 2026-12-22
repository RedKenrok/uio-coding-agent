package output

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"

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
			if strings.Count(result.String(), "\x1b[2K") >= 5 || readError != nil {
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
	if !strings.HasSuffix(text, "\x1b[2K") {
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
	status := strings.Index(got, "running go test ./...")
	if block < 0 || status < block || !strings.Contains(got, "waiting for the model") || !strings.Contains(got, "< exit 0") {
		t.Fatal(got)
	}
	if !strings.HasSuffix(got, "\r\x1b[2KEND_SAMPLE") {
		t.Fatal("status line left behind", got)
	}
}

// TestActivityDescription protects the status line text for each state: idle, waiting on the model with a command running, one command, and several commands where the oldest is named.
func TestActivityDescription(t *testing.T) {
	now := time.Now()
	progress := &activity{since: now.Add(-1500 * time.Millisecond)}
	if got := progress.describe(now); got != "| 1.5 s working" {
		t.Fatal(got)
	}
	progress.phase = phaseWaiting
	progress.running = []runningCommand{{text: "sleep 5", started: now.Add(-3 * time.Second)}}
	if got := progress.describe(now); got != "| 1.5 s waiting for the model · 1 command running" {
		t.Fatal(got)
	}
	progress.phase = ""
	progress.frame, progress.unicode = 1, true
	if got := progress.describe(now); got != "⠙ 3.0 s running sleep 5" {
		t.Fatal(got)
	}
	progress.running = append(progress.running, runningCommand{text: "make", started: now})
	if got := progress.describe(now); got != "⠙ 3.0 s running 2 commands: sleep 5" {
		t.Fatal(got)
	}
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
	if !strings.HasSuffix(got, "\r\x1b[2KpartialEND_SAMPLE") {
		t.Fatal(got)
	}
}
