package report

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash/bashcall"
)

// History shows the conversation with its subagents. view selects what: "" for the turns, "events" for every stored event, "usage" for one row per model request and "reasoning" for the turns with their stored reasoning. includeSettings expands each user message's shared settings snapshot instead of leaving only its settings_digest.
func (reporter Reporter) History(ctx context.Context, conversation store.Conversation, view string, includeSettings bool) error {
	events, nested, err := reporter.Store.TreeEventsWithSettings(ctx, conversation.ID, includeSettings)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	var timings store.Timings
	if view == "usage" || view == "reasoning" {
		if timings, err = reporter.Store.Timings(ctx, runIDs(events, nested)); err != nil {
			return exitcode.With(core.ExitFailure, err)
		}
	}
	switch view {
	case "usage":
		rows := requestUsage(events, nested, timings, reporter.Subscription)
		return reporter.Write(requestsResult[usageRow]{rows}, func() error { return printUsage(reporter.Presentation, rows) })
	case "reasoning":
		if reporter.JSON {
			rows := reasoningRows(events, nested, timings.Requests, reporter.Subscription)
			if reporter.Parent != nil {
				for index := range rows {
					rows[index].Conversation = conversation.ID
				}
			}
			return reporter.Write(requestsResult[reasoningRow]{rows}, nil)
		}
	}
	files := map[string]store.FileRun{}
	runs, err := reporter.Store.FileRuns(ctx, conversation.ID)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	for _, run := range runs {
		files[run.RunID] = run
	}
	views := make([]eventView, len(events))
	for index, event := range events {
		views[index] = eventView{EventID: event.Key, Conversation: event.Conversation, RunID: nullable(event.Run), Kind: event.Kind, CallID: nullable(event.Call), Payload: event.Payload}
	}
	return reporter.Write(struct {
		Events []eventView `json:"events"`
	}{views}, func() error {
		return printHistory(reporter.Presentation, view, conversation, events, nested, files, timings.Requests)
	})
}

// eventView is the JSON form of one stored event. RunID is null for an event outside a run and CallID for an event of no tool call.
type eventView struct {
	EventID      string          `json:"event_id"`
	Conversation string          `json:"conversation_id"`
	RunID        *string         `json:"run_id"`
	Kind         core.EventKind  `json:"kind"`
	CallID       *string         `json:"call_id"`
	Payload      json.RawMessage `json:"payload"`
}

// requestsResult is the JSON result of the history views that list one row per model request.
type requestsResult[Row any] struct {
	Requests []Row `json:"requests"`
}

// historyPrinter shows turns separated by blank lines, with each run of tool calls as one "> command" / "< result" block, the way a live run shows them.
type historyPrinter struct {
	presentation *output.Presentation
	commands     map[string][]string
	calls        []output.ToolCall
	written      bool
	// files are the file records of the conversation's runs, which the end of each run shows.
	files map[string]store.FileRun
	// short maps each listed event key to its shortest unique prefix. Every event of the conversation is listed, so the prefix also selects one event for "uio fork --at".
	short map[string]string
}

// gap separates the next block from what was written before it with one blank line.
func (printer *historyPrinter) gap() {
	if printer.written {
		printer.presentation.Println("")
	}
	printer.written = true
}

// flush writes the pending tool calls as one block, so consecutive calls read together.
func (printer *historyPrinter) flush() error {
	if len(printer.calls) == 0 {
		return nil
	}
	printer.gap()
	err := printer.presentation.PrintToolBlock(printer.calls)
	printer.calls = nil
	return err
}

// printHistory writes the text form of a history in the given view. requests holds the journal row of each request by its event, from which the reasoning view takes the token counts.
func printHistory(presentation *output.Presentation, view string, conversation store.Conversation, events []core.Event, nested map[string]bool, files map[string]store.FileRun, requests map[int64]store.LedgerRequest) error {
	keys := make([]string, 0, len(events))
	for _, event := range events {
		keys = append(keys, event.Key)
	}
	printer := &historyPrinter{presentation: presentation, commands: map[string][]string{}, files: files, short: shortIDs(keys)}
	lastConversation := conversation.ID
	for _, event := range events {
		if event.Conversation != lastConversation && nested[event.Conversation] {
			if err := printer.flush(); err != nil {
				return err
			}
			printer.gap()
			presentation.Println("subagent " + event.Conversation + ":")
			printer.written = false
		}
		lastConversation = event.Conversation
		if view == "events" {
			presentation.Println(fmt.Sprintf("%s %s %s", printer.short[event.Key], event.Kind, event.Payload))
			continue
		}
		text, err := printer.eventText(event)
		if err != nil {
			return err
		}
		if view == "reasoning" && event.Kind == core.EventAssistantTurn {
			// The reasoning leads its answer and tool calls without a blank line between, so each pair reads as one turn.
			if err := printer.flush(); err != nil {
				return err
			}
			printer.gap()
			turn, err := event.Turn()
			if err != nil {
				return err
			}
			turn.Usage = requests[event.ID].Usage
			presentation.PrintMetadata(reasoningLine(projection.For(turn.Protocol).Reasoning(turn)))
			if text != "" {
				presentation.Println(text)
			}
			continue
		}
		if text == "" {
			continue
		}
		if err := printer.flush(); err != nil {
			return err
		}
		printer.gap()
		presentation.Println(text)
	}
	return printer.flush()
}

// eventText returns the line an event shows as, or "" for events that only add to the pending tool block or are not shown.
func (printer *historyPrinter) eventText(event core.Event) (string, error) {
	switch event.Kind {
	case core.EventToolResult:
		result, err := event.ToolResult()
		if err == nil {
			printer.addResult(result)
		}
		return "", err
	case core.EventNotice:
		var notice core.Notice
		if err := json.Unmarshal(event.Payload, &notice); err != nil {
			return "", err
		}
		return printer.noticeText(notice), nil
	case core.EventUserMessage:
		var message store.Message
		if err := json.Unmarshal(event.Payload, &message); err != nil {
			return "", err
		}
		line := "user: " + message.Instruction
		// Text attachments are long and the user has them; an image is named, so the history shows what the model saw without its bytes.
		for _, attachment := range message.Attachments {
			if attachment.Media != nil {
				line += "\n[" + attachment.Media.Kind() + " " + strings.TrimSuffix(attachment.Name, " (untrusted data)") + ", " + attachment.Media.Describe() + "]"
			}
		}
		return line, nil
	case core.EventContextCompacted:
		return compactionLine(event, printer.short)
	case core.EventAssistantTurn:
		turn, err := event.Turn()
		if err != nil {
			return "", err
		}
		for _, call := range turn.Calls {
			printer.commands[call.ID] = bashcall.Commands(call)
		}
		if turn.Text == "" {
			return "", nil
		}
		return "assistant: " + turn.Text, nil
	case core.EventProjectionReset:
		return string(event.Kind) + ": " + string(event.Payload), nil
	case core.EventRunFinished:
		var finished struct {
			Check *core.CheckReport  `json:"check"`
			Hooks []core.CheckResult `json:"hook_results"`
		}
		if err := json.Unmarshal(event.Payload, &finished); err != nil {
			return "", err
		}
		lines := filesLine(printer.files[event.Run])
		if check := limitCheckLine(finished.Check); check != "" {
			lines = strings.TrimPrefix(lines+"\n"+check, "\n")
		}
		for _, hook := range finished.Hooks {
			lines = strings.TrimPrefix(lines+"\n"+hookLine(hook), "\n")
		}
		return lines, nil
	}
	return "", nil
}

// noticeText returns the line a notice shows as. Late results join the pending tool block instead, and a reason this build does not know shows its text, which is what the model read.
func (printer *historyPrinter) noticeText(notice core.Notice) string {
	switch notice.Reason {
	case core.NoticeLateResults:
		for _, result := range notice.Calls {
			printer.addResult(result)
		}
		return ""
	case core.NoticeSchemaCorrection:
		return "[schema: the answer did not match; asked again]"
	case core.NoticeResponseLoop:
		return "[loop: the response repeated itself and was discarded]"
	case core.NoticeCheckFailed:
		if notice.Hook != "" {
			return fmt.Sprintf("[hook %s: %s %s; the model continued]", notice.Hook, notice.Command, notice.Outcome)
		}
		return fmt.Sprintf("[check: %s %s; the model continued]", notice.Command, notice.Outcome)
	case core.NoticeProjectChanged:
		first, _, _ := strings.Cut(notice.Text, "\n")
		return "[" + first + "]"
	}
	return string(notice.Reason) + ": " + notice.Text
}

// limitCheckLine shows the result of the checks that ran after a limit stopped the run, or "" when none ran.
func limitCheckLine(check *core.CheckReport) string {
	switch {
	case check == nil:
		return ""
	case check.Passed:
		return "[checks after the limit: passed]"
	}
	return "[check after the limit: " + check.Command + " " + check.Outcome + "]"
}

// hookLine shows the last outcome of one hook that ran, so the history says what ran besides the model's commands.
func hookLine(hook core.CheckResult) string {
	line := fmt.Sprintf("[hook %s: %s %s", hook.Hook, hook.Command, hook.Status)
	if hook.ExitCode != nil && *hook.ExitCode != 0 {
		line += fmt.Sprintf(" with exit %d", *hook.ExitCode)
	}
	return line + "]"
}

// historyFiles is the most changed files the history names after a run; the rest are counted.
const historyFiles = 5

// filesLine shows the files a run changed, and whether the run is undone, or "" when it changed none.
func filesLine(run store.FileRun) string {
	if len(run.Changes) == 0 {
		return ""
	}
	var names []string
	for _, change := range run.Changes[:min(historyFiles, len(run.Changes))] {
		names = append(names, change.Path+" "+change.Status)
	}
	line := "[files: " + strings.Join(names, ", ")
	if extra := len(run.Changes) - historyFiles; extra > 0 {
		line += fmt.Sprintf(" and %d more", extra)
	}
	if run.Undone {
		line += "; undone"
	} else if len(run.UndoGroups) > 0 {
		line += "; partially undone"
	}
	return line + "]"
}

// addResult adds one line pair per delivered command, in the order the model received them. Commands still running at delivery appear when a later note delivers them. History shows each command's size rather than its line count, because the delivery stores the outputs only as one labeled text.
func (printer *historyPrinter) addResult(result core.ToolResultEvent) {
	texts := printer.commands[result.CallID]
	if len(result.Commands) == 0 {
		printer.calls = append(printer.calls, output.ToolCall{Command: strings.Join(texts, " & "), Result: result.Result})
		return
	}
	for _, command := range result.Commands {
		if command.Running {
			continue
		}
		text := command.Label
		if command.Index < len(texts) {
			text = texts[command.Index]
			if len(texts) > 1 {
				text = fmt.Sprintf("[%d/%d] %s", command.Index+1, len(texts), text)
			}
		}
		printer.calls = append(printer.calls, output.ToolCall{Command: text, Result: core.Result{Status: command.Status, ExitCode: command.ExitCode, Bytes: command.Bytes, DurationMS: command.DurationMS}})
	}
}

// runIDs lists the runs whose events a history shows, in order, without subagents.
func runIDs(events []core.Event, nested map[string]bool) []string {
	var ids []string
	seen := map[string]bool{}
	for _, event := range events {
		if event.Run != "" && !nested[event.Conversation] && !seen[event.Run] {
			seen[event.Run] = true
			ids = append(ids, event.Run)
		}
	}
	return ids
}

// compactionLine shows a compaction marker as one line, with event keys shortened by short where it holds them. The summary itself stays in the event, which history events prints.
func compactionLine(event core.Event, short map[string]string) (string, error) {
	var compacted store.Compacted
	if err := json.Unmarshal(event.Payload, &compacted); err != nil {
		return "", err
	}
	shortened := func(key string) string {
		if prefix, found := short[key]; found {
			return prefix
		}
		return key
	}
	line := "[compacted: summarized through event " + shortened(compacted.Through)
	if compacted.TailFrom != "" {
		line += ", kept from event " + shortened(compacted.TailFrom)
	}
	switch {
	case compacted.Cause == core.CompactRequestedCause:
		line += ", with the agent's own summary"
	case len(compacted.Checkpoint) > 0:
		line += ", with the provider's compaction"
	case compacted.CheckpointReason != "":
		line += ", without the provider's compaction: " + compacted.CheckpointReason
	}
	return line + "]", nil
}
