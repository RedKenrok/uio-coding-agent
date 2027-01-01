package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// Command is one entry of a Bash call's command list. The commands of one call run at the same time, each in its own supervised process, and each records its own start and result.
type Command struct {
	Call  Call
	Index int
	Count int
	Text  string
}

// labelRunes keeps a label to one short line. The model and the terminal already have the whole command in the call, so the label only has to tell the commands of a list apart.
const labelRunes = 60

// Label names a command in results, notes and progress lines: its position when the call lists several commands, then the first line of its text cut to about 60 characters.
func (command Command) Label() string {
	text, rest, multiline := strings.Cut(command.Text, "\n")
	cut := multiline && strings.TrimSpace(rest) != ""
	if utf8.RuneCountInString(text) > labelRunes {
		text = string([]rune(text)[:labelRunes])
		cut = true
	}
	text = strings.TrimSpace(text)
	if cut {
		text += " ..."
	}
	if command.Count > 1 {
		return fmt.Sprintf("[%d/%d] %s", command.Index+1, command.Count, text)
	}
	return text
}

// CommandList returns the call's commands with their positions.
func (call Call) CommandList(texts []string) []Command {
	commands := make([]Command, len(texts))
	for index, text := range texts {
		commands[index] = Command{Call: call, Index: index, Count: len(texts), Text: text}
	}
	return commands
}

// Finished pairs a command with the result it exited with.
type Finished struct {
	Command Command
	Result  Result
}

// Delivery is what one request tells the model about one call: the commands that finished since the call's previous delivery, in the order they finished, and, in the call's first delivery, the ones still running. A call is delivered once in its tool result; commands that were still running then are delivered later in a late-results note.
type Delivery struct {
	Call        Call
	Finished    []Finished
	Outstanding []Command
	// Waiting are the commands that have not started, because an edit before them in the list still runs.
	Waiting []Command
}

// CommandStatus records one command of a delivery without its output, which the combined result already holds. Running marks a command that had not finished when it was delivered.
type CommandStatus struct {
	Index      int           `json:"index"`
	Label      string        `json:"label"`
	Status     ToolStatus    `json:"status,omitempty"`
	ExitCode   int           `json:"exit_code"`
	Signal     string        `json:"signal,omitempty"`
	Bytes      int64         `json:"bytes,omitempty"`
	DurationMS int64         `json:"duration_ms,omitempty"`
	Running    bool          `json:"running,omitempty"`
	Minified   *Minification `json:"minified,omitempty"`
	// SavedOutput is the file that the label names; see Result.SavedOutput.
	SavedOutput string `json:"saved_output,omitempty"`
}

// MarshalJSON writes a null exit code for a command stopped at the run deadline, as Result does.
func (status CommandStatus) MarshalJSON() ([]byte, error) {
	// plain has the fields of CommandStatus without this method, so encoding it does not recurse.
	type plain CommandStatus
	if status.Status != ToolDeadline {
		return json.Marshal(plain(status))
	}
	return json.Marshal(struct {
		plain
		ExitCode *int `json:"exit_code"`
	}{plain: plain(status)})
}

// stillRunning tells the model why some labels have no output yet. Without it a model tends to run the same commands again or poll for their output.
const stillRunning = "Still running; their results arrive automatically before a later request. Do not run them again or poll for them:\n"

// notStartedYet tells the model that a command waits for an edit, so that it does not read a slow start as a slow command.
const notStartedYet = "Not started yet, because an edit before them still runs; their results arrive automatically before a later request. Do not run them again:\n"

// Event builds the durable payload of a delivery. The labeled text is composed once here and stored, so every later request replays exactly the same bytes for it.
func (delivery Delivery) Event(providerID string) ToolResultEvent {
	var output, model strings.Builder
	result := Result{Status: ToolCompleted}
	notRun := len(delivery.Finished) > 0
	var commands []CommandStatus
	for _, finished := range delivery.Finished {
		commandResult := finished.Result
		head := "$ " + finished.Command.Label() + " " + commandOutcome(commandResult) + "\n"
		output.WriteString(head + block(commandResult.Output))
		excerpt := commandResult.ModelOutput
		if excerpt == "" {
			excerpt = commandResult.Output
		}
		model.WriteString("$ " + finished.Command.Label() + " " + modelCommandOutcome(commandResult) + "\n" + block(excerpt))
		if result.ExitCode == 0 {
			result.ExitCode = commandResult.ExitCode
		}
		if commandResult.Status == ToolUnknown {
			result.Status = ToolUnknown
		}
		if commandResult.Status == ToolDeadline && result.Status != ToolUnknown {
			result.Status = ToolDeadline
		}
		notRun = notRun && commandResult.Status == ToolNotRun
		result.Bytes += commandResult.Bytes
		result.DurationMS = max(result.DurationMS, commandResult.DurationMS)
		result.Media = append(result.Media, commandResult.Media...)
		commands = append(commands, CommandStatus{
			Index:       finished.Command.Index,
			Label:       finished.Command.Label(),
			Status:      commandResult.Status,
			ExitCode:    commandResult.ExitCode,
			Signal:      commandResult.Signal,
			Bytes:       commandResult.Bytes,
			DurationMS:  commandResult.DurationMS,
			Minified:    commandResult.Minified,
			SavedOutput: commandResult.SavedOutput,
		})
	}
	if notRun {
		result.Status = ToolNotRun
	}
	for _, unfinished := range []struct {
		heading  string
		commands []Command
	}{{stillRunning, delivery.Outstanding}, {notStartedYet, delivery.Waiting}} {
		if len(unfinished.commands) == 0 {
			continue
		}
		text := unfinished.heading
		for _, command := range unfinished.commands {
			text += command.Label() + "\n"
			commands = append(commands, CommandStatus{Index: command.Index, Label: command.Label(), Running: true})
		}
		output.WriteString(text)
		model.WriteString(text)
	}
	result.Output, result.ModelOutput = output.String(), model.String()
	return ToolResultEvent{CallID: delivery.Call.ID, ProviderID: providerID, Result: result, Commands: commands}
}

// commandOutcome is the parenthesized outcome after a label, such as "(exit 1, 4.2s)" or "(exit 137, killed by SIGKILL, 0.3s)".
func commandOutcome(result Result) string {
	seconds := textutil.Duration(time.Duration(result.DurationMS) * time.Millisecond)
	switch result.Status {
	case ToolNotRun:
		return "(not run)"
	case ToolUnknown:
		return "(interrupted, outcome unknown)"
	case ToolTimedOut:
		return fmt.Sprintf("(stopped at its timeout after %s, output so far)", seconds)
	case ToolOutputLimit:
		return fmt.Sprintf("(stopped at the output limit after %s, output so far)", seconds)
	case ToolDeadline:
		return fmt.Sprintf("(stopped at the run deadline after %s, output so far)", seconds)
	}
	if result.Signal != "" {
		return fmt.Sprintf("(exit %d, killed by %s, %s)", result.ExitCode, result.Signal, seconds)
	}
	return fmt.Sprintf("(exit %d, %s)", result.ExitCode, seconds)
}

// modelCommandOutcome is the outcome the model reads. A minified excerpt names its transforms and sizes, and the file with the whole output or else how to get the exact output, so the model never mistakes the rewritten text for the bytes a later patch or sed must match.
func modelCommandOutcome(result Result) string {
	outcome := commandOutcome(result)
	if result.Status == ToolTimedOut {
		outcome = strings.TrimSuffix(outcome, ")") + timeoutAdvice + ")"
	}
	minified := result.Minified
	saved := ""
	if result.SavedOutput != "" {
		saved = "; " + SavedOutputNote + result.SavedOutput
	}
	if minified == nil || len(minified.Transforms) == 0 {
		return strings.TrimSuffix(outcome, ")") + saved + ")"
	}
	if saved == "" {
		saved = "; verbatim: true for the exact output"
	}
	names := make([]string, len(minified.Transforms))
	for index, transform := range minified.Transforms {
		names[index] = transform.Name
	}
	return fmt.Sprintf("%s, minified: %s; %s to %s%s)", strings.TrimSuffix(outcome, ")"), strings.Join(names, ", "), textutil.Size(int64(minified.Bytes)), textutil.Size(int64(minified.MinifiedBytes)), saved)
}

// timeoutAdvice tells the model how to give a command more time. Without it a model tends to run the same command again with the same timeout. Only the model reads it, because a person cannot set the argument.
const timeoutAdvice = "; if it needs longer, run it again with a higher timeout_seconds"

// SavedOutputNote introduces the file with the whole output, in a label or in the marker of a cut excerpt. It says how long the file exists, because the text stays in the conversation after the file is gone.
const SavedOutputNote = "whole output until this run ends: "

// block ends output with a newline, so the next label starts on its own line.
func block(text string) string {
	if text == "" || strings.HasSuffix(text, "\n") {
		return text
	}
	return text + "\n"
}
