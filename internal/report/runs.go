package report

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// runRow is one run of a conversation: who answered, how it ended, what it cost and how long it took. The token counters and the cost are those the completion summary showed when the run ended, so both views agree.
type runRow struct {
	// Conversation is where the run is stored, which for an inherited run is an ancestor.
	Conversation string `json:"conversation_id"`
	RunID        string `json:"run_id"`
	// Kind is prompt for a run that answered a message and compaction for one that only summarized the history, such as uio compact.
	Kind               string             `json:"kind"`
	Turn               int                `json:"turn"`
	Inherited          bool               `json:"inherited"`
	Model              string             `json:"model"`
	Effort             *string            `json:"effort"`
	Status             *string            `json:"status"`
	Cause              *string            `json:"cause"`
	Steps              int                `json:"steps"`
	ToolCalls          int                `json:"tool_calls"`
	FailedToolCalls    int                `json:"failed_tool_calls"`
	Usage              core.UsageReport   `json:"usage"`
	ReadShare          *float64           `json:"cache_read_share"`
	DurationMS         *int64             `json:"duration_ms"`
	ProviderRequestIDs []string           `json:"provider_request_ids"`
	Checks             []core.CheckResult `json:"checks,omitempty"`
	Answer             string             `json:"answer_preview"`
	footer             output.Footer
}

// runsView is the JSON form of one conversation that "history runs" compares.
type runsView struct {
	ID   string   `json:"id"`
	Name *string  `json:"name"`
	Runs []runRow `json:"runs"`
}

// answerWidth is how much of each run's final answer "history runs" shows, enough to tell answers apart without wrapping a terminal line.
const answerWidth = 80

// Runs compares the runs of several conversations, one table block per conversation. settings price subscription runs at their API equivalent, as the run summary does.
func (reporter Reporter) Runs(ctx context.Context, settings models.Catalog, conversations []store.Conversation) error {
	views := make([]runsView, 0, len(conversations))
	for _, conversation := range conversations {
		rows, err := reporter.conversationRuns(ctx, settings, conversation)
		if err != nil {
			return exitcode.With(core.ExitFailure, err)
		}
		views = append(views, runsView{ID: conversation.ID, Name: nullable(conversation.Name), Runs: rows})
	}
	return reporter.Write(struct {
		Conversations []runsView `json:"conversations"`
	}{views}, func() error { return reporter.printRuns(ctx, views) })
}

// conversationRuns lists the runs of one conversation in order, including those it inherits through a fork, with their stored timing.
func (reporter Reporter) conversationRuns(ctx context.Context, settings models.Catalog, conversation store.Conversation) ([]runRow, error) {
	conversationStore := reporter.Store
	events, nested, err := conversationStore.TreeEvents(ctx, conversation.ID)
	if err != nil {
		return nil, err
	}
	rows := collectRuns(events, nested, conversation.ID)
	ids := make([]string, len(rows))
	for index := range rows {
		ids[index] = rows[index].RunID
	}
	timings, err := conversationStore.Timings(ctx, ids)
	if err != nil {
		return nil, err
	}
	for index := range rows {
		row := &rows[index]
		row.Kind = "prompt"
		if timings.Runs[row.RunID].Intent == core.IntentCompaction {
			row.Kind = "compaction"
		}
		if timing, ok := timings.Runs[row.RunID]; ok && timing.FinishedMS != nil {
			duration := *timing.FinishedMS - timing.StartedMS
			row.DurationMS = &duration
			status := string(timing.Status)
			row.Status = &status
			if timing.Cause != "" {
				cause := string(timing.Cause)
				row.Cause = &cause
			}
		}
		// The request journal holds the usage of every request, including failed and interrupted ones, which is what the summary showed when the run ended.
		requests, err := conversationStore.Ledger(ctx, row.Conversation, row.RunID)
		if err != nil {
			return nil, err
		}
		row.Usage = reporter.Report(requests)
		provider, _, _ := strings.Cut(row.Model, "/")
		row.footer = output.Footer{Usage: row.Usage.Usage, Subscription: settings.Subscription(provider)}
		// The footer shows one price: what the run was billed, or for a subscription what it would cost at the API prices.
		row.footer.Cost, row.footer.Equivalent = row.Usage.Cost, row.Usage.Equivalent
		if row.footer.Subscription {
			row.footer.Cost = nil
		}
		row.ReadShare = usageShare(row.Usage.Usage)
		row.ProviderRequestIDs = timings.ProviderRequestIDs[row.RunID]
		if row.ProviderRequestIDs == nil {
			row.ProviderRequestIDs = []string{}
		}
		if reporter.Parent != nil {
			row.Conversation = conversation.ID
		}
		row.Answer = snippet(row.Answer, answerWidth)
	}
	return rows, nil
}

// collectRuns folds a conversation's events into one row per run. Subagent conversations are left out, as in the summary of their parent's run.
func collectRuns(events []core.Event, nested map[string]bool, id string) []runRow {
	var rows []runRow
	positions := map[string]int{}
	turnNumber := 0
	rowFor := func(event core.Event) *runRow {
		position, ok := positions[event.Run]
		if !ok {
			position = len(rows)
			positions[event.Run] = position
			rows = append(rows, runRow{Conversation: event.Conversation, RunID: event.Run, Inherited: event.Conversation != id})
		}
		return &rows[position]
	}
	for _, event := range events {
		if nested[event.Conversation] || event.Run == "" {
			continue
		}
		switch event.Kind {
		case core.EventRunStarted:
			var started struct{ Provider, Model, Effort string }
			if json.Unmarshal(event.Payload, &started) == nil {
				row := rowFor(event)
				row.Model, row.Effort = started.Provider+"/"+started.Model, nullable(started.Effort)
			}
		case core.EventUserMessage:
			turnNumber++
			rowFor(event).Turn = turnNumber
		case core.EventAssistantTurn:
			assistantTurn, err := event.Turn()
			if err != nil {
				continue
			}
			row := rowFor(event)
			row.Steps++
			row.ToolCalls += len(assistantTurn.Calls)
			if assistantTurn.Text != "" {
				row.Answer = assistantTurn.Text
			}
		case core.EventToolResult:
			if result, err := event.ToolResult(); err == nil && failedResult(result.Result) {
				rowFor(event).FailedToolCalls++
			}
		case core.EventRunFinished:
			var finished struct {
				CheckResults []core.CheckResult `json:"check_results"`
			}
			if json.Unmarshal(event.Payload, &finished) == nil && len(finished.CheckResults) > 0 {
				rowFor(event).Checks = finished.CheckResults
			}
		}
	}
	return rows
}

// failedResult is a call whose command did not run to a zero exit, the same rule the projection uses to mark a result as an error for the model.
func failedResult(result core.Result) bool {
	return result.ExitCode != 0 || result.Status != core.ToolCompleted && result.Status != core.ToolExited
}

// printRuns writes the text form of Runs.
func (reporter Reporter) printRuns(ctx context.Context, views []runsView) error {
	header := []string{"Turn", "Model", "Effort", "Status", "Time", "Steps", "Tools", "Failed", "Uncached", "Output", "Reasoning", "Cache read", "Cost", "Answer"}
	// One table for every block keeps the columns of all conversations aligned, so the same turn of two forks reads straight down.
	var cells [][]string
	for _, view := range views {
		cells = append(cells, header)
		for _, run := range view.Runs {
			footer := run.footer.Cells()
			turn := fmt.Sprint(run.Turn)
			if run.Kind == "compaction" {
				turn += " (compaction)"
			}
			if run.Inherited {
				turn += " (inherited)"
			}
			effort, status, duration := "default", "unfinished", "unknown"
			if run.Effort != nil {
				effort = *run.Effort
			}
			if run.Status != nil {
				status = *run.Status
			}
			if run.Cause != nil {
				status += " (" + *run.Cause + ")"
			}
			if run.DurationMS != nil {
				duration = output.Elapsed(time.Duration(*run.DurationMS) * time.Millisecond)
			}
			reasoning := "unknown"
			if run.Usage.Usage.Reasoning != nil {
				reasoning = output.CompactTokens(*run.Usage.Usage.Reasoning)
			}
			cells = append(cells, []string{turn, run.Model, effort, status, duration, fmt.Sprint(run.Steps), fmt.Sprint(run.ToolCalls), fmt.Sprint(run.FailedToolCalls), footer.Input, footer.Output, reasoning, footer.Cache, footer.Cost, run.Answer})
		}
	}
	lines := Table(cells)
	ids := make([]string, 0, len(views))
	if conversations, err := reporter.conversations(ctx); err == nil {
		for _, conversation := range conversations {
			ids = append(ids, conversation.ID)
		}
	}
	for _, view := range views {
		ids = append(ids, view.ID)
	}
	short := shortIDs(ids)
	for index, view := range views {
		if index > 0 {
			reporter.Presentation.Println("")
		}
		label := short[view.ID]
		if view.Name != nil {
			label = *view.Name + " (" + label + ")"
		}
		reporter.Presentation.Println(label)
		if len(view.Runs) == 0 {
			lines = lines[1:]
			reporter.Presentation.Println("No runs yet.")
			continue
		}
		reporter.Presentation.Println(lines[0])
		for rowIndex, line := range lines[1 : len(view.Runs)+1] {
			reporter.Presentation.Println(line)
			for _, check := range view.Runs[rowIndex].Checks {
				detail := fmt.Sprintf("  check %s: %s (%d %s", check.Command, check.Status, check.Attempts, Plural(check.Attempts, "attempt", "attempts"))
				if check.ExitCode != nil {
					detail += fmt.Sprintf(", exit %d", *check.ExitCode)
				}
				reporter.Presentation.Println(detail + ")")
			}
		}
		lines = lines[len(view.Runs)+1:]
	}
	return nil
}

// reasoningRow is the --reasoning JSON form of one completed request.
type reasoningRow struct {
	Conversation string           `json:"conversation_id"`
	RunID        string           `json:"run_id"`
	EventID      string           `json:"event_id"`
	Turn         int              `json:"turn"`
	Step         int              `json:"step"`
	Text         *string          `json:"reasoning"`
	Usage        core.UsageReport `json:"usage"`
}

// reasoningRows lists the stored reasoning of each completed request, numbered like the rows of --usage. requests holds the journal row of each request by its event, which has the reasoning token count.
func reasoningRows(events []core.Event, nested map[string]bool, requests map[int64]store.LedgerRequest, subscription func(string) bool) []reasoningRow {
	rows := []reasoningRow{}
	turnNumber, step := 0, 0
	for _, event := range events {
		if nested[event.Conversation] {
			continue
		}
		switch event.Kind {
		case core.EventUserMessage:
			turnNumber, step = turnNumber+1, 0
		case core.EventAssistantTurn:
			assistantTurn, err := event.Turn()
			if err != nil {
				continue
			}
			step++
			request := requests[event.ID]
			assistantTurn.Usage = request.Usage
			reasoning := projection.For(assistantTurn.Protocol).Reasoning(assistantTurn)
			rows = append(rows, reasoningRow{Conversation: event.Conversation, RunID: event.Run, EventID: event.Key, Turn: turnNumber, Step: step, Text: nullable(reasoning.Text), Usage: store.Report([]store.LedgerRequest{request}, subscription)})
		}
	}
	return rows
}

// reasoningLine is how history --reasoning shows a turn's reasoning: the stored text, or why there is none, with the token count when the provider reported one. A reported zero means the model answered without reasoning, which is not missing text.
func reasoningLine(reasoning projection.Reasoning) string {
	if reasoning.Text != "" {
		return "reasoning: " + reasoning.Text
	}
	if reasoning.Tokens != nil && *reasoning.Tokens == 0 {
		return "(no reasoning)"
	}
	if reasoning.Tokens != nil {
		return fmt.Sprintf("(reasoning not available, %s %s)", groupDigits(*reasoning.Tokens), Plural(int(*reasoning.Tokens), "token", "tokens"))
	}
	return "(reasoning not available)"
}

// runLookupJSON is the JSON form of "uio history --runs --run RUN_ID".
type runLookupJSON struct {
	RunID            string  `json:"run_id"`
	ConversationID   string  `json:"conversation_id"`
	ConversationName *string `json:"conversation_name"`
	Kind             string  `json:"kind"`
	Model            string  `json:"model"`
	Status           *string `json:"status"`
	Cause            *string `json:"cause"`
	OwnerAlive       *bool   `json:"owner_alive"`
	OwnerState       string  `json:"owner_state"`
	HasEnding        bool    `json:"has_ending"`
	HasAnswer        bool    `json:"has_answer"`
	RecoveryPending  *bool   `json:"recovery_pending"`
	FileCoverage     string  `json:"file_coverage"`
	StartedAtMS      *int64  `json:"started_at_ms"`
	FinishedAtMS     *int64  `json:"finished_at_ms"`
}

// RunLookup inspects one run read-only (never triggering recovery) and prints its owner liveness, ending, stored answer, pending recovery and file coverage.
func (reporter Reporter) RunLookup(ctx context.Context, runPrefix, conversationID string) error {
	if reporter.Store == nil {
		return exitcode.With(core.ExitUsage, fmt.Errorf("run %s was not found in existing storage", runPrefix))
	}
	scope := ""
	if reporter.Parent != nil {
		scope = reporter.Parent.Scope
	}
	info, err := reporter.Store.LookupRun(ctx, runPrefix, conversationID, scope)
	switch {
	case errors.Is(err, store.ErrAmbiguousRun):
		return exitcode.With(core.ExitUsage, err)
	case errors.Is(err, store.ErrNotFound):
		return exitcode.With(core.ExitUsage, fmt.Errorf("run %s was not found", runPrefix))
	case err != nil:
		return exitcode.With(core.ExitFailure, err)
	}
	payload := runLookupJSON{
		RunID:            info.RunID,
		ConversationID:   info.ConversationID,
		ConversationName: nullable(info.ConversationName),
		Kind:             info.Kind,
		Model:            info.Model,
		Status:           nullable(info.Status),
		Cause:            nullable(info.Cause),
		OwnerAlive:       info.OwnerAlive,
		OwnerState:       info.OwnerState,
		HasEnding:        info.HasEnding,
		HasAnswer:        info.HasAnswer,
		RecoveryPending:  info.RecoveryPending,
		FileCoverage:     info.FileCoverage,
		StartedAtMS:      info.StartedAtMS,
		FinishedAtMS:     info.FinishedAtMS,
	}
	return reporter.Write(payload, func() error {
		reporter.Presentation.Println("Run: " + info.RunID)
		conversation := info.ConversationID
		if info.ConversationName != "" {
			conversation += " (" + info.ConversationName + ")"
		}
		reporter.Presentation.Println("Conversation: " + conversation)
		reporter.Presentation.Println("Kind: " + info.Kind)
		reporter.Presentation.Println("Model: " + info.Model)
		status := "running"
		if info.Status != "" {
			status = info.Status
			if info.Cause != "" {
				status += " (" + info.Cause + ")"
			}
		} else if info.OwnerState == "dead" {
			status = "unfinished (owner dead)"
		} else if info.OwnerState == "unknown" {
			status = "unknown"
		}
		reporter.Presentation.Println("Status: " + status)
		reporter.Presentation.Println("Owner: " + info.OwnerState)
		reporter.Presentation.Println("Stored ending: " + yesNo(info.HasEnding))
		reporter.Presentation.Println("Stored answer: " + yesNo(info.HasAnswer))
		recovery := "unknown"
		if info.RecoveryPending != nil {
			recovery = yesNo(*info.RecoveryPending)
		}
		reporter.Presentation.Println("Recovery pending: " + recovery)
		reporter.Presentation.Println("File coverage: " + info.FileCoverage)
		return nil
	})
}

// yesNo renders a boolean as "yes" or "no" for human-readable diagnostic summaries.
func yesNo(value bool) string {
	if value {
		return "yes"
	}
	return "no"
}
