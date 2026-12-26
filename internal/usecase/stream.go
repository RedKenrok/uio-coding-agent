package usecase

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/report"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash/bashcall"
)

// streamObserver turns a run's progress into --json-stream events and passes every event on to the run's own observer, which keeps the notices, the response and the step count the final result needs. Events carry identifiers and outcomes, never raw commands or their output, because a consumer that logs the stream must not collect what the commands printed.
type streamObserver struct {
	core.Observer
	stream *output.Stream
	store  *store.Store
	run    string
	// structured is set for a run with --schema, whose answer is not final until it validates, so no answer text is streamed.
	structured bool
	// request counts model requests, so a text delta can be tied to the request whose turn later replaces it.
	request int
	// subagents holds the subagent runs already reported, and whether their end was reported too. mutex guards it and the poll state, because the poll looks from its own goroutine.
	subagents map[string]bool
	mutex     sync.Mutex
	// running counts the commands that started and have not finished; while it is above zero, stopPoll ends the timer that looks for subagents.
	running  int
	stopPoll func()
	// secrets holds credential environment variable values redacted from command labels.
	secrets []string
}

// subagentPoll is how often the stream looks for subagent runs while commands run. A subagent is a model run that takes seconds, so a slower look still reports it while it works, and each look is one small query.
const subagentPoll = time.Second

// newStreamObserver starts the stream of an admitted run: it emits run.started, cancels the run when the reader goes away and stops waiting for a slow reader once the run is canceled.
func newStreamObserver(ctx context.Context, cancel func(), dependencies Dependencies, run core.Run, model, retryOf string, structured bool, credentialEnvNames []string, observer core.Observer) (*streamObserver, func() bool) {
	stream := dependencies.Stream
	stream.OnBroken(cancel)
	stop := context.AfterFunc(ctx, stream.Hurry)
	fields := map[string]any{"conversation_id": run.Conversation, "model": model}
	if retryOf != "" {
		fields["retry_of"] = retryOf
	}
	stream.Started(run.ID, fields)
	var secrets []string
	for _, name := range credentialEnvNames {
		if value := os.Getenv(name); value != "" {
			secrets = append(secrets, value)
		}
	}
	return &streamObserver{Observer: observer, stream: stream, store: dependencies.Store, run: run.ID, structured: structured, subagents: map[string]bool{}, secrets: secrets}, stop
}

// Ready starts a new model request. Text deltas that arrived since the previous request.started without a turn.finished belong to a request the run sent again, and a consumer drops them.
func (observer *streamObserver) Ready() {
	observer.request++
	observer.Observer.Ready()
	observer.stream.Emit("request.started", map[string]any{"request": observer.request})
}

// Text streams answer text as it arrives. It is provisional: turn.finished carries the stored text that replaces it. A run with a schema streams none, because a candidate answer may still fail validation.
func (observer *streamObserver) Text(delta string) {
	observer.Observer.Text(delta)
	if !observer.structured {
		observer.stream.Emit("text.delta", map[string]any{"request": observer.request, "text": delta, "provisional": true})
	}
}

// Turn reports a completed turn. The final answer of a run with a schema is left out, because only a validated answer may be shown, and the terminal result holds it as output.
func (observer *streamObserver) Turn(text string, final bool) error {
	err := observer.Observer.Turn(text, final)
	fields := map[string]any{"request": observer.request, "final": final}
	if !observer.structured || !final {
		fields["text"] = text
	}
	observer.stream.Emit("turn.finished", fields)
	return err
}

// commandFields identifies a command of a call. The command text is not included, because it can hold paths and secrets a stream consumer should not log by default.
func commandFields(command core.Command) map[string]any {
	return map[string]any{"command_id": fmt.Sprintf("%s:%d", command.Call.ID, command.Index), "call_id": command.Call.ID, "index": command.Index, "count": command.Count}
}

// envAssignmentPattern matches a leading shell environment assignment such as FOO=bar.
var envAssignmentPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// redirectionPattern matches a leading shell redirection token such as >file or 2>&1.
var redirectionPattern = regexp.MustCompile(`^[0-9]*(>>|>\||>&|&>>|&>|>|<&|<)`)

// leadingShellWords tokenizes the first simple command on line into unquoted words, stopping at control operators so arguments or secrets after the command name never need full shell parsing.
func leadingShellWords(line string) []string {
	var words []string
	var current strings.Builder
	inWord := false
	quote := byte(0)
	flush := func() {
		if inWord {
			words = append(words, current.String())
			current.Reset()
			inWord = false
		}
	}
	for index := 0; index < len(line); index++ {
		ch := line[index]
		if quote != 0 {
			if ch == quote {
				quote = 0
				continue
			}
			if quote == '"' && ch == '\\' && index+1 < len(line) {
				index++
				current.WriteByte(line[index])
				continue
			}
			current.WriteByte(ch)
			continue
		}
		switch ch {
		case ' ', '\t':
			flush()
		case ';', '|', '&', '(', ')':
			flush()
			return words
		case '\'', '"':
			quote = ch
			inWord = true
		case '\\':
			if index+1 < len(line) {
				index++
				current.WriteByte(line[index])
				inWord = true
			}
		default:
			current.WriteByte(ch)
			inWord = true
		}
	}
	flush()
	return words
}

// commandLabel extracts the redacted program label for command.started: "apply_patch" for patches, "uio" for built-in uio invocations, or the command's first executable word without arguments.
func commandLabel(command core.Command, secrets ...string) string {
	if bashcall.IsPatchTool(command.Call.Name) {
		return "apply_patch"
	}
	firstLine := ""
	for line := range strings.Lines(strings.ReplaceAll(command.Text, "\r\n", "\n")) {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			firstLine = trimmed
			break
		}
	}
	if firstLine == "" {
		if command.Call.Name != "" && !bashcall.RunsInBash(command.Call.Name) {
			return textutil.Clean(textutil.Redact(command.Call.Name, secrets...))
		}
		return ""
	}
	if strings.HasPrefix(firstLine, "*** Begin Patch") || strings.HasPrefix(firstLine, "*** Update File:") || strings.HasPrefix(firstLine, "*** Add File:") || strings.HasPrefix(firstLine, "*** Delete File:") {
		return "apply_patch"
	}
	words := leadingShellWords(firstLine)
	for len(words) > 0 {
		if envAssignmentPattern.MatchString(words[0]) {
			words = words[1:]
			continue
		}
		if operator := redirectionPattern.FindString(words[0]); operator != "" {
			if operator == words[0] && len(words) > 1 {
				words = words[1:]
			}
			words = words[1:]
			continue
		}
		break
	}
	if len(words) == 0 {
		return ""
	}
	word := words[0]
	label := word
	if !strings.Contains(word, "://") {
		label = filepath.Base(word)
	}
	if label == "apply_patch" || label == "applypatch" {
		return "apply_patch"
	}
	if label == "uio" {
		if len(words) > 1 && (words[1] == "apply_patch" || words[1] == "applypatch") {
			return "apply_patch"
		}
		return "uio"
	}
	return textutil.Clean(textutil.Redact(label, secrets...))
}

// ToolStarted reports a command as it launches.
func (observer *streamObserver) ToolStarted(command core.Command) {
	observer.Observer.ToolStarted(command)
	fields := commandFields(command)
	fields["label"] = commandLabel(command, observer.secrets...)
	observer.stream.Emit("command.started", fields)
	observer.mutex.Lock()
	defer observer.mutex.Unlock()
	observer.running++
	if observer.running == 1 {
		ticker := time.NewTicker(subagentPoll)
		done := make(chan struct{})
		observer.stopPoll = func() {
			ticker.Stop()
			close(done)
		}
		go func() {
			for {
				select {
				case <-done:
					return
				case <-ticker.C:
					observer.subagentEvents()
				}
			}
		}()
	}
}

// ToolFinished reports how a command ended, then any subagent activity it caused. A command that could not run has the status not_run.
func (observer *streamObserver) ToolFinished(finished core.Finished, err error) {
	observer.Observer.ToolFinished(finished, err)
	fields := commandFields(finished.Command)
	if err != nil {
		fields["status"] = "not_run"
	} else {
		result := finished.Result
		fields["status"], fields["exit_code"], fields["duration_ms"], fields["bytes"] = result.Status, result.ExitCode, result.DurationMS, result.Bytes
		if result.Signal != "" {
			fields["signal"] = result.Signal
		}
	}
	observer.stream.Emit("command.finished", fields)
	observer.mutex.Lock()
	if observer.running > 0 {
		observer.running--
		if observer.running == 0 {
			observer.endPollLocked()
		}
	}
	observer.mutex.Unlock()
	observer.subagentEvents()
}

// endPollLocked stops the subagent poll, if it runs. It is called with the mutex held.
func (observer *streamObserver) endPollLocked() {
	if observer.stopPoll != nil {
		observer.stopPoll()
		observer.stopPoll = nil
	}
}

// finishSubagents stops the poll and reports the subagent activity since the last look. The run calls it once its loop has ended, before the terminal record, so a command that never reported its end cannot leave the poll running.
func (observer *streamObserver) finishSubagents() {
	observer.mutex.Lock()
	observer.running = 0
	observer.endPollLocked()
	observer.mutex.Unlock()
	observer.subagentEvents()
}

// Compacting reports that a summary request starts.
func (observer *streamObserver) Compacting() {
	observer.Observer.Compacting()
	observer.stream.Emit("compaction.started", nil)
}

// Compacted reports a completed compaction.
func (observer *streamObserver) Compacted(compaction core.Compaction) {
	observer.Observer.Compacted(compaction)
	observer.stream.Emit("compaction.finished", map[string]any{"event_id": compaction.EventID, "cause": compaction.Cause, "estimate_before": compaction.EstimateBefore, "estimate_after": compaction.EstimateAfter})
}

// Usage reports the usage of a model turn once it is stored.
func (observer *streamObserver) Usage(usage core.Usage) {
	if inner, ok := observer.Observer.(core.UsageObserver); ok {
		inner.Usage(usage)
	}
	observer.stream.Emit("usage", map[string]any{"request": observer.request, "usage": usage})
}

// check reports the outcome of one project check or hook.
func (observer *streamObserver) check(result core.CheckResult) {
	if result.Hook != "" {
		observer.stream.Emit("hook.finished", map[string]any{"hook": result.Hook, "command": result.Command, "status": result.Status, "attempts": result.Attempts, "exit_code": result.ExitCode})
		return
	}
	observer.stream.Emit("check.finished", map[string]any{"command": result.Command, "status": result.Status, "attempts": result.Attempts, "exit_code": result.ExitCode})
}

// subagentEvents reports subagent runs that started or ended since the last look. Subagents run in their own processes, so the stream learns of them from their stored runs: every subagentPoll while commands run, and at each command boundary. Their output is never copied into the stream. A failed read only skips these optional events.
func (observer *streamObserver) subagentEvents() {
	observer.mutex.Lock()
	defer observer.mutex.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	runs, err := observer.store.SubagentRuns(ctx, observer.run)
	if err != nil {
		return
	}
	for _, run := range runs {
		ended, seen := observer.subagents[run.Run]
		if !seen {
			observer.stream.Emit("subagent.started", map[string]any{"subagent_run_id": run.Run, "conversation_id": run.Conversation, "name": run.Name})
		}
		if run.Status != "" && !ended {
			fields := map[string]any{"subagent_run_id": run.Run, "status": run.Status}
			if run.Cause != "" {
				fields["cause"] = run.Cause
			}
			observer.stream.Emit("subagent.finished", fields)
		}
		observer.subagents[run.Run] = run.Status != ""
	}
}

// finishStream writes the terminal run.finished record: the exit code and the same object --json prints.
func finishStream(stream *output.Stream, code int, envelope runEnvelope) error {
	encoded, err := report.Versioned(envelope)
	if err != nil {
		return err
	}
	return stream.Finish("run.finished", map[string]any{"exit_code": code, "result": json.RawMessage(encoded)})
}
