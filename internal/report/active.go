package report

import (
	"context"
	"strconv"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// activeRunView keeps full identifiers for scripts without exposing process details or working directories.
type activeRunView struct {
	ConversationID  string  `json:"conversation_id"`
	Name            *string `json:"name"`
	RunID           string  `json:"run_id"`
	RootRunID       *string `json:"root_run_id"`
	Model           string  `json:"model"`
	Elapsed         int64   `json:"elapsed_ms"`
	Owner           string  `json:"owner"`
	Phase           string  `json:"phase"`
	SettledRequests int     `json:"settled_requests"`
}

// ActiveRuns treats a missing database as idle, without creating one just to list work.
func (reporter Reporter) ActiveRuns(ctx context.Context, project, rootRunID, name string) error {
	var runs []store.ActiveRun
	if reporter.Store != nil {
		var err error
		runs, err = reporter.Store.ActiveRuns(ctx, rootRunID)
		if err != nil {
			return exitcode.With(core.ExitFailure, err)
		}
	}
	now := time.Now().UnixMilli()
	matches := projectFilter(project)
	views := make([]activeRunView, 0, len(runs))
	for _, run := range runs {
		if name != "" && run.Name != name || project != "" && !matches(run.WorkDir) {
			continue
		}
		views = append(views, activeRunView{
			ConversationID: run.ConversationID, Name: nullable(run.Name), RunID: run.RunID, RootRunID: nullable(run.RootRunID),
			Model: run.Model, Elapsed: max(0, now-run.AcquiredAt), Owner: run.Owner, Phase: run.Phase, SettledRequests: run.SettledRequests,
		})
	}
	return reporter.Write(struct {
		Runs []activeRunView `json:"runs"`
	}{views}, func() error {
		return reporter.printActiveRuns(ctx, views)
	})
}

// printActiveRuns shortens IDs against all history so the printed references also work outside this snapshot.
func (reporter Reporter) printActiveRuns(ctx context.Context, runs []activeRunView) error {
	if len(runs) == 0 {
		return reporter.Presentation.Print("No active runs.\n")
	}
	rows := [][]string{{"NAME", "CONVERSATION", "RUN", "MODEL", "ELAPSED", "OWNER", "PHASE", "SETTLED"}}
	var root string
	for _, run := range runs {
		conversation, identifier := run.ConversationID, run.RunID
		if reporter.Parent == nil {
			var err error
			conversation, err = reporter.Store.ShortConversationID(ctx, run.ConversationID)
			if err != nil {
				return err
			}
			identifier, err = reporter.Store.ShortRunID(ctx, run.RunID)
			if err != nil {
				return err
			}
		}
		name := "(unnamed)"
		if run.Name != nil {
			name = *run.Name
		}
		if run.RootRunID == nil {
			root = run.RunID
		} else if *run.RootRunID == root {
			name = "  " + name
		} else {
			name = "subagent " + name
		}
		elapsed := time.Duration(run.Elapsed) * time.Millisecond
		rows = append(rows, []string{name, conversation, identifier, run.Model, elapsed.Truncate(time.Second).String(), run.Owner, run.Phase, strconv.Itoa(run.SettledRequests)})
	}
	for _, line := range Table(rows) {
		reporter.Presentation.Println(line)
	}
	return nil
}
