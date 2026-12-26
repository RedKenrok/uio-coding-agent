package report

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// conversationView is the JSON form of one conversation, as list and status show it. Name, ParentID and WorkDir are null when unset.
type conversationView struct {
	ID         string  `json:"id"`
	Name       *string `json:"name"`
	Origin     string  `json:"origin"`
	ParentID   *string `json:"parent_id"`
	WorkDir    *string `json:"work_dir"`
	LastActive int64   `json:"last_active_at_ms"`
}

// viewOf converts a stored conversation into its JSON form.
func viewOf(conversation store.Conversation) conversationView {
	return conversationView{ID: conversation.ID, Name: nullable(conversation.Name), Origin: conversation.Origin, ParentID: nullable(conversation.ParentID), WorkDir: nullable(conversation.WorkDir), LastActive: conversation.LastActive}
}

// InstructionStatus describes whether one captured AGENTS.md file on disk still matches what the conversation uses, without exposing its text.
type InstructionStatus struct {
	Path  string `json:"path"`
	Scope string `json:"scope,omitempty"`
	State string `json:"state"`
}

// statusView is the JSON form of "uio status". Model, Effort, LastRunID and LastRunUsage are null for a conversation without a run.
type statusView struct {
	conversationView
	Model        *string           `json:"model"`
	Effort       *string           `json:"effort"`
	Usage        core.UsageReport  `json:"usage"`
	LastRunID    *string           `json:"last_run_id"`
	LastRunUsage *core.UsageReport `json:"last_run_usage"`
	// Sandbox is the shell sandbox that the next prompt from this directory gets.
	Sandbox sandbox.State `json:"sandbox"`
	// Instructions reports each captured instruction file as unchanged, changed, missing or unreadable, without showing its text.
	Instructions []InstructionStatus `json:"instructions,omitempty"`
	// Context is the estimated context usage of the next request, including files and instruction sources when requested with --files or --instructions.
	Context *ContextReport `json:"context,omitempty"`
	// Undo is the run that uio undo would restore next, or nil when there is none.
	Undo *undoStatus `json:"undo"`
	// Cleanup is when automatic cleanup may remove the conversation and what waits for uio cleanup, or nil when it could not be read.
	Cleanup *CleanupStatus `json:"cleanup"`
	// Start holds the settings that flags chose when the conversation started, and Subagents the subagent model and effort that a flag chose, or nil when no flag did.
	Start     []core.StartValue    `json:"conversation_start"`
	Subagents *store.SubagentFlags `json:"subagents"`
}

// CleanupStatus is the cleanup part of uio status. EligibleAtMS is when the age rules first allow automatic cleanup to remove the conversation, null for a subagent's conversation, which goes with its root. Eligible is not removed: KeptBy names the protection that keeps it now, such as "attached", and a pass removes it only when one runs. The deferred and crowded counts are storage of every conversation that only an explicit uio cleanup reclaims.
type CleanupStatus struct {
	EligibleAtMS          *int64  `json:"eligible_at_ms"`
	KeptBy                *string `json:"kept_by"`
	DeferredConversations int     `json:"deferred_conversations"`
	DeferredBytes         int64   `json:"deferred_bytes"`
	CrowdedSnapshotStores int     `json:"crowded_snapshot_stores"`
}

// statusResult is the JSON result of "uio status": the conversation, or null when no conversation is attached.
type statusResult struct {
	Conversation *statusView `json:"conversation"`
}

// NoConversation is the status result without an attached conversation.
var NoConversation = statusResult{}

// undoStatus names the run that uio undo would restore next and how many files it changed.
type undoStatus struct {
	RunID     string `json:"run_id"`
	FileCount int    `json:"file_count"`
	// Uncertainty holds the reasons of store.RestoreAssessment, the same ones that diff and undo report. With any reason, undo needs --run and --force.
	Uncertainty []string `json:"uncertainty"`
}

// Status shows the conversation, its context usage and cost. instructions reports each captured AGENTS.md file's state on disk without showing its text. detailContext prints the full context breakdown, attachments and instruction sources (for --files and --instructions). hint, when set, follows the text form and tells the reader what to do next; the JSON form leaves it out.
func (reporter Reporter) Status(ctx context.Context, conversation store.Conversation, shell sandbox.State, instructions []InstructionStatus, contextReport *ContextReport, detailContext bool, cleanup *CleanupStatus, hint string) error {
	view, err := reporter.conversationStatus(ctx, conversation)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	view.Sandbox, view.Instructions, view.Context, view.Cleanup = shell, instructions, contextReport, cleanup
	return reporter.Write(statusResult{&view}, func() error {
		ids := []string{conversation.ID}
		conversations, err := reporter.conversations(ctx)
		if err != nil {
			return err
		}
		for _, other := range conversations {
			ids = append(ids, other.ID)
		}
		reporter.Presentation.Println(strings.Join(statusLines(view, shortIDs(ids)[conversation.ID]), "\n"))
		if detailContext && view.Context != nil {
			reporter.Presentation.Println("")
			_ = reporter.Presentation.Print(ContextText(*view.Context))
		}
		if hint != "" {
			reporter.Presentation.Println(hint)
		}
		return nil
	})
}

// conversationStatus gathers the model choice, usage and cost that status shows.
func (reporter Reporter) conversationStatus(ctx context.Context, conversation store.Conversation) (statusView, error) {
	conversationStore := reporter.Store
	if reporter.Parent != nil && conversation.Origin == "fork" {
		conversation.ParentID = ""
	}
	view := statusView{conversationView: viewOf(conversation)}
	model, effort, err := conversationStore.Choice(ctx, conversation.ID)
	if err != nil {
		return view, err
	}
	view.Model, view.Effort = nullable(model), nullable(effort)
	carried, err := conversationStore.Carried(ctx, conversation.ID)
	if err != nil {
		return view, err
	}
	// The values are what the user typed, so they can hold anything.
	view.Start, view.Subagents = core.RedactedStartValues(carried.Start), carried.Subagents
	requests, err := conversationStore.Ledger(ctx, conversation.ID, "")
	if err != nil {
		return view, err
	}
	view.Usage = reporter.Report(requests)
	lastRun, err := conversationStore.LatestRun(ctx, conversation.ID)
	if err != nil {
		return view, err
	}
	if lastRun != "" {
		view.LastRunID = &lastRun
		runRequests, err := conversationStore.Ledger(ctx, conversation.ID, lastRun)
		if err != nil {
			return view, err
		}
		usage := reporter.Report(runRequests)
		view.LastRunUsage = &usage
	}
	runs, err := conversationStore.FileRuns(ctx, conversation.ID)
	for index := len(runs) - 1; index >= 0 && err == nil; index-- {
		if run := runs[index]; !run.Undone && len(run.Changes) > 0 {
			var assessment store.RestoreAssessment
			assessment, err = conversationStore.AssessRun(ctx, run)
			view.Undo = &undoStatus{RunID: run.RunID, FileCount: len(run.Changes) - len(run.UndoGroups), Uncertainty: assessment.Reasons()}
			break
		}
	}
	return view, err
}

// statusLines is the text form of status: first what the conversation is, then how much it used, then what undo restores, and last what surrounds it and rarely changes. The lines give facts only, because docs/conversations.md explains them. short is the conversation's short ID among the live conversations.
func statusLines(view statusView, short string) []string {
	name, directory, model, effort := "(unnamed)", "set by the first prompt", "", "provider default"
	if view.Name != nil {
		name = *view.Name
	}
	if view.WorkDir != nil {
		directory = *view.WorkDir
	}
	if view.Model != nil {
		model = *view.Model
	}
	if view.Effort != nil {
		effort = *view.Effort
	}
	lines := []string{
		fmt.Sprintf("Conversation: %s (%s)", name, short),
		"Directory: " + directory,
		fmt.Sprintf("Model: %s, effort: %s", model, effort),
	}
	if view.Subagents != nil {
		lines = append(lines, "Subagents: "+subagentLine(*view.Subagents))
	}
	if len(view.Start) > 0 {
		arguments := make([]string, 0, len(view.Start))
		for _, value := range view.Start {
			arguments = append(arguments, value.Argument())
		}
		lines = append(lines, "Started with: "+strings.Join(arguments, " "))
	}
	if view.Context != nil {
		used := "~" + groupDigits(view.Context.Input)
		if window := view.Context.Window; window != nil {
			used += fmt.Sprintf(" of %s tokens (%.1f%%)", groupDigits(*window), float64(view.Context.Input)/float64(*window)*100)
		} else {
			used += " tokens"
		}
		lines = append(lines, "Context: "+used)
	}
	lines = append(lines, "Tokens: "+tokenLine(view.Usage.Usage))
	if view.LastRunUsage == nil {
		lines = append(lines, "Last run: none yet")
	} else {
		lines = append(lines, "Last run: "+tokenLine(view.LastRunUsage.Usage))
	}
	if cost := view.Usage.Cost; cost != nil && *cost > 0 {
		text := fmt.Sprintf("$%.4f", *cost)
		if *cost < 0.0001 {
			text = "under $0.0001"
		}
		lines = append(lines, "Estimated cost: "+partial(text, view.Usage.Unpriced(false), true, "unpriced"))
	}
	if equivalent := view.Usage.Equivalent; equivalent != nil && *equivalent > 0 {
		lines = append(lines, "API-equivalent cost: "+partial(fmt.Sprintf("~$%.4f", *equivalent), view.Usage.Unpriced(true), true, "unpriced"))
	}
	if undo := view.Undo; undo != nil {
		line := fmt.Sprintf("Undo: run %s, %d %s", undo.RunID[:min(12, len(undo.RunID))], undo.FileCount, Plural(undo.FileCount, "file", "files"))
		if len(undo.Uncertainty) > 0 {
			line += ", needs --run and --force"
		}
		lines = append(lines, line)
	}
	if len(view.Instructions) > 0 {
		parts := make([]string, 0, len(view.Instructions))
		for _, item := range view.Instructions {
			parts = append(parts, fmt.Sprintf("%s (%s)", item.Path, item.State))
		}
		lines = append(lines, "Instructions: "+strings.Join(parts, ", "))
	}
	lines = append(lines, "Sandbox: "+view.Sandbox.Short())
	return append(lines, cleanupLines(view.Cleanup)...)
}

// subagentLine words the subagent model and effort that a flag chose. A part that no flag chose follows the settings, so it is left out.
func subagentLine(chosen store.SubagentFlags) string {
	var parts []string
	if chosen.Model != nil {
		model := *chosen.Model
		if model == "" {
			model = "the main model"
		}
		parts = append(parts, textutil.Clean(model))
	}
	if chosen.Effort != nil {
		effort := *chosen.Effort
		if effort == "" {
			effort = "provider default"
		}
		parts = append(parts, "effort: "+textutil.Clean(effort))
	}
	return strings.Join(parts, ", ")
}

// keptWords words a protection reason of CleanupStatus for the text form.
var keptWords = map[string]string{
	"running":  "unfinished prompt",
	"attached": "attached to a running shell",
	"subagent": "linked to a subagent run",
	"fork":     "read by a fork or summary",
}

// cleanupLines is the text form of the cleanup status: the date automatic cleanup may remove the conversation, and storage that waits for uio cleanup.
func cleanupLines(cleanup *CleanupStatus) []string {
	if cleanup == nil {
		return nil
	}
	var lines []string
	if cleanup.EligibleAtMS != nil {
		line := "Cleanup: from " + time.UnixMilli(*cleanup.EligibleAtMS).Format("2006-01-02 15:04")
		if cleanup.KeptBy != nil {
			line += " (kept: " + keptWords[*cleanup.KeptBy] + ")"
		}
		lines = append(lines, line)
	}
	var waiting []string
	if count := cleanup.DeferredConversations; count > 0 {
		waiting = append(waiting, fmt.Sprintf("%d large %s (%s)", count, Plural(count, "conversation", "conversations"), textutil.Size(cleanup.DeferredBytes)))
	}
	if count := cleanup.CrowdedSnapshotStores; count > 0 {
		waiting = append(waiting, fmt.Sprintf("%d crowded file snapshot %s", count, Plural(count, "store", "stores")))
	}
	if len(waiting) > 0 {
		lines = append(lines, "Storage: "+strings.Join(waiting, " and ")+" wait for uio cleanup")
	}
	return lines
}

// tokenLine writes a usage total as input and output tokens, or says it is unknown.
func tokenLine(usage core.Usage) string {
	if !usage.Known() {
		return "unavailable"
	}
	return fmt.Sprintf("%s input, %s output", groupDigits(usage.Input), groupDigits(usage.Output))
}
