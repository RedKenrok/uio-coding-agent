package output

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// Role is the kind of a line written to stderr, which decides its color and its label.
type Role int

const (
	Metadata Role = iota
	Warning
	Error
)

// support is what one output stream may use: layout at all, color, the 256-color palette and bold or italic emphasis.
type support struct{ supported, color, extended, emphasis bool }

// terminalSupport decides what a stream may use from the terminal name. Modern terminals and -256color/-direct terminfo variants receive full color and emphasis, while dumb and empty TERM stay plain.
func terminalSupport(terminalName, noColor string, tty, eligible bool) support {
	result := support{}
	if !tty || !eligible || terminalName == "" || terminalName == "dumb" {
		return result
	}
	switch {
	case terminalName == "xterm-ghostty",
		terminalName == "xterm-kitty",
		terminalName == "alacritty",
		terminalName == "wezterm",
		terminalName == "foot",
		terminalName == "foot-extra",
		strings.HasSuffix(terminalName, "-256color"),
		strings.HasSuffix(terminalName, "-direct"):
		result.supported, result.extended, result.emphasis = true, true, true
	case terminalName == "xterm",
		terminalName == "screen",
		terminalName == "tmux",
		terminalName == "rxvt-unicode":
		result.supported, result.emphasis = true, true
	case terminalName == "vt100",
		terminalName == "linux",
		terminalName == "rxvt":
		result.supported = true
	}
	result.color = result.supported && noColor == "" && terminalName != "vt100"
	return result
}

// Presentation owns everything one invocation writes to the terminal: command output on stdout, diagnostics and run progress on stderr. Every command writes through it, so all of them share the theme, NO_COLOR handling and width detection, and redirected output stays plain. Persisted and provider text never receives decoration.
type Presentation struct {
	writeMutex sync.Mutex
	writeError error
	// outputError is a failed stdout write. It is kept apart from writeError so that the final diagnostic can still reach stderr.
	outputError    error
	Theme          string
	stdout, stderr *os.File
	// stdoutSupport and stderrSupport are what each stream may use, decided once per configuration because the two can differ when one is redirected.
	stdoutSupport, stderrSupport support
	activity                     activity
	// unicode reports a UTF-8 locale, read once, so the summary can fall back to ASCII words.
	unicode bool
	// last is what the terminal received most recently; see written.
	last written
	// stream owns stdout for --json-stream, or is nil.
	stream *Stream
	// stdoutWritten records whether any command output has already been written to stdout.
	stdoutWritten bool
}

// SetStdout redirects stdout output to file and recomputes terminal support for the new stream.
func (presentation *Presentation) SetStdout(file *os.File, eligible bool) {
	presentation.writeMutex.Lock()
	presentation.stdout = file
	presentation.stdoutSupport = support{}
	if eligible {
		presentation.stdoutSupport = terminalSupport(os.Getenv("TERM"), os.Getenv("NO_COLOR"), TTY(file), eligible)
		if presentation.Theme == "plain" {
			presentation.stdoutSupport.color = false
		}
	}
	presentation.writeMutex.Unlock()
}

// StdoutWritten reports whether any bytes have been written to stdout through this presentation.
func (presentation *Presentation) StdoutWritten() bool {
	presentation.writeMutex.Lock()
	defer presentation.writeMutex.Unlock()
	return presentation.stdoutWritten
}

// StartStream gives stdout to a --json-stream writer, so Main can end the stream with an error record when the command fails before its run finishes.
func (presentation *Presentation) StartStream() *Stream {
	if presentation.stream == nil {
		presentation.stream = NewStream(presentation.stdout)
	}
	return presentation.stream
}

// Stream returns the --json-stream writer, or nil without one.
func (presentation *Presentation) Stream() *Stream { return presentation.stream }

// NewPresentation starts with the default theme until the command's settings are known. eligible is false for output that a program reads, such as JSON or a parent run's pipe.
func NewPresentation(theme string, stdout, stderr *os.File, eligible bool) *Presentation {
	presentation := &Presentation{stdout: stdout, stderr: stderr, unicode: utf8Locale(os.Getenv)}
	presentation.Configure(theme, eligible)
	return presentation
}

// Configure applies the theme and eligibility a command resolved from its settings.
func (presentation *Presentation) Configure(theme string, eligible bool) {
	presentation.Theme = theme
	presentation.stdoutSupport, presentation.stderrSupport = support{}, support{}
	if !eligible {
		return
	}
	presentation.stdoutSupport = terminalSupport(os.Getenv("TERM"), os.Getenv("NO_COLOR"), TTY(presentation.stdout), eligible)
	presentation.stderrSupport = terminalSupport(os.Getenv("TERM"), os.Getenv("NO_COLOR"), TTY(presentation.stderr), eligible)
	if theme == "plain" {
		presentation.stdoutSupport.color = false
		presentation.stderrSupport.color = false
	}
}

// Markdown reports whether answers are rendered as Markdown, which needs a non-plain theme and a terminal that supports layout.
func (presentation *Presentation) Markdown() bool {
	return presentation.Theme != "plain" && presentation.stdoutSupport.supported
}

// Terminal reports whether stdout is a terminal, where output may be decorated and laid out.
func (presentation *Presentation) Terminal() bool { return TTY(presentation.stdout) }

// Width is the column count of the stdout terminal, or zero when stdout is not a terminal.
func (presentation *Presentation) Width() int { return terminalWidth(presentation.stdout) }

// foreground returns the escape sequence that colors text of the role on a stream, or "" when that stream shows no color. The "terminal" theme uses only dim and the base 16 ANSI colors so it follows the user's terminal palette on both light and dark backgrounds.
func (presentation *Presentation) foreground(role Role, stream support) string {
	if !stream.color {
		return ""
	}
	if presentation.Theme == "terminal" {
		switch role {
		case Metadata:
			return "\x1b[2m"
		case Warning:
			return "\x1b[33m"
		case Error:
			return "\x1b[31m"
		}
		return ""
	}
	if !stream.extended {
		switch role {
		case Warning:
			return "\x1b[33m"
		case Error:
			return "\x1b[31m"
		}
		return ""
	}
	colors := []int{240, 130, 160}
	if presentation.Theme == "dark" {
		colors = []int{250, 214, 203}
	}
	return fmt.Sprintf("\x1b[38;5;%dm", colors[role])
}

// decorate colors a stderr line for its role, and leaves it untouched when stderr shows no color.
func (presentation *Presentation) decorate(role Role, text string) string {
	color := presentation.foreground(role, presentation.stderrSupport)
	if color == "" {
		return text
	}
	return color + text + "\x1b[0m"
}

// Print writes command output to stdout. On a terminal, control sequences in the text are removed, because it can contain repository or provider content.
func (presentation *Presentation) Print(text string) error {
	presentation.ClearActivity()
	presentation.writeMutex.Lock()
	defer presentation.writeMutex.Unlock()
	if presentation.outputError != nil {
		return presentation.outputError
	}
	presentation.outputError = Write(presentation.stdout, text)
	if presentation.outputError == nil && len(text) > 0 {
		presentation.stdoutWritten = true
	}
	return presentation.outputError
}

// PrintRaw writes raw bytes to stdout without removing control characters or NUL bytes, used by NUL-terminated listings such as diff --name-only -z.
func (presentation *Presentation) PrintRaw(text string) error {
	presentation.ClearActivity()
	presentation.writeMutex.Lock()
	defer presentation.writeMutex.Unlock()
	if presentation.outputError != nil {
		return presentation.outputError
	}
	_, presentation.outputError = io.WriteString(presentation.stdout, text)
	if presentation.outputError == nil && len(text) > 0 {
		presentation.stdoutWritten = true
	}
	return presentation.outputError
}

// PrintMetadata writes command output in the metadata color, such as stored reasoning that history shows apart from the answers. Control sequences are removed before the color is added, so the stored text cannot change how the rest of the output looks.
func (presentation *Presentation) PrintMetadata(text string) {
	if !TTY(presentation.stdout) || presentation.foreground(Metadata, presentation.stdoutSupport) == "" {
		presentation.Println(text)
		return
	}
	var builder strings.Builder
	for _, line := range strings.Split(textutil.Clean(text), "\n") {
		builder.WriteString(presentation.foreground(Metadata, presentation.stdoutSupport) + line + "\x1b[0m\n")
	}
	presentation.ClearActivity()
	presentation.writeMutex.Lock()
	defer presentation.writeMutex.Unlock()
	if presentation.outputError == nil {
		_, presentation.outputError = io.WriteString(presentation.stdout, builder.String())
	}
}

// PrintDiff writes a unified diff as command output. On a terminal with color, added lines are green, removed lines red, hunk headers cyan and file headers bold, as git diff shows them. Control sequences are removed before the color is added, because the lines are project content.
func (presentation *Presentation) PrintDiff(patch string) {
	if !TTY(presentation.stdout) || !presentation.stdoutSupport.color {
		_ = presentation.Print(patch)
		return
	}
	var builder strings.Builder
	header := false
	for _, line := range strings.SplitAfter(textutil.Clean(patch), "\n") {
		if line == "" {
			continue
		}
		// A file's header runs from its "diff --git" line to its first hunk; inside it, "---" and "+++" name the files rather than removed or added lines.
		if strings.HasPrefix(line, "diff --git ") {
			header = true
		} else if strings.HasPrefix(line, "@@") {
			header = false
		}
		attribute := ""
		switch {
		case header:
			attribute = "1"
		case strings.HasPrefix(line, "@@"):
			attribute = "36"
		case strings.HasPrefix(line, "+"):
			attribute = "32"
		case strings.HasPrefix(line, "-"):
			attribute = "31"
		}
		if attribute == "" {
			builder.WriteString(line)
			continue
		}
		content, newline := strings.CutSuffix(line, "\n")
		builder.WriteString("\x1b[" + attribute + "m" + content + "\x1b[0m")
		if newline {
			builder.WriteString("\n")
		}
	}
	presentation.ClearActivity()
	presentation.writeMutex.Lock()
	defer presentation.writeMutex.Unlock()
	if presentation.outputError == nil {
		_, presentation.outputError = io.WriteString(presentation.stdout, builder.String())
	}
}

// PrintMarked writes one line of command output with its middle part marked, such as the match in a search excerpt. On a terminal with color the part is bold, after control sequences are removed from the text, because it is stored conversation content. Elsewhere it is put in square brackets, so the mark also survives a pipe.
func (presentation *Presentation) PrintMarked(before, marked, after string) {
	if !TTY(presentation.stdout) || !presentation.stdoutSupport.color {
		presentation.Println(before + "[" + marked + "]" + after)
		return
	}
	line := textutil.Clean(before) + "\x1b[1m" + textutil.Clean(marked) + "\x1b[0m" + textutil.Clean(after) + "\n"
	presentation.ClearActivity()
	presentation.writeMutex.Lock()
	defer presentation.writeMutex.Unlock()
	if presentation.outputError == nil {
		_, presentation.outputError = io.WriteString(presentation.stdout, line)
	}
}

// Println writes one line of command output. A failure is reported by Err when the command ends, so listing code does not check every line.
func (presentation *Presentation) Println(text string) { _ = presentation.Print(text + "\n") }

// Line writes one diagnostic or progress line to stderr. Secrets are redacted, and control sequences are removed when stderr is a terminal.
func (presentation *Presentation) Line(role Role, text string) error {
	presentation.ClearActivity()
	if role == Warning {
		defer func() {
			if presentation.Err() == nil {
				presentation.showActivity()
			}
		}()
	}
	presentation.writeMutex.Lock()
	defer presentation.writeMutex.Unlock()
	presentation.beforeLineLocked()
	if presentation.writeError != nil {
		return presentation.writeError
	}
	text = textutil.Redact(text)
	if TTY(presentation.stderr) {
		text = textutil.Clean(text)
	}
	text = label(role, text)
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if _, err := io.WriteString(presentation.stderr, presentation.decorate(role, line)+"\n"); err != nil {
			presentation.writeError = err
			return err
		}
	}
	return nil
}

// Instruct writes lines the user must act on, such as a sign-in address, to stderr. Unlike Line it neither redacts nor labels them: the query of a sign-in address is what makes it work.
func (presentation *Presentation) Instruct(text string) error {
	presentation.ClearActivity()
	presentation.writeMutex.Lock()
	defer presentation.writeMutex.Unlock()
	presentation.beforeLineLocked()
	if presentation.writeError != nil {
		return presentation.writeError
	}
	presentation.writeError = Write(presentation.stderr, strings.TrimSuffix(text, "\n")+"\n")
	return presentation.writeError
}

// CloseOutput closes stdout so a reader of the answer sees its end while uio still runs maintenance. Later command output fails and is reported by Err.
func (presentation *Presentation) CloseOutput() error {
	presentation.writeMutex.Lock()
	defer presentation.writeMutex.Unlock()
	return presentation.stdout.Close()
}

// Answer writes a rendered answer to stdout, as Markdown on a terminal that supports it and as plain text otherwise.
func (presentation *Presentation) Answer(text string) error {
	presentation.ClearActivity()
	presentation.BeginText()
	if !presentation.Markdown() {
		return Write(presentation.stdout, text)
	}
	width := presentation.Width()
	if width == 0 {
		width = 80
	}
	// Spacing around the answer is added by the presentation, so trailing blank lines are dropped.
	_, err := io.WriteString(presentation.stdout, strings.TrimRight(presentation.renderMarkdown(text, width), "\n")+"\n")
	return err
}

// Err reports a write that failed where the caller could not return it, such as a callback from the agent loop or a listing line.
func (presentation *Presentation) Err() error {
	presentation.writeMutex.Lock()
	defer presentation.writeMutex.Unlock()
	if presentation.writeError != nil {
		return presentation.writeError
	}
	return presentation.outputError
}

// OutputErr returns a failed stdout write. Progress and diagnostics on stderr are best effort, so their failure alone never changes a command's outcome.
func (presentation *Presentation) OutputErr() error {
	presentation.writeMutex.Lock()
	defer presentation.writeMutex.Unlock()
	return presentation.outputError
}

// activityWrite writes cursor controls for the status line. These writes share the diagnostic failure state so cleanup never retries a broken descriptor.
func (presentation *Presentation) activityWrite(text string) {
	presentation.writeMutex.Lock()
	defer presentation.writeMutex.Unlock()
	if presentation.writeError != nil {
		return
	}
	_, presentation.writeError = io.WriteString(presentation.stderr, text)
}

// label drops the "uio: " source prefix, because every line on uio's stderr comes from the command that was run, and names errors so they stand out from progress.
func label(role Role, text string) string {
	text = strings.TrimPrefix(text, "uio: ")
	if role == Error && !strings.HasPrefix(text, "error: ") {
		text = "error: " + text
	}
	return text
}
