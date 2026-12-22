package usecase

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/report"
	"github.com/RedKenrok/uio-coding-agent/internal/snapshot"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// rangeReport is what uio diff --all and uio diff --since show, as their JSON output describes it.
type rangeReport struct {
	// Runs are the selected runs, oldest first, with the restore state of each.
	Runs []rangeRun `json:"runs"`
	// Files are the net changes, from before the first run to after the last.
	Files  []store.FileChange `json:"files"`
	Totals diffTotals         `json:"totals"`
	// Uncovered lists the files larger than 10 MiB that the snapshots of any selected run left out.
	Uncovered []string `json:"uncovered"`
	// Omitted lists selected changes that the patch leaves out: undone paths, and paths whose runs together changed nothing.
	Omitted []omittedChange `json:"omitted"`
	// Conflicts lists the paths that changed between two selected runs outside them. With any conflict, the patch is empty and the command exits 11.
	Conflicts []diffConflict `json:"conflicts"`
	// Warnings explain why the patch may include work that the runs did not make.
	Warnings []string `json:"warnings"`
	// Uncertainty lists, per selected run, the reasons from store.RestoreAssessment, so a script need not parse the warnings.
	Uncertainty []runUncertainty `json:"uncertainty"`
	Patch       string           `json:"patch"`
}

// runUncertainty gives the reasons why the snapshots of one run may hold work that it did not do.
type runUncertainty struct {
	RunID   string   `json:"run_id"`
	Reasons []string `json:"reasons"`
}

// rangeRun is one selected run.
type rangeRun struct {
	RunID string `json:"run_id"`
	State string `json:"state"`
}

// diffTotals counts the net changes.
type diffTotals struct {
	Files   int `json:"files"`
	Added   int `json:"added_lines"`
	Removed int `json:"removed_lines"`
}

// omittedChange is a change of a selected run that the patch leaves out, and why: "undone" or "no_net_change".
type omittedChange struct {
	Path   string `json:"path"`
	RunID  string `json:"run_id"`
	Reason string `json:"reason"`
}

// diffConflict is a path whose content at the start of a run differs from what an earlier selected run left.
type diffConflict struct {
	Path string `json:"path"`
	// RunID is the run that found the path changed; Previous is the earlier selected run that last changed it.
	RunID    string `json:"run_id"`
	Previous string `json:"previous_run_id"`
}

// fileState is one side of a file in a snapshot: its mode and content, both empty when the file is missing, and its permission bits, zero when unknown.
type fileState struct {
	mode, blob string
	permission fs.FileMode
}

// same reports whether two sides hold the same file. Unknown permission bits match any bits, because a record without them says nothing about a change.
func (state fileState) same(other fileState) bool {
	if state.mode != other.mode || state.blob != other.blob {
		return false
	}
	return state.permission == 0 || other.permission == 0 || state.permission == other.permission
}

// composedPath follows one path through the selected runs.
type composedPath struct {
	first, last fileState
	// lastRun is the latest selected run that changed the path, which the next run's start must continue from.
	lastRun string
}

// diffRange shows the net change of an inclusive range of completed runs. Each path goes from its state before the first selected run that changed it to its state after the last one, so edits to other paths between prompts stay out. When something else changed a path between two of the runs, it refuses rather than present that work as theirs.
func diffRange(ctx context.Context, dependencies Dependencies, conversation store.Conversation, runs []store.FileRun, request DiffRequest, selector *pathSelector) error {
	first, last, err := rangeBounds(runs, request)
	if err != nil {
		return err
	}
	selected := runs[first : last+1]
	result := rangeReport{Runs: []rangeRun{}, Files: []store.FileChange{}, Uncovered: []string{}, Omitted: []omittedChange{}, Conflicts: []diffConflict{}, Warnings: []string{}, Uncertainty: []runUncertainty{}}
	combined := store.FileRun{RunID: selected[0].RunID, Conversation: conversation.ID, Root: selected[0].Root}
	// included holds, per run, the paths the patch takes from it: applied and matching the selection.
	included := make([]map[string]bool, len(selected))
	for index, run := range selected {
		if run.Root != combined.Root {
			return exitcode.With(core.ExitUsage, fmt.Errorf("runs %s and %s changed different project folders (%s and %s); choose runs of one folder with --since and --until", shortRun(ctx, dependencies, selected[0].RunID), shortRun(ctx, dependencies, run.RunID), combined.Root, run.Root))
		}
		result.Runs = append(result.Runs, rangeRun{RunID: run.RunID, State: store.RestoreState(len(run.UndoGroups), len(run.Changes))})
		included[index] = map[string]bool{}
		for _, change := range run.Changes {
			if run.UndoGroups[change.Path] != 0 {
				if selector.match(change.Path) {
					result.Omitted = append(result.Omitted, omittedChange{Path: change.Path, RunID: run.RunID, Reason: "undone"})
				}
				continue
			}
			if selector.match(change.Path) {
				included[index][change.Path] = true
				combined.Changes = append(combined.Changes, change)
			}
		}
		combined.Uncovered = uniqueAppend(combined.Uncovered, run.Uncovered...)
	}
	if missing := selector.unmatched(); missing != "" {
		return exitcode.With(core.ExitUsage, fmt.Errorf("no matching change for %q in the selected runs", missing))
	}
	snapshots, err := openReportSnapshots(ctx, dependencies, conversation, &combined, nil)
	if err != nil {
		return err
	}
	result.Uncovered = append(result.Uncovered, combined.Uncovered...)
	if err = rangeWarnings(ctx, dependencies, conversation, selected, &result); err != nil {
		return err
	}
	paths, order, err := composeRuns(ctx, snapshots, selected, included, &result)
	if err != nil {
		return err
	}
	if len(result.Conflicts) > 0 {
		return reportConflicts(ctx, dependencies, conversation, result)
	}
	before, after := netEntries(paths, order, &result)
	if request.Format == snapshot.FormatNames {
		if request.NullTerminate {
			result.Patch = nameListNull(result.Files)
		} else {
			result.Patch = nameList(result.Files)
		}
	} else if len(result.Files) > 0 {
		if err = renderRange(ctx, snapshots, before, after, request.Format, &result); err != nil {
			return exitcode.With(core.ExitFailure, err)
		}
	}
	return dependencies.inspectionReporter().Write(result, func() error {
		presentation := dependencies.Presentation
		// The notes go to stderr, so stdout holds only the patch and can be piped to git apply or a pager.
		for _, warning := range result.Warnings {
			_ = presentation.Line(output.Metadata, "uio: "+warning)
		}
		if len(result.Uncovered) > 0 {
			_ = presentation.Line(output.Metadata, "uio: not shown, because they are larger than 10 MiB: "+strings.Join(result.Uncovered, ", "))
		}
		if len(result.Files) == 0 {
			_ = presentation.Line(output.Metadata, fmt.Sprintf("uio: the %d selected %s leave no net change", len(result.Runs), report.Plural(len(result.Runs), "run", "runs")))
			return nil
		}
		notePermissions(presentation, request.Format, result.Files)
		printDiffText(presentation, request.Format, result.Patch, request.NullTerminate)
		return nil
	})
}

// rangeBounds resolves the range to positions in runs, oldest first, with the same ID rules as undo. Both ends are included.
func rangeBounds(runs []store.FileRun, request DiffRequest) (int, int, error) {
	if len(runs) == 0 {
		return 0, 0, exitcode.With(core.ExitUsage, errors.New("nothing to show: no completed run of this conversation recorded file snapshots"))
	}
	if request.All {
		return 0, len(runs) - 1, nil
	}
	first, err := findRun(runs, request.Since)
	if err != nil {
		return 0, 0, err
	}
	last := len(runs) - 1
	if request.Until != "" {
		if last, err = findRun(runs, request.Until); err != nil {
			return 0, 0, err
		}
	}
	if last < first {
		return 0, 0, exitcode.With(core.ExitUsage, fmt.Errorf("run %s started before run %s; give the earlier run to --since", request.Until, request.Since))
	}
	return first, last, nil
}

// rangeWarnings names everything that can make the patch include work the runs did not make. A snapshot records what changed during a run, not who changed it.
func rangeWarnings(ctx context.Context, dependencies Dependencies, conversation store.Conversation, selected []store.FileRun, result *rangeReport) error {
	for _, run := range selected {
		short := shortRun(ctx, dependencies, run.RunID)
		switch store.RestoreState(len(run.UndoGroups), len(run.Changes)) {
		case "partial":
			result.Warnings = append(result.Warnings, fmt.Sprintf("run %s is partially undone; its undone files are left out", short))
		case "undone":
			result.Warnings = append(result.Warnings, fmt.Sprintf("run %s is undone and left out", short))
		}
		assessment, err := dependencies.Store.AssessRun(ctx, run)
		if err != nil {
			return err
		}
		if assessment.Recovered {
			result.Warnings = append(result.Warnings, fmt.Sprintf("run %s took its final snapshot during recovery, which can include later work", short))
		}
		if len(assessment.Overlapping) > 0 || assessment.OverlapExpired {
			result.Warnings = append(result.Warnings, fmt.Sprintf("another conversation ran in this project during run %s; its snapshots can include that work", short))
		}
		if assessment.Uncertain() {
			result.Uncertainty = append(result.Uncertainty, runUncertainty{RunID: run.RunID, Reasons: assessment.Reasons()})
		}
	}
	pending, err := dependencies.Store.PendingRestores(ctx, conversation.ID)
	if err != nil {
		return err
	}
	for _, restore := range pending {
		result.Warnings = append(result.Warnings, fmt.Sprintf("an interrupted %s of run %s is pending; repeat it to finish, because the files may differ from this view", restore.Action, shortRun(ctx, dependencies, restore.RunID)))
	}
	return nil
}

// composeRuns follows each included path through the selected runs in order and records a conflict wherever a run starts from content that the previous selected run on that path did not leave. It reads only object IDs and modes, never file content, so a long history costs one tree comparison per run.
func composeRuns(ctx context.Context, snapshots *snapshot.Store, selected []store.FileRun, included []map[string]bool, result *rangeReport) (map[string]*composedPath, []string, error) {
	paths := map[string]*composedPath{}
	var order []string
	for index, run := range selected {
		if len(included[index]) == 0 {
			continue
		}
		changes, _, err := snapshots.PlanChanges(ctx, run.RunID, run.BeforeTree, run.AfterTree)
		if err != nil {
			return nil, nil, exitcode.With(core.ExitFailure, err)
		}
		found := 0
		for _, change := range changes {
			if !included[index][change.Path] {
				continue
			}
			found++
			start, end := fileState{change.BeforeMode, change.BeforeBlob, change.BeforePerm}, fileState{change.AfterMode, change.AfterBlob, change.AfterPerm}
			current := paths[change.Path]
			if current == nil {
				current = &composedPath{first: start}
				paths[change.Path] = current
				order = append(order, change.Path)
			} else if !current.last.same(start) {
				result.Conflicts = append(result.Conflicts, diffConflict{Path: change.Path, RunID: run.RunID, Previous: current.lastRun})
			}
			current.last, current.lastRun = end, run.RunID
		}
		if found != len(included[index]) {
			return nil, nil, exitcode.With(core.ExitFailure, fmt.Errorf("the snapshots of run %s do not match its recorded changes", run.RunID))
		}
	}
	slices.Sort(order)
	return paths, order, nil
}

// netEntries lists each side of the net change and fills in the files. A path that the runs together left as they found it is omitted, so the patch shows no empty change.
func netEntries(paths map[string]*composedPath, order []string, result *rangeReport) ([]snapshot.Entry, []snapshot.Entry) {
	var before, after []snapshot.Entry
	for _, name := range order {
		path := paths[name]
		if path.first.same(path.last) {
			result.Omitted = append(result.Omitted, omittedChange{Path: name, RunID: path.lastRun, Reason: "no_net_change"})
			continue
		}
		status := "modified"
		switch {
		case path.first.mode == "":
			status = "added"
		case path.last.mode == "":
			status = "deleted"
		}
		if path.first.mode != "" {
			before = append(before, snapshot.Entry{Path: name, Mode: path.first.mode, Blob: path.first.blob})
		}
		if path.last.mode != "" {
			after = append(after, snapshot.Entry{Path: name, Mode: path.last.mode, Blob: path.last.blob})
		}
		result.Files = append(result.Files, store.FileChange{Path: name, Status: status, Permissions: permissionChange(path.first.mode, path.last.mode, path.first.permission, path.last.permission)})
	}
	result.Totals.Files = len(result.Files)
	return before, after
}

// renderRange builds the two net trees outside the snapshot store and renders them with the same Git machinery as a single run.
func renderRange(ctx context.Context, snapshots *snapshot.Store, before, after []snapshot.Entry, format string, result *rangeReport) error {
	view, err := snapshots.Compose(ctx, before, after)
	if err != nil {
		return err
	}
	defer view.Close()
	if result.Patch, err = view.Render(ctx, format); err != nil {
		return err
	}
	result.Totals.Added, result.Totals.Removed, err = view.Totals(ctx)
	return err
}

// reportConflicts writes the report without a patch and exits 11, naming each run to view on its own instead.
func reportConflicts(ctx context.Context, dependencies Dependencies, conversation store.Conversation, result rangeReport) error {
	err := dependencies.inspectionReporter().Write(result, func() error {
		for _, conflict := range result.Conflicts {
			_ = dependencies.Presentation.Line(output.Metadata, fmt.Sprintf("uio: %s changed between run %s and run %s outside them", conflict.Path, shortRun(ctx, dependencies, conflict.Previous), shortRun(ctx, dependencies, conflict.RunID)))
		}
		return nil
	})
	if err != nil {
		return err
	}
	conflict := result.Conflicts[0]
	view := "uio diff --run " + shortRun(ctx, dependencies, conflict.Previous)
	if dependencies.Parent == nil {
		view = "uio diff -c " + conversation.ID + " --run " + shortRun(ctx, dependencies, conflict.Previous)
	}
	return exitcode.With(core.ExitConflict, fmt.Errorf("no combined patch, because other work changed %d %s between the selected runs; view each run on its own, such as %s", len(result.Conflicts), report.Plural(len(result.Conflicts), "file", "files"), view))
}
