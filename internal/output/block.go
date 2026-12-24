package output

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tokens"
	"github.com/rivo/uniseg"
	"golang.org/x/sys/unix"
)

// Tool calls render as a block: "> command" and "< result" lines on a tinted background, with one tinted blank line above and below so the block reads as a unit between model text. An empty line sets the first block apart from whatever stands above it, such as the shell prompt. Consecutive calls share their padding line. Without color support the prefixes alone mark the lines and the padding is left out, which keeps redirected logs compact.

// background returns the tint for blocks. Basic 16-color terminals and the "terminal" theme get no tint, so they follow the user's color scheme without background bands.
func (presentation *Presentation) background(stream support) string {
	if !stream.color || !stream.extended || presentation.Theme == "terminal" {
		return ""
	}
	if presentation.Theme == "dark" {
		return "\x1b[48;5;236m"
	}
	return "\x1b[48;5;254m"
}

// written records what a terminal last received, so spacing can be decided between pieces: model text gets a blank line before and after it, a tool block gets a blank line before it and one tinted line above and below, and back-to-back blocks share a single tinted line.
type written int

const (
	wroteNothing  written = iota
	wroteLine             // a progress or diagnostic line
	wroteText             // model commentary or the answer
	wroteBlock            // a line inside an open tool block
	wroteBlockEnd         // the closing edge of a tool block
)

// spaced reports whether layout spacing applies. Redirected stderr stays compact for logs.
func (presentation *Presentation) spaced() bool { return presentation.stderrSupport.supported }

// blankLocked writes an empty separator line on the terminal.
func (presentation *Presentation) blankLocked() {
	if presentation.writeError == nil {
		_, presentation.writeError = io.WriteString(presentation.stderr, "\n")
	}
}

// blockLine writes one line of a tool block, opening the block first when needed.
func (presentation *Presentation) blockLine(role Role, text string) {
	presentation.ClearActivity()
	presentation.writeMutex.Lock()
	defer presentation.writeMutex.Unlock()
	if presentation.writeError != nil {
		return
	}
	text = textutil.Clean(textutil.Redact(text))
	tint := presentation.background(presentation.stderrSupport)
	width := terminalWidth(presentation.stderr)
	var builder strings.Builder
	if presentation.last != wroteBlock && presentation.spaced() {
		// A block that follows another directly reuses the previous closing tinted line.
		if presentation.last != wroteBlockEnd {
			builder.WriteString("\n")
			if tint != "" {
				builder.WriteString(tintedRow(tint, "", "", width))
			}
		}
	}
	presentation.last = wroteBlock
	if tint == "" {
		builder.WriteString(presentation.decorate(role, text) + "\n")
	} else {
		builder.WriteString(tintedRow(tint, presentation.foreground(role, presentation.stderrSupport), text, width))
	}
	_, presentation.writeError = io.WriteString(presentation.stderr, builder.String())
}

// closeBlock ends a tool block as soon as its result is shown, so the block looks finished while the model works on its next step.
func (presentation *Presentation) closeBlock() {
	presentation.ClearActivity()
	presentation.writeMutex.Lock()
	defer presentation.writeMutex.Unlock()
	if presentation.last != wroteBlock || presentation.writeError != nil {
		return
	}
	presentation.last = wroteBlockEnd
	if tint := presentation.background(presentation.stderrSupport); tint != "" && presentation.spaced() {
		_, presentation.writeError = io.WriteString(presentation.stderr, tintedRow(tint, "", "", terminalWidth(presentation.stderr)))
	}
}

// BeginText separates model text from what came before it. Callers that stream text straight to stdout call it first; Answer calls it itself. Empty text should not be announced, since it would leave a stray blank line between two blocks.
func (presentation *Presentation) BeginText() {
	presentation.ClearActivity()
	presentation.writeMutex.Lock()
	defer presentation.writeMutex.Unlock()
	presentation.beginTextLocked()
}

// beginTextLocked is BeginText for a caller that holds the write lock.
func (presentation *Presentation) beginTextLocked() {
	if presentation.last == wroteBlock {
		presentation.last = wroteBlockEnd
		if tint := presentation.background(presentation.stderrSupport); tint != "" && presentation.spaced() {
			_, presentation.writeError = io.WriteString(presentation.stderr, tintedRow(tint, "", "", terminalWidth(presentation.stderr)))
		}
	}
	if presentation.spaced() && presentation.last != wroteNothing && presentation.last != wroteText {
		presentation.blankLocked()
	}
	presentation.last = wroteText
}

// beforeLineLocked keeps progress lines apart from model text and closes an open block.
func (presentation *Presentation) beforeLineLocked() {
	if presentation.last == wroteBlock {
		presentation.last = wroteBlockEnd
		if tint := presentation.background(presentation.stderrSupport); tint != "" && presentation.spaced() {
			_, presentation.writeError = io.WriteString(presentation.stderr, tintedRow(tint, "", "", terminalWidth(presentation.stderr)))
		}
	}
	if presentation.spaced() && presentation.last == wroteText {
		presentation.blankLocked()
	}
	presentation.last = wroteLine
}

// resultSummary describes a finished tool call in one line, such as "exit 0 (~340 tokens, 1.2 s)".
func resultSummary(result core.Result, err error) string {
	state := fmt.Sprintf("exit %d", result.ExitCode)
	switch {
	case err != nil:
		state = "failed"
	case result.Status == core.ToolNotRun:
		state = "not run"
	case result.Status == core.ToolUnknown:
		state = "outcome unknown"
	case result.Status == core.ToolTimedOut:
		state = "timed out"
	case result.Status == core.ToolDeadline:
		state = "stopped at the run deadline"
	case result.Status == core.ToolOutputLimit:
		state = "output limit"
	case result.Signal != "":
		state += ", " + result.Signal
	}
	return fmt.Sprintf("%s (%s, %s)", state, outputSize(result), textutil.Duration(time.Duration(result.DurationMS)*time.Millisecond))
}

// failed reports whether a result should be highlighted as an error: the command could not be run, its outcome is unknown, or it exited non-zero.
func failed(result core.Result, err error) bool {
	return err != nil || result.ExitCode != 0 || result.Status == core.ToolNotRun || result.Status == core.ToolUnknown || result.Status == core.ToolDeadline
}

// outputSize estimates the tokens of what the model reads, because that is what a call costs. The run's own tokenizer is not known here, so the estimate is the generic one for every model. A stored command keeps only its byte total, which is shown instead.
func outputSize(result core.Result) string {
	if result.Bytes == 0 && result.Output == "" {
		return "no output"
	}
	excerpt := result.ModelOutput
	if excerpt == "" && result.Bytes <= int64(len(result.Output)) {
		excerpt = result.Output
	}
	if excerpt == "" {
		return textutil.Size(result.Bytes)
	}
	count := int64(tokens.Count(tokens.Generic, excerpt))
	for _, media := range result.Media {
		count += media.EstimatedTokens()
	}
	return EstimatedTokens(count)
}

// EstimatedTokens writes an estimated token count, such as "~1.2k tokens". The tilde marks it as an estimate, unlike the counts a provider reports.
func EstimatedTokens(count int64) string {
	if count == 1 {
		return "~1 token"
	}
	return "~" + compactTokens(count) + " tokens"
}

// outputHead returns up to limit leading lines of tool output for verbose display.
func outputHead(toolOutput string, limit int) []string {
	lines := strings.Split(strings.TrimSuffix(toolOutput, "\n"), "\n")
	if toolOutput == "" {
		return nil
	}
	if len(lines) > limit {
		rest := len(lines) - limit
		lines = append(lines[:limit], fmt.Sprintf("… %d more", rest))
	}
	return lines
}

// ToolCall pairs a shell command with its result for display after the fact.
type ToolCall struct {
	Command string
	Result  core.Result
}

// toolBlock formats finished calls as one block for stdout, as history prints them. It uses the same prefixes and tint as a live run, judged by what stdout supports.
func (presentation *Presentation) toolBlock(calls []ToolCall) string {
	tint := presentation.background(presentation.stdoutSupport)
	width := terminalWidth(presentation.stdout)
	var builder strings.Builder
	line := func(role Role, text string) {
		text = textutil.Clean(textutil.Redact(text))
		if tint == "" {
			color := presentation.foreground(role, presentation.stdoutSupport)
			if color != "" {
				text = color + text + "\x1b[0m"
			}
			builder.WriteString(text + "\n")
			return
		}
		builder.WriteString(tintedRow(tint, presentation.foreground(role, presentation.stdoutSupport), text, width))
	}
	if tint != "" {
		builder.WriteString(tintedRow(tint, "", "", width))
	}
	for _, call := range calls {
		line(Metadata, "> "+CommandPreview(call.Command))
		role := Metadata
		if failed(call.Result, nil) {
			role = Error
		}
		line(role, "< "+resultSummary(call.Result, nil))
	}
	if tint != "" {
		builder.WriteString(tintedRow(tint, "", "", width))
	}
	return builder.String()
}

// PrintToolBlock writes finished calls to stdout as one block. toolBlock already cleans each line, so the block is written as is; cleaning it again would strip its tint.
func (presentation *Presentation) PrintToolBlock(calls []ToolCall) error {
	block := presentation.toolBlock(calls)
	presentation.ClearActivity()
	presentation.writeMutex.Lock()
	defer presentation.writeMutex.Unlock()
	if presentation.outputError == nil {
		_, presentation.outputError = io.WriteString(presentation.stdout, block)
	}
	return presentation.outputError
}

// Panel formats lines as a block for terminal, with the tint and padding rows of a tool block, so the details of a question read as one unit apart from the question itself. The terminal can be a file of its own, such as /dev/tty, so its support is judged here instead of taken from stdout or stderr. Without color the lines come back plain. Lines can hold repository paths, so control sequences are removed from each one.
func (presentation *Presentation) Panel(terminal *os.File, lines []string) string {
	stream := terminalSupport(os.Getenv("TERM"), os.Getenv("NO_COLOR"), TTY(terminal), true)
	stream.color = stream.color && presentation.Theme != "plain"
	tint := presentation.background(stream)
	var builder strings.Builder
	if tint == "" {
		for _, line := range lines {
			builder.WriteString(textutil.Clean(line) + "\n")
		}
		return builder.String()
	}
	width := terminalWidth(terminal)
	builder.WriteString(tintedRow(tint, "", "", width))
	for _, line := range lines {
		builder.WriteString(tintedRow(tint, "", textutil.Clean(line), width))
	}
	builder.WriteString(tintedRow(tint, "", "", width))
	return builder.String()
}

// PanelRow cuts text to one row of a Panel on terminal and marks the cut with an ellipsis. Without a known width the text stays whole.
func PanelRow(terminal *os.File, text string) string {
	text = textutil.Clean(text)
	// A tinted row starts with a space, which takes one column.
	width := terminalWidth(terminal) - 1
	if width <= 1 || uniseg.StringWidth(text) <= width {
		return text
	}
	return bounded(text, width-1) + "…"
}

// tintedRow paints one block row. Every cell up to the terminal width is written as a space on the tint, rather than left to erase-to-end-of-line: terminals differ in how they color erased cells, and the text and padding rows must show exactly the same background. A wrapped line is filled to the end of its last row. Without a known width, erasing is the fallback.
func tintedRow(background, foreground, text string, width int) string {
	content := ""
	if text != "" {
		content = " " + text
	}
	if width <= 0 {
		return background + foreground + content + "\x1b[K\x1b[0m\n"
	}
	used := uniseg.StringWidth(content)
	fill := width
	if used > 0 {
		fill = (width - used%width) % width
	}
	// Ending exactly at the last column is safe: terminals defer the wrap until the next printable character, so the newline does not add an empty row.
	return background + foreground + content + strings.Repeat(" ", fill) + "\x1b[0m\n"
}

// terminalWidth is the column count of a terminal, or zero for a file that is not a terminal or whose size cannot be read.
func terminalWidth(file *os.File) int {
	if file == nil || !TTY(file) {
		return 0
	}
	size, err := unix.IoctlGetWinsize(int(file.Fd()), unix.TIOCGWINSZ)
	if err != nil {
		return 0
	}
	return int(size.Col)
}
