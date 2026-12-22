package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/snapshot"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// DiffRequest is one uio diff of completed runs.
type DiffRequest struct {
	// Run names one run by its ID or a unique start of it. Empty, without a range, picks the run that uio undo would restore next.
	Run string
	// All selects every completed run of the conversation. Since and Until select an inclusive range instead; Until defaults to the latest run.
	All          bool
	Since, Until string
	// Format is snapshot.FormatPatch, snapshot.FormatStat or snapshot.FormatNames.
	Format string
	// NullTerminate writes raw NUL-terminated paths when Format is snapshot.FormatNames.
	NullTerminate bool
	// Paths are literal project-relative files and folders that limit the view; none shows every file.
	Paths []string
}

// ranged reports whether the request combines several runs.
func (request DiffRequest) ranged() bool { return request.All || request.Since != "" }

// diffReport is what uio diff shows for one run, as its JSON output describes it.
type diffReport struct {
	State  string             `json:"state"`
	RunID  string             `json:"run_id"`
	Undone bool               `json:"undone"`
	Files  []store.FileChange `json:"files"`
	// Uncovered lists the files larger than 10 MiB that the snapshots left out, whose changes the patch cannot show.
	Uncovered []string `json:"uncovered"`
	// Uncertainty lists why the snapshots may hold work the run did not do, from store.RestoreAssessment.
	Uncertainty []string `json:"uncertainty"`
	Patch       string   `json:"patch"`
}

// Diff prints the file changes of completed runs: by default the run that uio undo would restore next, the run that request.Run names, or the net change of a range of runs. It only reads the snapshots, so it needs no lease and works while the conversation is busy.
func Diff(ctx context.Context, dependencies Dependencies, conversation store.Conversation, request DiffRequest) error {
	if conversation.Origin == "subagent" {
		return exitcode.With(core.ExitRefused, errors.New("a subagent's file changes belong to its primary agent's run; run uio diff from the primary conversation"))
	}
	if !snapshot.Available() {
		return exitcode.With(core.ExitFailure, snapshot.ErrNoGit)
	}
	if request.Format == "" {
		request.Format = snapshot.FormatPatch
	}
	selector, err := newPathSelector(request.Paths)
	if err != nil {
		return err
	}
	runs, err := dependencies.Store.FileRuns(ctx, conversation.ID)
	if err != nil {
		return err
	}
	if len(runs) == 0 && conversation.ParentID != "" {
		return forkWithoutRuns(conversation)
	}
	if request.ranged() {
		return diffRange(ctx, dependencies, conversation, runs, request, selector)
	}
	target, err := pickDiffRun(runs, request.Run)
	if err != nil {
		return err
	}
	state := store.RestoreState(len(target.UndoGroups), len(target.Changes))
	result := diffReport{State: state, RunID: target.RunID, Undone: target.Undone, Uncovered: target.Uncovered, Files: []store.FileChange{}}
	// The default view leaves out undone paths; --run shows the original patch, so it keeps them with their state.
	var paths []string
	for _, change := range target.Changes {
		change.State = "applied"
		if target.UndoGroups[change.Path] != 0 {
			if request.Run == "" {
				continue
			}
			change.State = "undone"
		}
		if selector.match(change.Path) {
			paths = append(paths, change.Path)
			permissions := permissionChange(recordedMode(change.Before), recordedMode(change.After), recordedPermission(change.Before), recordedPermission(change.After))
			result.Files = append(result.Files, store.FileChange{Path: change.Path, Status: change.Status, State: change.State, Recovered: change.Recovered, Permissions: permissions})
		}
	}
	if missing := selector.unmatched(); missing != "" {
		return exitcode.With(core.ExitUsage, fmt.Errorf("no matching change for %q in run %s", missing, target.RunID))
	}
	snapshots, err := openReportSnapshots(ctx, dependencies, conversation, &target, paths)
	if err != nil {
		return err
	}
	var text string
	if request.Format == snapshot.FormatNames {
		if request.NullTerminate {
			text = nameListNull(result.Files)
		} else {
			text = nameList(result.Files)
		}
	} else if len(paths) > 0 {
		text, err = snapshots.Render(ctx, target.BeforeTree, target.AfterTree, paths, request.Format)
		if err != nil {
			return exitcode.With(core.ExitFailure, err)
		}
	}
	assessment, err := dependencies.Store.AssessRun(ctx, target)
	if err != nil {
		return err
	}
	result.Uncertainty = assessment.Reasons()
	result.Patch = text
	result.Uncovered = target.Uncovered
	if result.Uncovered == nil {
		result.Uncovered = []string{}
	}
	return dependencies.inspectionReporter().Write(result, func() error {
		presentation := dependencies.Presentation
		// The notes go to stderr, so stdout holds only the patch and can be piped to git apply or a pager.
		if result.State == "partial" && request.Run == "" {
			_ = presentation.Line(output.Metadata, fmt.Sprintf("uio: run %s is partially undone; showing the changes still in place", shortRun(ctx, dependencies, result.RunID)))
		} else if result.State == "partial" {
			_ = presentation.Line(output.Metadata, fmt.Sprintf("uio: run %s is partially undone; this is the change it made", shortRun(ctx, dependencies, result.RunID)))
		} else if result.Undone && dependencies.Parent != nil {
			_ = presentation.Line(output.Metadata, "uio: this run is undone; showing its original changes")
		} else if result.Undone {
			_ = presentation.Line(output.Metadata, fmt.Sprintf("uio: run %s is undone; this is the change it made, which uio redo puts back", shortRun(ctx, dependencies, result.RunID)))
		}
		if len(result.Uncovered) > 0 {
			_ = presentation.Line(output.Metadata, "uio: not shown, because they are larger than 10 MiB: "+strings.Join(result.Uncovered, ", "))
		}
		for _, warning := range uncertaintyWarnings(result.Uncertainty, false) {
			_ = presentation.Line(output.Metadata, "uio: "+warning)
		}
		notePermissions(presentation, request.Format, result.Files)
		printDiffText(presentation, request.Format, result.Patch, request.NullTerminate)
		return nil
	})
}

// forkWithoutRuns explains an empty fork: the snapshots of the runs it inherited stay with the conversation that made them, because they belong to its folder and its undo history.
func forkWithoutRuns(conversation store.Conversation) error {
	return exitcode.With(core.ExitUsage, fmt.Errorf("this fork has no file changes of its own yet; the runs it inherited belong to conversation %s, so use uio diff -c %s or uio undo -c %s", conversation.ParentID, conversation.ParentID, conversation.ParentID))
}

// printDiffText colors a patch on a terminal. A summary or a name list is printed as it is, because a name such as -new would otherwise look like a removed line. NUL-terminated output is written raw so NUL bytes are never stripped.
func printDiffText(presentation *output.Presentation, format, text string, nullTerminate bool) {
	if nullTerminate {
		_ = presentation.PrintRaw(text)
		return
	}
	if format == snapshot.FormatPatch {
		presentation.PrintDiff(text)
		return
	}
	_ = presentation.Print(text)
}

// pickDiffRun selects the run whose changes diff shows: the run that runID names, undone or not, or else the latest run whose changes are in place, the one uio undo would restore next.
func pickDiffRun(runs []store.FileRun, runID string) (store.FileRun, error) {
	if runID != "" {
		index, err := findRun(runs, runID)
		if err != nil {
			return store.FileRun{}, err
		}
		return runs[index], nil
	}
	if index, err := restoreIndex(runs, UndoRequest{}); err == nil {
		return runs[index], nil
	}
	return store.FileRun{}, exitcode.With(core.ExitUsage, errors.New("nothing to show: no run of this conversation has file changes in place; uio diff --run RUN_ID shows an undone run, from uio history --runs"))
}

// currentChanges never substitutes a completed run for an unavailable in-progress snapshot.
func currentChanges(ctx context.Context, dependencies Dependencies, conversation store.Conversation, format string, keep func(snapshot.Change) bool) ([]snapshot.Change, string, error) {
	runs, err := dependencies.Store.UnfinishedFileRuns(ctx, conversation.ID)
	if err != nil {
		return nil, "", err
	}
	for _, run := range runs {
		if run.RunID != dependencies.Parent.Run || run.BeforeTree == "" {
			continue
		}
		snapshots, err := openReportSnapshots(ctx, dependencies, conversation, &run, nil)
		if err != nil {
			return nil, "", err
		}
		return snapshots.Current(ctx, run.BeforeTree, format, keep)
	}
	return nil, "", exitcode.With(core.ExitUsage, errors.New("no starting snapshot for this active run"))
}

// CurrentDiff labels the time interval rather than claiming that every change came from the agent. paths limit it the same way they limit completed runs.
func CurrentDiff(ctx context.Context, dependencies Dependencies, conversation store.Conversation, paths []string, format string) error {
	if format == "" {
		format = snapshot.FormatPatch
	}
	selector, err := newPathSelector(paths)
	if err != nil {
		return err
	}
	var keep func(snapshot.Change) bool
	if selector.active() {
		keep = func(change snapshot.Change) bool { return selector.match(change.Path) }
	}
	changes, text, err := currentChanges(ctx, dependencies, conversation, format, keep)
	if err != nil {
		return err
	}
	if missing := selector.unmatched(); missing != "" {
		return exitcode.With(core.ExitUsage, fmt.Errorf("no matching change for %q since this run started", missing))
	}
	result := struct {
		Run     string             `json:"run_id"`
		Files   []store.FileChange `json:"files"`
		Patch   string             `json:"patch"`
		Warning string             `json:"warning"`
	}{dependencies.Parent.Run, []store.FileChange{}, text, "Changes since this run started can include concurrent writers. Hidden files are excluded."}
	for _, change := range changes {
		result.Files = append(result.Files, store.FileChange{Path: change.Path, Status: change.Status})
	}
	return dependencies.inspectionReporter().Write(result, func() error {
		_ = dependencies.Presentation.Line(output.Metadata, "uio: "+result.Warning)
		printDiffText(dependencies.Presentation, format, text, false)
		return nil
	})
}

// PreviewChecks uses the admitted list, including --no-checks. It never executes a check or refreshes the retained snapshot.
func PreviewChecks(ctx context.Context, dependencies Dependencies, conversation store.Conversation, commands []string) error {
	result := struct {
		Run    string   `json:"run_id"`
		Checks []string `json:"checks"`
		Status string   `json:"status"`
	}{dependencies.Parent.Run, []string{}, "disabled"}
	if len(commands) > 0 {
		for _, command := range commands {
			result.Checks = append(result.Checks, textutil.Redact(command))
		}
		changes, _, err := currentChanges(ctx, dependencies, conversation, "", nil)
		switch {
		case err != nil:
			result.Status = "unavailable"
		case len(changes) > 0:
			result.Status = "would_run"
		default:
			result.Status = "no_visible_changes"
		}
	}
	return dependencies.inspectionReporter().Write(result, func() error {
		return dependencies.Presentation.Print("Checks: " + result.Status + "\n" + strings.Join(result.Checks, "\n") + "\n")
	})
}

// uniqueAppend adds the names that list does not hold yet, keeping the order they first appeared in.
func uniqueAppend(list []string, names ...string) []string {
	for _, name := range names {
		if !slices.Contains(list, name) {
			list = append(list, name)
		}
	}
	return list
}
