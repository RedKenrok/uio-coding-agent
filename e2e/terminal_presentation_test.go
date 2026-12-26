package e2e

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

// TestTerminalPresentationDetailsPTY protects Plan 4 end to end on pseudo-terminals: default "terminal" theme without background bands, live block-by-block Markdown with column-0 code blocks, distinct inline code, visible heading markers, Ctrl+C preserving already-shown blocks, heredoc and apply_patch progress previews, concise settings set output, UIO_TRACE_TRANSPORT gating, and history $PAGER on a terminal.
func TestTerminalPresentationDetailsPTY(t *testing.T) {
	t.Run("live_markdown_theme_and_ctrl_c", func(t *testing.T) {
		fixture := setup(t)
		blockOneSent := make(chan struct{})
		releaseBlockTwo := make(chan struct{})
		var closeOnce sync.Once
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			flusher, _ := writer.(http.Flusher)
			writer.Header().Set("Content-Type", "text/event-stream")
			sendDelta := func(text string) {
				encoded, _ := json.Marshal(text)
				_, _ = writer.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":" + string(encoded) + "}}]}\n\n"))
				if flusher != nil {
					flusher.Flush()
				}
			}
			sendDelta("## Section One\n\nUse `apply_patch` and **bold**.\n\n```python\ndef demo():\n    return 1\n```\n\n")
			closeOnce.Do(func() { close(blockOneSent) })
			select {
			case <-releaseBlockTwo:
			case <-request.Context().Done():
				return
			}
			sendDelta("Second paragraph after pause.")
			_, _ = writer.Write([]byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":20}}\n\ndata: [DONE]\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
		}))
		defer server.Close()

		writeModelContextConfig(t, fixture, fmtConfigChat(server.URL))
		command := fixture.real("--tools=off", "explain")
		command.Env = append(command.Env, "TERM=xterm-256color", "NO_COLOR=")
		master, err := pty.StartWithSize(command, &pty.Winsize{Cols: 80, Rows: 24})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = master.Close() }()

		var buffer bytes.Buffer
		var bufferMutex sync.Mutex
		doneRead := make(chan struct{})
		go func() {
			defer close(doneRead)
			chunk := make([]byte, 4096)
			for {
				n, readErr := master.Read(chunk)
				if n > 0 {
					bufferMutex.Lock()
					buffer.Write(chunk[:n])
					bufferMutex.Unlock()
				}
				if readErr != nil {
					return
				}
			}
		}()

		<-blockOneSent
		// Block one must appear on the terminal BEFORE block two is released.
		waitUntil(t, func() bool {
			bufferMutex.Lock()
			defer bufferMutex.Unlock()
			text := buffer.String()
			return strings.Contains(text, "## Section One") && strings.Contains(text, "def demo():")
		})
		close(releaseBlockTwo)
		if err := command.Wait(); err != nil {
			t.Fatal(err)
		}
		_ = master.Close()
		<-doneRead
		got := strings.ReplaceAll(buffer.String(), "\r\n", "\n")
		if strings.Contains(got, "\x1b[48;") || strings.Contains(got, "\x1b[38;5;") {
			t.Fatalf("default terminal theme must not emit background bands or 256-color codes:\n%q", got)
		}
		for _, want := range []string{"\x1b[1;34m## Section One\x1b[0m", "\x1b[36mapply_patch\x1b[0m", "\x1b[1mbold\x1b[0m", "\ndef demo():\n    return 1\n", "Second paragraph after pause."} {
			if !strings.Contains(got, want) {
				t.Fatalf("PTY output missing %q:\n%q", want, got)
			}
		}

		// Ctrl+C mid-answer keeps already-streamed blocks visible.
		interruptSent := make(chan struct{})
		var once sync.Once
		slowServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			flusher, _ := writer.(http.Flusher)
			writer.Header().Set("Content-Type", "text/event-stream")
			encoded, _ := json.Marshal("# Kept Heading\n\nKept paragraph.\n\nUnfinished ")
			_, _ = writer.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":" + string(encoded) + "}}]}\n\n"))
			if flusher != nil {
				flusher.Flush()
			}
			once.Do(func() { close(interruptSent) })
			<-request.Context().Done()
		}))
		defer slowServer.Close()

		writeModelContextConfig(t, fixture, fmtConfigChat(slowServer.URL))
		intCmd := fixture.real("--tools=off", "interrupt me")
		intCmd.Env = append(intCmd.Env, "TERM=xterm-256color", "NO_COLOR=")
		intMaster, err := pty.StartWithSize(intCmd, &pty.Winsize{Cols: 80, Rows: 24})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = intMaster.Close() }()
		var intBuf bytes.Buffer
		var intMu sync.Mutex
		intDone := make(chan struct{})
		go func() {
			defer close(intDone)
			chunk := make([]byte, 4096)
			for {
				n, readErr := intMaster.Read(chunk)
				if n > 0 {
					intMu.Lock()
					intBuf.Write(chunk[:n])
					intMu.Unlock()
				}
				if readErr != nil {
					return
				}
			}
		}()
		<-interruptSent
		waitUntil(t, func() bool {
			intMu.Lock()
			defer intMu.Unlock()
			return strings.Contains(intBuf.String(), "Kept paragraph.")
		})
		_ = intCmd.Process.Signal(syscall.SIGINT)
		_ = intCmd.Wait()
		_ = intMaster.Close()
		<-intDone
		kept := intBuf.String()
		if !strings.Contains(kept, "# Kept Heading") || !strings.Contains(kept, "Kept paragraph.") {
			t.Fatalf("expected streamed blocks to stay after Ctrl+C, got:\n%q", kept)
		}
	})

	t.Run("heredoc_and_apply_patch_progress_and_transport_trace", func(t *testing.T) {
		fixture := setup(t)
		writeFixtureFile(t, filepath.Join(fixture.workingDirectory, "sample.txt"), "old\n")
		step := 0
		var mu sync.Mutex
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			mu.Lock()
			step++
			current := step
			mu.Unlock()
			writer.Header().Set("Content-Type", "text/event-stream")
			if current == 1 {
				args, _ := json.Marshal(map[string]any{
					"commands": []string{
						"cat <<'EOF' > note.txt\nline one\nline two\nEOF",
						"apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: sample.txt\n@@\n-old\n+new\n*** End Patch\nEOF",
					},
					"timeout_seconds": nil,
					"verbatim":        nil,
				})
				encodedArgs, _ := json.Marshal(string(args))
				_, _ = writer.Write([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"bash\",\"arguments\":" + string(encodedArgs) + "}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":10}}\n\ndata: [DONE]\n\n"))
				return
			}
			_, _ = writer.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"))
		}))
		defer server.Close()

		writeModelContextConfig(t, fixture, fmtConfigChat(server.URL))
		// Default -v hides raw transport trace.
		_, stderr := fixture.runReal(0, "-v", "--trust", "run heredoc and patch")
		if !strings.Contains(stderr, "cat <<'EOF' > note.txt (heredoc, 2 lines)") {
			t.Fatalf("expected heredoc summary in stderr:\n%s", stderr)
		}
		if !strings.Contains(stderr, "apply_patch sample.txt") {
			t.Fatalf("expected apply_patch file summary in stderr:\n%s", stderr)
		}
		if strings.Contains(stderr, "transport trace:") {
			t.Fatalf("-v without UIO_TRACE_TRANSPORT should hide raw transport trace:\n%s", stderr)
		}

		// UIO_TRACE_TRANSPORT=1 with -v shows raw transport trace.
		cmd := fixture.real("-v", "--tools=off", "trace please")
		cmd.Env = append(cmd.Env, "UIO_TRACE_TRANSPORT=1")
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			t.Fatalf("trace run failed: %v %s", err, errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "transport trace:") {
			t.Fatalf("expected transport trace with UIO_TRACE_TRANSPORT=1:\n%s", errBuf.String())
		}
	})

	t.Run("settings_set_concise_and_history_pager", func(t *testing.T) {
		fixture := setup(t)
		setOut, _ := fixture.runReal(0, "settings", "set", "output.theme", "dark", "effort", "high")
		if strings.Contains(setOut, "default:") || strings.Contains(setOut, "example:") || strings.Contains(setOut, "choices:") {
			t.Fatalf("settings set printed full help instead of one line per key:\n%s", setOut)
		}
		lines := strings.Split(strings.TrimSpace(setOut), "\n")
		if len(lines) != 2 || !strings.HasPrefix(lines[0], "effort = high") || !strings.HasPrefix(lines[1], "output.theme = dark") {
			t.Fatalf("expected two concise lines from settings set, got:\n%s", setOut)
		}
		getOut, _ := fixture.runReal(0, "settings", "get", "output.theme")
		if !strings.Contains(getOut, "default:") || !strings.Contains(getOut, "choices:") {
			t.Fatalf("settings get should still show help:\n%s", getOut)
		}

		// Create one history turn and verify history pipes through $PAGER on a PTY.
		fixture.run(0, "--tools=off", "hello pager history")
		cmd := fixture.command("history")
		cmd.Env = append(cmd.Env, "TERM=xterm-256color", `PAGER=sed 's/^/PAGED> /'`)
		master, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 80, Rows: 24})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = master.Close() }()
		var paged bytes.Buffer
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			_, _ = io.Copy(&paged, master)
		}()
		waitDone := make(chan error, 1)
		go func() { waitDone <- cmd.Wait() }()
		select {
		case err := <-waitDone:
			if err != nil {
				t.Fatalf("history on PTY failed: %v", err)
			}
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatal("history on PTY timed out")
		}
		_ = master.Close()
		<-readDone
		if !strings.Contains(paged.String(), "PAGED> ") || !strings.Contains(paged.String(), "hello pager history") {
			t.Fatalf("expected history output piped through PAGER on PTY, got:\n%q", paged.String())
		}

		// Redirected history ignores $PAGER.
		pipeCmd := fixture.command("history")
		pipeCmd.Env = append(pipeCmd.Env, `PAGER=sed 's/^/PAGED> /'`)
		pipeOut, err := pipeCmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(pipeOut), "PAGED> ") {
			t.Fatalf("redirected history must not use PAGER:\n%s", string(pipeOut))
		}
	})
}
