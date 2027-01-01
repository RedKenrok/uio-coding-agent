package e2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// themed saves the theme in the user settings before command runs, the way a user chooses it, since appearance is a setting and not a prompt flag.
func themed(fixture *testFixture, command *exec.Cmd, theme string) *exec.Cmd {
	fixture.t.Helper()
	fixture.runReal(0, "settings", "set", "output.theme", theme)
	return command
}

// verbosity is the prompt flag that selects a verbosity level; the default level needs none.
func verbosity(level string) []string {
	switch level {
	case "quiet":
		return []string{"-q"}
	case "verbose":
		return []string{"-v"}
	}
	return nil
}

// runTerminal runs the command on a pseudo terminal with the default environment and returns the screen text.
func runTerminal(t *testing.T, command *exec.Cmd, code int) string {
	t.Helper()
	return runTerminalEnvironment(t, command, code)
}

// runTerminalEnvironment runs the command on a pseudo terminal with extra environment variables and returns the screen text. It fails the test on an unexpected exit code or when the terminal does not close.
func runTerminalEnvironment(t *testing.T, command *exec.Cmd, code int, extra ...string) string {
	t.Helper()
	command.Env = append(command.Env, "TERM=xterm-256color", "NO_COLOR=")
	command.Env = append(command.Env, extra...)
	terminal, err := pty.StartWithSize(command, &pty.Winsize{Cols: 100, Rows: 30})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = terminal.Close() }()
	done := make(chan []byte, 1)
	go func() { content, _ := io.ReadAll(terminal); done <- content }()
	err = command.Wait()
	got := 0
	if err != nil {
		if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
			got = exit.ExitCode()
		} else {
			t.Fatal(err)
		}
	}
	if got != code {
		t.Fatalf("exit %d want %d", got, code)
	}
	select {
	case content := <-done:
		return strings.ReplaceAll(string(content), "\r\n", "\n")
	case <-time.After(5 * time.Second):
		t.Fatal("terminal did not close")
		return ""
	}
}

// TestThemeVerbosityCompletedMarkdown protects terminal output for every theme and verbosity level: the completed answer is rendered as Markdown, and the footer reports the recorded token usage.
func TestThemeVerbosityCompletedMarkdown(t *testing.T) {
	for _, theme := range []string{"terminal", "light", "dark", "plain"} {
		for _, level := range []string{"quiet", "tools", "verbose"} {
			t.Run(theme+"/"+level, func(t *testing.T) {
				fixture := setup(t)
				fakeProvider := newRecorder(t, "printf ok")
				fakeProvider.commentary = "## Commentary"
				fakeProvider.answer = "# Answer\n\n- **Done**\n"
				fakeProvider.configure(fixture, "")
				text := runTerminalEnvironment(t, themed(fixture, fixture.real(append(append([]string{"--trust"}, verbosity(level)...), "check")...), theme), 0, "LC_ALL=en_US.UTF-8")
				if strings.Count(text, "Answer") != 1 || strings.Count(text, "Done") != 1 {
					t.Fatal(text)
				}
				if !strings.Contains(text, "# Answer") || strings.Contains(text, "**Done**") != (theme == "plain") {
					t.Fatal(text)
				}
				if strings.Contains(text, "Commentary") != (level == "tools" || level == "verbose") {
					t.Fatal(text)
				}
				// Two recorded requests of 100 input tokens, 60 of them cached, and 10 output tokens each, on an unpriced model.
				summary := textutil.Clean(text)
				if strings.Contains(summary, " ↑80 ↓20 ↻120/60.0% ○0.0%/272k\n") != (level == "tools") {
					t.Fatal(text)
				}
				if strings.Contains(summary, "\nTurns: 2\nInput tokens: 80\nOutput tokens: 20\nCached tokens: 120\n") != (level == "verbose") || strings.Contains(summary, "Cache hit rate: 60.0%\nCache write tokens: unknown\nBilled tokens: 100\nEstimated cost: unknown\nContext: 0.0% of 272k") != (level == "verbose") {
					t.Fatal(text)
				}
				if level == "quiet" && (strings.Contains(text, "call:") || strings.Contains(text, "↹") || strings.Contains(text, "duration")) {
					t.Fatal(text)
				}
				if level == "verbose" && (!strings.Contains(text, "connection setup") || !strings.Contains(text, "exit 0")) {
					t.Fatal(text)
				}
				if theme == "plain" && strings.Contains(text, "\x1b[38;") {
					t.Fatal(text)
				}
				history, _ := fixture.runReal(0, "history", "--events")
				if !strings.Contains(history, "## Commentary") || !strings.Contains(history, "# Answer") || strings.Contains(history, "\u001b") {
					t.Fatal(history)
				}
			})
		}
	}
}

// The footer has no "uio: " prefix, also on redirected stderr, and falls back to words when the locale cannot show its icons. fake/echo reports zero tokens and no cache counters.
func TestFooterRedirectedAndASCII(t *testing.T) {
	for _, testCase := range []struct{ locale, level, want string }{
		{"en_US.UTF-8", "tools", "Ts HH:MM fake/echo ↹1 ↑0 ↓0 ○0.0%/272k\n"},
		{"C", "tools", "Ts HH:MM fake/echo turns 1 in 0 out 0 ctx 0.0%/272k\n"},
		{"en_US.UTF-8", "verbose", "Time: Ts\nFinished: DATE HH:MM\nModel: fake/echo\nEffort: provider default\nTurns: 1\nInput tokens: 0\nOutput tokens: 0\nCached tokens: unknown\nCache hit rate: unknown\nCache write tokens: unknown\nBilled tokens: 0\nEstimated cost: unknown\nContext: 0.0% of 272k\n"},
		{"en_US.UTF-8", "quiet", ""},
	} {
		t.Run(testCase.locale+"/"+testCase.level, func(t *testing.T) {
			fixture := setup(t)
			command := fixture.command(append(append([]string{"--tools=off"}, verbosity(testCase.level)...), "hello")...)
			// Half an hour beside every whole-hour zone, so a time in another zone than that of the device cannot pass.
			command.Env = append(command.Env, "LC_ALL="+testCase.locale, "TZ=Asia/Kolkata")
			zone, err := time.LoadLocation("Asia/Kolkata")
			if err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			command.Stderr = &stderr
			before := time.Now().Truncate(time.Minute)
			if err := command.Run(); err != nil {
				t.Fatal(err, stderr.String())
			}
			got := stderr.String()
			if _, rest, found := strings.Cut(got, "Finished: "); found {
				line, _, _ := strings.Cut(rest, "\n")
				if finished, err := time.ParseInLocation("2006-01-02 15:04", line, zone); err != nil || finished.Before(before) || finished.After(time.Now()) {
					t.Fatal("the end time is not the local time at which the run ended:", line, err)
				}
			}
			// The footer is the first line that starts with the elapsed time, which varies with machine load, so only its format is checked.
			elapsed := regexp.MustCompile(`(?m)^(Time: )?(?:[0-9]+m )?[0-9]+s`)
			if start := elapsed.FindStringIndex(got); start != nil {
				got = elapsed.ReplaceAllString(got[start[0]:], "${1}Ts")
				got = regexp.MustCompile(`[0-9]{4}-[0-9]{2}-[0-9]{2} [0-9]{2}:[0-9]{2}`).ReplaceAllString(got, "DATE HH:MM")
				got = regexp.MustCompile(`^Ts [0-9]{2}:[0-9]{2} `).ReplaceAllString(got, "Ts HH:MM ")
			} else {
				got = ""
			}
			if got != testCase.want {
				t.Fatalf("%q", stderr.String())
			}
		})
	}
}

// TestThemeSettingsLayersAndPinnedSelection protects the output.theme setting. Values come from layers (flags, environment, project, user), invalid values are refused, offline settings commands create no storage, and a conversation keeps the theme it started with.
func TestThemeSettingsLayersAndPinnedSelection(t *testing.T) {
	fixture := setup(t)
	check := func(value, origin string, arguments ...string) {
		t.Helper()
		output, _ := fixture.runReal(0, append([]string{"settings", "get", "output.theme", "--json"}, arguments...)...)
		result := settingResult(t, output)
		if len(result.Settings) != 1 || result.Settings[0].Value != value || result.Settings[0].Source.Kind != origin {
			t.Fatal(output)
		}
	}
	check("terminal", "builtin")
	fixture.runReal(0, "settings", "set", "output.theme", "dark")
	check("dark", "user_config")
	projectConfig(t, fixture.workingDirectory, "[output]\ntheme = 'light'\n")
	check("light", "project_config")
	for _, value := range []string{"''", "'auto'"} {
		fixture.runReal(2, "settings", "set", "output.theme", value)
		fixture.runReal(2, "settings", "set", "--scope", "project", "output.theme", value)
	}
	fixture.runReal(0, "settings", "unset", "--scope", "project", "output.theme")
	check("dark", "user_config")
	fixture.runReal(0, "settings", "unset", "output.theme")
	check("terminal", "builtin")
	if _, err := os.Stat(fixture.dataDirectory); !os.IsNotExist(err) {
		t.Fatal("offline settings created storage", err)
	}
	fakeProvider := newRecorder(t, "")
	fakeProvider.configure(fixture, "")
	pinned := projectConfig(t, fixture.workingDirectory, "[output]\ntheme = 'dark'\n")
	fixture.runReal(0, "--trust", "--tools=off", "hello")
	id := fixture.status().ID
	elsewhere := filepath.Join(filepath.Dir(fixture.workingDirectory), "elsewhere")
	if err := os.Mkdir(elsewhere, 0700); err != nil {
		t.Fatal(err)
	}
	projectConfig(t, elsewhere, "[output]\ntheme = 'plain'\n")
	command := fixture.real("settings", "get", "output.theme", "--conversation", id, "--json")
	command.Dir = elsewhere
	content, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	result := settingResult(t, string(content))
	if result.Project.Path != pinned || result.Settings[0].Value != "dark" {
		t.Fatal(string(content))
	}
}

// TestMarkdownDeltaBoundariesAndJSON streams one Markdown answer split into pieces of several sizes, with and without an empty output item. On a terminal the answer is rendered once without raw Markdown markers, and the JSON response equals the original text without escape sequences.
func TestMarkdownDeltaBoundariesAndJSON(t *testing.T) {
	answer := "# Unicode 界\n\n- **Item**\n\n```go\n  code\n```\n\n| A | B |\n| - | - |\n| x | y |\n"
	for _, split := range []int{0, 1, 7, 31} {
		for _, empty := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/%t", split, empty), func(t *testing.T) {
				fixture := setup(t)
				fakeProvider := newRecorder(t, "")
				fakeProvider.answer = answer
				fakeProvider.emptyOutput = empty
				if split > 0 {
					runes := []rune(answer)
					for len(runes) > 0 {
						count := min(split, len(runes))
						fakeProvider.deltas = append(fakeProvider.deltas, string(runes[:count]))
						runes = runes[count:]
					}
				}
				fakeProvider.configure(fixture, "")
				got := runTerminal(t, themed(fixture, fixture.real("--tools=off", "hello"), "dark"), 0)
				if strings.Count(got, "Unicode 界") != 1 || !strings.Contains(got, "# Unicode 界") || strings.Contains(got, "```go") || !strings.Contains(got, "\n  code\n") {
					t.Fatal(got)
				}
				output, stderr := fixture.runReal(0, "--tools=off", "--json", "hello")
				var envelope map[string]any
				if err := json.Unmarshal([]byte(output), &envelope); err != nil {
					t.Fatal(err)
				}
				if envelope["response"] != answer || strings.Contains(stderr, "\x1b") {
					t.Fatal(output, stderr)
				}
			})
		}
	}
}

// TestStyledInterruptedTurnIsNotAnAnswer protects the display of an interrupted turn: an unclosed Markdown block (such as an open code fence) is buffered and not rendered prematurely as a finished answer.
func TestStyledInterruptedTurnIsNotAnAnswer(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		fixture := setup(t)
		fakeProvider := newRecorder(t, "")
		fakeProvider.configure(fixture, "")
		fakeProvider.mutex.Lock()
		fakeProvider.deltas = []string{"```go\nIncomplete answer\n"}
		fakeProvider.deltaSent = make(chan struct{})
		fakeProvider.complete = make(chan struct{})
		fakeProvider.mutex.Unlock()
		command := themed(fixture, fixture.real("--tools=off", "check"), "dark")
		command.Env = append(command.Env, "TERM=xterm-256color", "NO_COLOR=")
		terminal, err := pty.StartWithSize(command, &pty.Winsize{Cols: 100, Rows: 30})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = terminal.Close() }()
		done := make(chan []byte, 1)
		go func() { content, _ := io.ReadAll(terminal); done <- content }()
		select {
		case <-fakeProvider.deltaSent:
		case <-time.After(5 * time.Second):
			t.Fatal("provider did not start")
		}
		if interrupt {
			if err := command.Process.Signal(syscall.SIGINT); err != nil {
				t.Fatal(err)
			}
		} else {
			close(fakeProvider.complete)
		}
		err = command.Wait()
		if interrupt && err == nil || !interrupt && err != nil {
			t.Fatal(err)
		}
		var got string
		select {
		case content := <-done:
			got = string(content)
		case <-time.After(5 * time.Second):
			t.Fatal("terminal did not close")
		}
		if strings.Contains(got, "Incomplete answer") || strings.Contains(got, "```") {
			t.Fatal("partial Markdown was rendered", got)
		}
		if strings.Contains(got, "final <>&") == interrupt {
			t.Fatal(got)
		}
		if interrupt && !strings.Contains(got, "cancelled") {
			t.Fatal(got)
		}
	}
}

// commandDuration matches the duration in the heading of a stored tool result, such as "(exit 0, 0.1s)".
var commandDuration = regexp.MustCompile(`(\(exit -?\d+), [\d.]+s\)`)

// TestThemeDoesNotChangeRequestsOrSavedText protects replay: the theme changes only presentation. Provider requests, saved text and assistant replay bytes stay identical across themes, and continuing a conversation adds no context notice.
func TestThemeDoesNotChangeRequestsOrSavedText(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "printf same")
	fakeProvider.commentary = "## Commentary"
	fakeProvider.configure(fixture, "")
	var requests [][]byte
	var texts []string
	var replays []string
	var originalReplay []string
	var originalRequest []byte
	var id string
	for _, theme := range []string{"plain", "light", "dark"} {
		fixture.runReal(0, "settings", "set", "output.theme", theme)
		output, stderr := fixture.runReal(0, "--new", "--json", "--trust", "check")
		var envelope struct {
			Response     string `json:"response"`
			Conversation string `json:"conversation_id"`
		}
		if err := json.Unmarshal([]byte(output), &envelope); err != nil {
			t.Fatal(err)
		}
		id = envelope.Conversation
		if envelope.Response != "final <>&" || strings.Contains(output+stderr, "\x1b") {
			t.Fatal(output, stderr)
		}
		history, _ := fixture.runReal(0, "history", "-c", id, "--json")
		var events []core.Event
		if err := member(history, "events", &events); err != nil {
			t.Fatal(err)
		}
		var storedText []string
		for _, event := range events {
			if event.Kind == core.EventAssistantTurn || event.Kind == core.EventToolResult {
				var payload map[string]any
				if err := json.Unmarshal(event.Payload, &payload); err != nil {
					t.Fatal(err)
				}
				if result, ok := payload["result"].(map[string]any); ok {
					if output, ok := result["output"].(string); ok {
						// The duration in the result's heading depends on how fast the command ran, not on the theme.
						storedText = append(storedText, commandDuration.ReplaceAllString(output, "$1)"))
					}
				}
				if text, ok := payload["text"].(string); ok {
					storedText = append(storedText, text)
				}
			}
		}
		texts = append(texts, strings.Join(storedText, "\x00"))
		rows, err := fixture.database().Query(`SELECT s.role,CASE s.replay_json WHEN '' THEN json_extract(e.payload_json,'$.replay') ELSE s.replay_json END FROM request_segments s JOIN projection_epochs p ON p.id=s.epoch_id LEFT JOIN events e ON e.id=s.source_event_id WHERE p.conversation_id=? AND s.role IN ('assistant','tool_results') ORDER BY p.id,s.ordinal`, id)
		if err != nil {
			t.Fatal(err)
		}
		var segments []string
		originalReplay = nil
		for rows.Next() {
			var role, segment string
			if err := rows.Scan(&role, &segment); err != nil {
				t.Fatal(err)
			}
			originalReplay = append(originalReplay, segment)
			if role == "assistant" {
				segments = append(segments, segment)
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
		if len(segments) == 0 {
			t.Fatal("missing replay segments")
		}
		replays = append(replays, strings.Join(segments, "\x00"))
		fakeProvider.mutex.Lock()
		var request map[string]json.RawMessage
		if err := json.Unmarshal(fakeProvider.requests[0], &request); err != nil {
			t.Fatal(err)
		}
		// Fresh conversations have different routing keys even with identical provider input.
		delete(request, "prompt_cache_key")
		normalized, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		requests = append(requests, normalized)
		originalRequest = append([]byte(nil), fakeProvider.requests[len(fakeProvider.requests)-1]...)
		fakeProvider.requests = nil
		fakeProvider.mutex.Unlock()
	}
	for _, request := range requests[1:] {
		if !bytes.Equal(requests[0], request) {
			t.Fatalf("theme changed provider input\n%s\n%s", requests[0], request)
		}
	}
	for i := range texts {
		if texts[i] != texts[0] || replays[i] != replays[0] {
			t.Fatal("theme changed saved text or assistant replay bytes")
		}
	}
	for _, text := range texts {
		if strings.Contains(text, "\x1b") {
			t.Fatal(text)
		}
	}
	// Presentation choices must not add a context notice or alter the replay epoch on continuation.
	fixture.runReal(0, "continue", id)
	fixture.runReal(0, "settings", "set", "output.theme", "plain")
	fixture.runReal(0, "again")
	fixture.runReal(0, "settings", "set", "output.theme", "dark")
	fixture.runReal(0, "again")
	fakeProvider.mutex.Lock()
	assertPrefix(t, originalRequest, fakeProvider.requests[0])
	fakeProvider.mutex.Unlock()
	database := fixture.database()
	rows, err := database.Query(`SELECT CASE s.replay_json WHEN '' THEN json_extract(e.payload_json,'$.replay') ELSE s.replay_json END FROM request_segments s JOIN projection_epochs p ON p.id=s.epoch_id LEFT JOIN events e ON e.id=s.source_event_id WHERE p.conversation_id=? AND s.role IN ('assistant','tool_results') ORDER BY p.id,s.ordinal`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for _, original := range originalReplay {
		if !rows.Next() {
			t.Fatal("missing original replay")
		}
		var current string
		if err := rows.Scan(&current); err != nil || current != original {
			t.Fatal("theme rewrote historical replay", err, current, original)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := database.QueryRow(`SELECT count(*) FROM projection_epochs WHERE conversation_id=?`, fixture.status().ID).Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	for _, event := range fixture.events() {
		if event.Kind == core.EventAssistantTurn {
			var turn core.Turn
			if err := json.Unmarshal(event.Payload, &turn); err != nil {
				t.Fatal(err)
			}
			if turn.Text != "final <>&" && turn.Text != "## Commentary" {
				t.Fatal(turn.Text)
			}
		}
	}
}

// TestTerminalThemeFallbacks protects the choice between literal Markdown and styled output. NO_COLOR, TERM and CLICOLOR_FORCE decide whether the terminal shows the raw text or escape sequences, including the case of an empty NO_COLOR.
func TestTerminalThemeFallbacks(t *testing.T) {
	for _, testCase := range []struct {
		name           string
		environment    []string
		literal, color bool
	}{
		{"no-color", []string{"NO_COLOR=1"}, false, false},
		{"empty-no-color", []string{"NO_COLOR="}, false, true},
		{"dumb", []string{"TERM=dumb", "CLICOLOR_FORCE=1"}, true, false},
		{"missing", []string{"TERM="}, true, false},
		{"unknown", []string{"TERM=unknown"}, true, false},
		{"basic", []string{"TERM=xterm"}, false, true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := setup(t)
			fakeProvider := newRecorder(t, "")
			fakeProvider.answer = "# **Answer**"
			fakeProvider.configure(fixture, "")
			got := runTerminalEnvironment(t, themed(fixture, fixture.real("--tools=off", "-q", "check"), "dark"), 0, testCase.environment...)
			if strings.Contains(got, "**Answer**") != testCase.literal || strings.Contains(got, "\x1b[") != testCase.color {
				t.Fatal(got)
			}
		})
	}
}

// TestCompactFailureClearsBeforeSummaryAndDiagnostic protects the terminal during a failed compaction. The activity line is cleared before the summary and the error are printed, and the error is shown separately with the error accent.
func TestCompactFailureClearsBeforeSummaryAndDiagnostic(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		status  int
		partial bool
		extra   []string
		code    int
		outcome string
	}{
		{"provider", 400, false, nil, core.ExitFailure, "failed (provider.rejected)"},
		{"incomplete", 0, true, nil, core.ExitProviderRetry, "failed (provider.unavailable)"},
		{"timeout", 0, false, []string{"--timeout", "1"}, core.ExitLimit, "stopped (limit.time)"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := setup(t)
			fakeProvider := newRecorder(t, "")
			fakeProvider.status = testCase.status
			fakeProvider.partial = testCase.partial
			fakeProvider.configure(fixture, "")
			fakeProvider.mutex.Lock()
			if testCase.name == "timeout" {
				fakeProvider.deltas = []string{"incomplete"}
				fakeProvider.deltaSent = make(chan struct{})
				fakeProvider.complete = make(chan struct{})
			}
			fakeProvider.mutex.Unlock()
			arguments := append([]string{"--tools=off"}, testCase.extra...)
			arguments = append(arguments, "check")
			got := runTerminal(t, themed(fixture, fixture.real(arguments...), "dark"), testCase.code)
			summary := testCase.outcome + " "
			if !strings.Contains(got, summary) || strings.Contains(got, "final <>&") || strings.Contains(got, "\npartial") || strings.Contains(got, "\nincomplete") {
				t.Fatal(got)
			}
			clear := strings.LastIndex(got, "\x1b[2K")
			if clear < 0 || clear > strings.Index(got, summary) {
				t.Fatal("activity restored after summary", got)
			}
			if strings.LastIndex(got, "\x1b[38;5;203m") < strings.Index(got, summary) {
				t.Fatal("missing separate accented error", got)
			}
		})
	}
}

// TestThemeErrorsAndBrokenConfigHelp protects error handling for an invalid theme in project settings. Help still works and has no color, and a prompt run fails with exit code 2 naming output.theme.
func TestThemeErrorsAndBrokenConfigHelp(t *testing.T) {
	fixture := setup(t)
	fakeProvider := newRecorder(t, "")
	fakeProvider.configure(fixture, "")
	projectConfig(t, fixture.workingDirectory, "[output]\ntheme = 'auto'\n")
	got := runTerminal(t, fixture.real("--help"), 0)
	if !strings.Contains(got, "settings [describe | get | set | unset]") || strings.Contains(got, "--theme") || strings.Contains(got, "\x1b") {
		t.Fatal(got)
	}
	got = runTerminal(t, fixture.real("--tools=off", "check"), 2)
	if !strings.Contains(got, "output.theme") || strings.Contains(got, "\x1b") || strings.Contains(got, "steps;") {
		t.Fatal(got)
	}
}

// TestTerminalAndPipeHygiene protects output safety. Escape sequences that a model sends are removed on a terminal, binary output is refused without contacting the provider, and a pipe receives the text unfiltered.
func TestTerminalAndPipeHygiene(t *testing.T) {
	fixture := setup(t)
	output, _ := fixture.run(0, "--tools=off", "fake:escapes")
	if !strings.Contains(output, "\x1b]0;") {
		t.Fatal("pipe unexpectedly filtered", output)
	}
	command := fixture.command("--tools=off", "fake:escapes")
	// uio styles its own terminal output; NO_COLOR removes that styling so any remaining escape byte must have come from the model.
	command.Env = append(command.Env, "NO_COLOR=1")
	terminal, err := pty.Start(command)
	if err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = terminal.Close() }()
	buffer := make(chan []byte, 1)
	go func() { content, _ := io.ReadAll(terminal); buffer <- content }()
	if err = command.Wait(); err != nil {
		t.Fatal(err)
	}
	content := <-buffer
	if bytes.Contains(content, []byte{27}) || bytes.Contains(content, []byte{7}) {
		t.Fatal("terminal escape", string(content))
	}
	command = fixture.command("hello")
	command.Stdin = bytes.NewReader([]byte{0, 255})
	if err = command.Run(); err == nil {
		t.Fatal("binary accepted")
	}
	var count int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM runs`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatal("binary contacted provider", count)
	}
	command = fixture.command("--trust", "--tools=on", "fake:tools")
	command.Env = append(command.Env, "UIO_TEST_TOOL_TEXT=1")
	if err = command.Run(); err != nil {
		t.Fatal(err)
	}
	output, _ = fixture.run(0, "history", "--events")
	if !strings.Contains(output, "\ufffdred") {
		t.Fatal(output)
	}
}
