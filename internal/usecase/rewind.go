package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/report"
	"github.com/RedKenrok/uio-coding-agent/internal/snapshot"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// RewindRequest asks Rewind to restore files before a run and fork the conversation at the boundary before that run.
type RewindRequest struct {
	Run    string
	DryRun bool
	Force  bool
	Route  procinfo.Route
}

// rewindConversationRef identifies the fork created by rewind in JSON output.
type rewindConversationRef struct {
	ID   string  `json:"id"`
	Name *string `json:"name"`
}

// rewindReport is the JSON result of uio rewind.
type rewindReport struct {
	undoReport
	Fork *rewindConversationRef `json:"conversation"`
}

// MarshalJSON flattens undoReport with its nullable reset_command, left_branch, fork_event_id and conversation fields.
func (result rewindReport) MarshalJSON() ([]byte, error) {
	type plain undoReport
	nullable := func(value string) *string {
		if value == "" {
			return nil
		}
		return &value
	}
	return json.Marshal(struct {
		plain
		ResetCommand *string                `json:"reset_command"`
		LeftBranch   *string                `json:"left_branch"`
		ForkEventID  *string                `json:"fork_event_id"`
		Conversation *rewindConversationRef `json:"conversation"`
	}{plain(result.undoReport), nullable(result.ResetCommand), nullable(result.LeftBranch), nullable(result.ForkEventID), result.Fork})
}

// Rewind restores the files of a run (with the same conflict checks as Undo), then forks the conversation at the boundary before that run and attaches the shell to the fork. On conflict or --dry-run, neither files nor conversation change.
func Rewind(ctx context.Context, dependencies Dependencies, conversation store.Conversation, request RewindRequest) error {
	if conversation.Origin == "subagent" {
		return exitcode.With(core.ExitRefused, errors.New("a subagent's file changes belong to its primary agent's run; rewind that run from the primary conversation"))
	}
	if !snapshot.Available() {
		return exitcode.With(core.ExitFailure, snapshot.ErrNoGit)
	}
	undoRequest := UndoRequest{Run: request.Run, DryRun: request.DryRun, Force: request.Force}
	var result rewindReport
	var forked store.Conversation
	parentLabel := report.ConversationLabel(ctx, dependencies.Store, conversation)
	err := withConversationLease(ctx, dependencies, conversation.ID, true, 0, &undoRequest, func(heldLease *lease) error {
		undone, restoreErr := restoreRun(ctx, dependencies, conversation, undoRequest, "undo", heldLease.run, heldLease.pending)
		if restoreErr != nil {
			return restoreErr
		}
		result.undoReport = undone
		result.Action = "rewind"
		if request.DryRun || undone.Kept > 0 {
			return nil
		}
		boundary := undone.ForkEventID
		if boundary == "" {
			// Rewinding the conversation's first run passes its run_started key so ForkInto creates a branch before that run with no parent events after it.
			startKey, startErr := dependencies.Store.RunStartEvent(ctx, conversation.ID, undone.RunID)
			if startErr != nil {
				return startErr
			}
			boundary = startKey
		}
		var forkErr error
		forked, forkErr = dependencies.Store.ForkInto(ctx, heldLease.run, request.Route, "", boundary, "")
		if forkErr != nil {
			return forkErr
		}
		var name *string
		if forked.Name != "" {
			copied := forked.Name
			name = &copied
		}
		result.Fork = &rewindConversationRef{ID: forked.ID, Name: name}
		return nil
	})
	var exitError *exitcode.Error
	if errors.As(err, &exitError) {
		return err
	}
	if err != nil {
		return leaseFailure(ctx, err, core.ExitFailure)
	}
	if err = dependencies.inspectionReporter().Write(result, func() error {
		printRewind(ctx, dependencies, result, parentLabel, forked)
		return nil
	}); err != nil {
		return err
	}
	if result.Kept > 0 && !result.DryRun {
		return exitcode.With(core.ExitConflict, fmt.Errorf("no files or conversation changed; review with uio diff -c %s --run %s; use uio rewind -c %s --run %s --force to discard conflicting work", conversation.ID, result.RunID, conversation.ID, result.RunID))
	}
	return nil
}

// printRewind writes the human-readable summary of uio rewind (for both real rewinds and --dry-run previews).
func printRewind(ctx context.Context, dependencies Dependencies, result rewindReport, parentLabel string, forked store.Conversation) {
	presentation := dependencies.Presentation
	printUndo(ctx, dependencies, result.undoReport)
	if result.Kept > 0 {
		return
	}
	if result.DryRun {
		if result.ForkEventID != "" {
			presentation.Println("Would fork before run " + shortRun(ctx, dependencies, result.RunID) + " (at event " + shortEvent(ctx, dependencies, result.ForkEventID) + ") and attach this shell to the fork.")
		} else {
			presentation.Println("Would fork before run " + shortRun(ctx, dependencies, result.RunID) + " (before the first run) and attach this shell to the fork.")
		}
		return
	}
	forkLabel := report.ConversationLabel(ctx, dependencies.Store, forked)
	presentation.Println("Forked " + parentLabel + " into " + forkLabel + " before run " + shortRun(ctx, dependencies, result.RunID) + "; this shell now uses the fork.")
}
