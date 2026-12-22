package output

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash/bashcall"
	"github.com/rivo/uniseg"
	"golang.org/x/sys/unix"
)

// ActivityTick is how often the status line is redrawn, so its spinner and elapsed time show that the run is alive even while one step takes minutes.
const ActivityTick = 100 * time.Millisecond

// Spinner frames. The ASCII frames are used when the locale cannot show braille.
var (
	unicodeSpinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	asciiSpinner   = []string{"|", "/", "-", "\\"}
)

// Model phases the status line can describe. An empty phase means the model is not working, so the line describes running commands instead.
const (
	phaseWaiting    = "waiting for the model"
	phaseResponding = "receiving the response"
	phaseCompacting = "compacting the history"
)

// Preview turns an untrusted command into one redacted, printable line for progress logs.
func Preview(command string, secrets ...string) string {
	return strings.Join(strings.Fields(textutil.Clean(textutil.Redact(command, secrets...))), " ")
}

// CommandPreview formats a Bash command for terminal progress lines: apply_patch commands list the files they change, heredoc commands show their first line and "(heredoc, N lines)", and other commands use Preview.
func CommandPreview(command string, secrets ...string) string {
	redacted := textutil.Redact(command, secrets...)
	if files, check, ok := patchPreviewFiles(redacted); ok {
		prefix := "apply_patch"
		if check {
			prefix += " --check"
		}
		if len(files) > 0 {
			return prefix + " " + strings.Join(files, ", ")
		}
		return prefix
	}
	if firstLine, count, ok := heredocPreview(redacted); ok {
		unit := "lines"
		if count == 1 {
			unit = "line"
		}
		return fmt.Sprintf("%s (heredoc, %d %s)", firstLine, count, unit)
	}
	return Preview(command, secrets...)
}

// patchPreviewFiles recognizes apply_patch commands and raw patch invocations, returning the distinct files changed in order and whether --check was passed.
func patchPreviewFiles(command string) ([]string, bool, bool) {
	lines := strings.Split(strings.ReplaceAll(command, "\r\n", "\n"), "\n")
	first := ""
	for _, line := range lines {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			first = trimmed
			break
		}
	}
	if first == "" {
		return nil, false, false
	}
	isPatch := false
	check := false
	fields := strings.Fields(first)
	if len(fields) > 0 {
		head := fields[0]
		if head == "apply_patch" || head == "applypatch" || (head == "uio" && len(fields) > 1 && (fields[1] == "apply_patch" || fields[1] == "applypatch")) {
			isPatch = true
			for _, word := range fields {
				if word == "--check" {
					check = true
				}
			}
		}
	}
	if !isPatch && (strings.HasPrefix(first, "*** Begin Patch") || strings.HasPrefix(first, "*** Update File:") || strings.HasPrefix(first, "*** Add File:") || strings.HasPrefix(first, "*** Delete File:")) {
		isPatch = true
	}
	if !isPatch {
		return nil, false, false
	}
	var files []string
	seen := map[string]bool{}
	add := func(raw string) {
		name := strings.TrimSpace(raw)
		name = strings.Trim(name, "`\"'*")
		name = strings.TrimSuffix(name, ":")
		name = textutil.Clean(name)
		if name == "" || name == "/dev/null" || seen[name] {
			return
		}
		seen[name] = true
		files = append(files, name)
	}
	var pendingOld string
	for index, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "*** Update File:"):
			add(strings.TrimPrefix(trimmed, "*** Update File:"))
		case strings.HasPrefix(trimmed, "*** Add File:"):
			add(strings.TrimPrefix(trimmed, "*** Add File:"))
		case strings.HasPrefix(trimmed, "*** Delete File:"):
			add(strings.TrimPrefix(trimmed, "*** Delete File:"))
		case strings.HasPrefix(trimmed, "*** Move to:"):
			add(strings.TrimPrefix(trimmed, "*** Move to:"))
		case strings.HasPrefix(trimmed, "--- "):
			pendingOld = strings.TrimPrefix(strings.TrimSpace(strings.TrimPrefix(trimmed, "--- ")), "a/")
		case strings.HasPrefix(trimmed, "+++ "):
			target := strings.TrimSpace(strings.TrimPrefix(trimmed, "+++ "))
			if target == "/dev/null" {
				add(pendingOld)
			} else {
				add(strings.TrimPrefix(target, "b/"))
			}
			pendingOld = ""
		case strings.HasPrefix(trimmed, "<<<<<") && strings.Contains(trimmed, "SEARCH"):
			for back := index - 1; back >= 0; back-- {
				candidate := strings.TrimSpace(lines[back])
				if candidate == "" || strings.HasPrefix(candidate, "```") {
					continue
				}
				// Strip leading Markdown heading markers like "### path/to/file".
				candidate = strings.TrimSpace(strings.TrimLeft(candidate, "#"))
				add(candidate)
				break
			}
		}
	}
	return files, check, true
}

// heredocPreview recognizes multi-line shell commands whose first line opens a heredoc (<<DELIM or <<-DELIM), returning the cleaned first line and the number of body lines.
func heredocPreview(command string) (string, int, bool) {
	normalized := strings.ReplaceAll(command, "\r\n", "\n")
	first, rest, hasNewline := strings.Cut(normalized, "\n")
	if !hasNewline {
		return "", 0, false
	}
	delimiter, ok := heredocDelimiter(first)
	if !ok {
		return "", 0, false
	}
	bodyLines := strings.Split(strings.TrimSuffix(rest, "\n"), "\n")
	count := 0
	for _, line := range bodyLines {
		if strings.TrimLeft(line, "\t") == delimiter {
			break
		}
		count++
	}
	return Preview(first), count, true
}

// heredocDelimiter extracts the closing delimiter word from a shell line containing << or <<-, ignoring <<< here-strings.
func heredocDelimiter(line string) (string, bool) {
	for index := 0; index < len(line)-1; index++ {
		if line[index] != '<' || line[index+1] != '<' {
			continue
		}
		// Skip <<< here-strings.
		if index+2 < len(line) && line[index+2] == '<' {
			index += 2
			continue
		}
		pos := index + 2
		if pos < len(line) && line[pos] == '-' {
			pos++
		}
		for pos < len(line) && (line[pos] == ' ' || line[pos] == '\t') {
			pos++
		}
		if pos >= len(line) {
			return "", false
		}
		var builder strings.Builder
		quote := byte(0)
		for pos < len(line) {
			ch := line[pos]
			if quote != 0 {
				if ch == quote {
					quote = 0
					pos++
					continue
				}
				builder.WriteByte(ch)
				pos++
				continue
			}
			if ch == '\'' || ch == '"' {
				quote = ch
				pos++
				continue
			}
			if ch == '\\' && pos+1 < len(line) {
				builder.WriteByte(line[pos+1])
				pos += 2
				continue
			}
			if ch == ' ' || ch == '\t' || ch == ';' || ch == '&' || ch == '|' || ch == '>' || ch == '<' || ch == ')' {
				break
			}
			builder.WriteByte(ch)
			pos++
		}
		if builder.Len() > 0 {
			return builder.String(), true
		}
	}
	return "", false
}

// SubagentCommand describes a command currently running inside a child subagent so the parent's status line can show it after the subagent's name.
type SubagentCommand struct {
	Name         string
	ParentCallID string
	CallName     string
	Command      string
}

// activity is the live progress of one run: tool blocks at the tools and verbose levels, plus a status line on the terminal's last row that is redrawn in place. It is part of the Presentation, which writes everything it shows, so progress and diagnostics never interleave mid-line.
type activity struct {
	mutex   sync.Mutex
	secrets []string
	closed  bool
	level   string
	// replace is true when the status line can be redrawn in place, which needs stdout and stderr to be the same terminal so the answer never lands inside the status line.
	replace bool
	visible bool
	// streaming is true while model text goes straight to the terminal. The text may end mid-line, and redrawing the status line would erase it.
	streaming      bool
	phase          string
	since          time.Time
	running        []runningCommand
	subagents      []SubagentCommand
	subagentLookup func() []SubagentCommand
	frame          int
	unicode        bool
}

// runningCommand is a started command whose result has not been shown yet.
type runningCommand struct {
	call    string
	index   int
	text    string
	started time.Time
}

// StartActivity selects how the run's progress is shown. credentialEnvNames name variables whose values are hidden in shown commands and output.
func (presentation *Presentation) StartActivity(level string, eligible bool, credentialEnvNames ...string) {
	progress := &presentation.activity
	progress.mutex.Lock()
	defer progress.mutex.Unlock()
	progress.level = level
	progress.unicode = presentation.unicode
	progress.since = time.Now()
	for _, name := range credentialEnvNames {
		if value := os.Getenv(name); value != "" {
			progress.secrets = append(progress.secrets, value)
		}
	}
	if eligible && presentation.stdoutSupport.supported && presentation.stderrSupport.supported && level != "quiet" {
		stdoutInfo, stdoutError := presentation.stdout.Stat()
		stderrInfo, stderrError := presentation.stderr.Stat()
		progress.replace = stdoutError == nil && stderrError == nil && os.SameFile(stdoutInfo, stderrInfo)
	}
}

// SetSubagentLookup registers a callback queried on existing status redraw ticks while commands run so the status line can display a child subagent's current command.
func (presentation *Presentation) SetSubagentLookup(lookup func() []SubagentCommand) {
	presentation.activity.mutex.Lock()
	presentation.activity.subagentLookup = lookup
	presentation.activity.mutex.Unlock()
}

// LiveActivity reports whether the status line is redrawn in place, so the caller knows whether a ticker is worth running.
func (presentation *Presentation) LiveActivity() bool {
	presentation.activity.mutex.Lock()
	defer presentation.activity.mutex.Unlock()
	return presentation.activity.replace
}

// bounded cuts text to at most width terminal cells without splitting a grapheme cluster, so wide characters and emoji stay whole.
func bounded(text string, width int) string {
	var builder strings.Builder
	used := 0
	state := -1
	for len(text) > 0 {
		cluster, rest, clusterWidth, next := uniseg.FirstGraphemeClusterInString(text, state)
		if used+clusterWidth > width {
			break
		}
		builder.WriteString(cluster)
		used += clusterWidth
		text, state = rest, next
	}
	return builder.String()
}

// commandStatusText returns the status-line label for running, replacing a parent uio subagent command with "<name>: <child command>" while a child subagent is running a command.
func (progress *activity) commandStatusText(running runningCommand) string {
	var matched *SubagentCommand
	for index := range progress.subagents {
		candidate := &progress.subagents[index]
		if candidate.ParentCallID == running.call {
			if candidate.Name != "" && strings.Contains(running.text, candidate.Name) {
				matched = candidate
				break
			}
			if matched == nil {
				matched = candidate
			}
		}
	}
	if matched == nil && len(progress.running) == 1 && len(progress.subagents) > 0 && strings.Contains(running.text, "uio") {
		matched = &progress.subagents[0]
	}
	if matched == nil {
		return running.text
	}
	child := CommandPreview(matched.Command, progress.secrets...)
	if matched.CallName != "" && matched.CallName != "bash" && !bashcall.IsPatchTool(matched.CallName) {
		child = progress.preview(matched.CallName) + " " + child
	}
	name := matched.Name
	if name == "" {
		name = "subagent"
	}
	return progress.preview(name) + ": " + child
}

// describe is the status line's text: a spinner, how long the current step has taken and what it is. Elapsed time comes first so a long command cannot push it off the line.
func (progress *activity) describe(now time.Time) string {
	frames := asciiSpinner
	if progress.unicode {
		frames = unicodeSpinner
	}
	spinner := frames[progress.frame%len(frames)]
	switch {
	case progress.phase != "":
		text := progress.phase
		if count := len(progress.running); count == 1 {
			text += " · 1 command running"
		} else if count > 1 {
			text += fmt.Sprintf(" · %d commands running", count)
		}
		return spinner + " " + Elapsed(now.Sub(progress.since)) + " " + text
	case len(progress.running) == 1:
		oldest := progress.running[0]
		return spinner + " " + Elapsed(now.Sub(oldest.started)) + " running " + progress.commandStatusText(oldest)
	case len(progress.running) > 1:
		// The oldest command is named because it is the one most likely holding the run up.
		oldest := progress.running[0]
		return spinner + " " + Elapsed(now.Sub(oldest.started)) + fmt.Sprintf(" running %d commands: ", len(progress.running)) + progress.commandStatusText(oldest)
	}
	return spinner + " " + Elapsed(now.Sub(progress.since)) + " working"
}

// drawLocked writes the status line. It requires the activity lock.
func (presentation *Presentation) drawLocked() {
	progress := &presentation.activity
	if progress.closed || !progress.replace || progress.streaming {
		return
	}
	size, err := unix.IoctlGetWinsize(int(presentation.stderr.Fd()), unix.TIOCGWINSZ)
	if err != nil || size.Col < 2 {
		presentation.clearLocked()
		return
	}
	text := bounded(Preview(progress.describe(time.Now())), int(size.Col)-1)
	// Only the renderer emits cursor controls. The write bypasses the untrusted text filter here.
	presentation.activityWrite("\r\x1b[2K" + presentation.decorate(Metadata, text))
	progress.visible = true
}

// showActivity draws the status line again after other output removed it.
func (presentation *Presentation) showActivity() {
	presentation.activity.mutex.Lock()
	defer presentation.activity.mutex.Unlock()
	presentation.drawLocked()
}

// setPhase records what the model is doing and shows it. Steps that keep the same phase keep its start time, so the elapsed time covers the whole request.
func (presentation *Presentation) setPhase(phase string) {
	progress := &presentation.activity
	progress.mutex.Lock()
	defer progress.mutex.Unlock()
	if progress.phase != phase {
		progress.phase, progress.since = phase, time.Now()
	}
	presentation.drawLocked()
}

// Waiting shows that a model request was sent.
func (presentation *Presentation) Waiting() { presentation.setPhase(phaseWaiting) }

// Responding shows that the model's response is arriving but is not shown yet, because a rendered turn is written only once it is complete.
func (presentation *Presentation) Responding() {
	progress := &presentation.activity
	progress.mutex.Lock()
	defer progress.mutex.Unlock()
	// The start time stays the request's, so the elapsed time covers the whole request.
	progress.phase = phaseResponding
	presentation.drawLocked()
}

// Compacting shows that the history is being summarized, a model request of its own.
func (presentation *Presentation) Compacting() { presentation.setPhase(phaseCompacting) }

// StreamingText hides the status line while model text is written straight to stdout.
func (presentation *Presentation) StreamingText() {
	presentation.activity.mutex.Lock()
	defer presentation.activity.mutex.Unlock()
	presentation.clearLocked()
	presentation.activity.streaming = true
}

// ModelFinished records that the model completed a turn. The line is not drawn here: the turn's text, tool calls or the run's end follow at once and decide what is shown next.
func (presentation *Presentation) ModelFinished() {
	progress := &presentation.activity
	progress.mutex.Lock()
	defer progress.mutex.Unlock()
	progress.streaming = false
	progress.phase, progress.since = "", time.Now()
}

// TickActivity advances the spinner and redraws the elapsed time. A line that other output removed stays removed until the run's state changes, so the tick never draws between a writer clearing the line and writing its own text.
func (presentation *Presentation) TickActivity() {
	progress := &presentation.activity
	progress.mutex.Lock()
	shouldLookup := progress.visible && len(progress.running) > 0
	lookup := progress.subagentLookup
	progress.mutex.Unlock()
	var subagents []SubagentCommand
	if shouldLookup && lookup != nil {
		subagents = lookup()
	}
	progress.mutex.Lock()
	defer progress.mutex.Unlock()
	progress.subagents = subagents
	if progress.visible {
		progress.frame++
		presentation.drawLocked()
	}
}

// ClearActivity removes the status line so that other output starts on a clean line.
func (presentation *Presentation) ClearActivity() {
	presentation.activity.mutex.Lock()
	defer presentation.activity.mutex.Unlock()
	presentation.clearLocked()
}

// clearLocked removes the status line. It requires the activity lock.
func (presentation *Presentation) clearLocked() {
	if presentation.activity.visible {
		presentation.activityWrite("\r\x1b[2K")
		presentation.activity.visible = false
	}
}

// ToolStarted shows a command as it begins. The commands of a list each get a line with their position, so the result lines that follow can be matched to them.
func (presentation *Presentation) ToolStarted(started core.Command) {
	command := CommandPreview(started.Text, presentation.activity.secrets...)
	// A call to apply_patch as a tool already shows as the apply_patch command it runs.
	if started.Call.Name != "bash" && !bashcall.IsPatchTool(started.Call.Name) {
		command = presentation.activity.preview(started.Call.Name) + " " + command
	}
	if started.Count > 1 {
		command = fmt.Sprintf("[%d/%d] %s", started.Index+1, started.Count, command)
	}
	switch presentation.activity.level {
	case "tools":
		presentation.blockLine(Metadata, "> "+bounded(command, 240))
	case "verbose":
		presentation.blockLine(Metadata, "> "+command)
	}
	progress := &presentation.activity
	progress.mutex.Lock()
	defer progress.mutex.Unlock()
	progress.running = append(progress.running, runningCommand{call: started.Call.ID, index: started.Index, text: command, started: time.Now()})
	presentation.drawLocked()
}

// ToolFinished shows a command's result. Results show in the order the model receives them: as each command exits, or, for a command that was still running when its call returned, when its result is delivered before a later request.
func (presentation *Presentation) ToolFinished(finished core.Finished, err error) {
	command, result := finished.Command, finished.Result
	presentation.activity.mutex.Lock()
	for position, running := range presentation.activity.running {
		if running.call == command.Call.ID && running.index == command.Index {
			presentation.activity.running = append(presentation.activity.running[:position], presentation.activity.running[position+1:]...)
			break
		}
	}
	if len(presentation.activity.running) == 0 && presentation.activity.phase == "" {
		presentation.activity.since = time.Now()
	}
	presentation.activity.mutex.Unlock()
	if level := presentation.activity.level; level == "tools" || level == "verbose" {
		role := Metadata
		if failed(result, err) {
			role = Error
		}
		summary := "< " + resultSummary(result, err)
		if command.Count > 1 {
			summary = fmt.Sprintf("< [%d/%d] %s", command.Index+1, command.Count, resultSummary(result, err))
		}
		if level == "verbose" {
			summary += " · call " + presentation.activity.preview(shortID(command.Call.ID))
		}
		presentation.blockLine(role, summary)
		if level == "verbose" {
			for _, line := range outputHead(result.Output, 10) {
				presentation.blockLine(Metadata, "  "+bounded(presentation.activity.redact(line), 240))
			}
		}
		presentation.closeBlock()
	}
	presentation.showActivity()
}

// shortID keeps call IDs recognisable without letting 26 characters dominate the line. IDs are random, so the first 6 characters, the length of every short ID, tell the calls of one run apart.
func shortID(id string) string {
	return id[:min(6, len(id))]
}

// CloseActivity ends progress for good. Closing prevents late cancellation, resize and tick callbacks from restoring a finished line.
func (presentation *Presentation) CloseActivity() {
	presentation.activity.mutex.Lock()
	presentation.clearLocked()
	presentation.activity.closed = true
	presentation.activity.mutex.Unlock()
	presentation.closeBlock()
}

// ResizeActivity redraws a visible status line at the terminal's new width.
func (presentation *Presentation) ResizeActivity() {
	presentation.activity.mutex.Lock()
	defer presentation.activity.mutex.Unlock()
	if presentation.activity.visible {
		presentation.drawLocked()
	}
}

// redact hides secrets but keeps whitespace, because indentation matters in shown output.
func (progress *activity) redact(text string) string {
	return strings.ReplaceAll(textutil.Redact(text, progress.secrets...), "\t", "    ")
}

// preview turns an untrusted command into one redacted, printable line, hiding the run's credential values.
func (progress *activity) preview(text string) string {
	return Preview(text, progress.secrets...)
}
