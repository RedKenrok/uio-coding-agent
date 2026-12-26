package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/report"
	"github.com/RedKenrok/uio-coding-agent/internal/snapshot"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// UndoRequest is one uio undo or uio redo.
type UndoRequest struct {
	// Redo takes back the latest undo instead of undoing a run.
	Redo bool
	// Run names the run by its ID or a unique start of it; empty picks the latest run that can be undone, or the latest undo.
	Run    string
	DryRun bool
	// Force also changes files that changed after the run, which loses those later changes.
	Force bool
	// Paths contains literal project-relative names, or none for the default group.
	Paths []string
}

// undoReport is what an undo or redo did, as its JSON output and its text describe it.
type undoReport struct {
	State       string               `json:"state"`
	Action      string               `json:"action"`
	RunID       string               `json:"run_id"`
	DryRun      bool                 `json:"dry_run"`
	Files       []store.RestoredFile `json:"files"`
	Kept        int                  `json:"kept_count"`
	PathCount   int                  `json:"path_count"`
	RemoveCount int                  `json:"remove_count"`
	Uncovered   []string             `json:"uncovered"`
	// CoverageExclusions lists every path or folder excluded from the run's snapshots (ignored, dependency folders, hidden, unreadable or oversized).
	CoverageExclusions []string `json:"coverage_exclusions"`
	// RecoveredFinalSnapshot reports whether crash recovery supplied the run's final snapshot, which can include later edits.
	RecoveredFinalSnapshot bool      `json:"recovered_final_snapshot"`
	Overlapping            []overlap `json:"overlapping"`
	// Uncertainty lists why the snapshots may hold work the run did not do, from store.RestoreAssessment.
	Uncertainty []string `json:"uncertainty"`
	// CanApplyWithoutForce says whether the real undo or redo would change files without --force, so a script need not know every reason it would not.
	CanApplyWithoutForce bool     `json:"can_apply_without_force"`
	Commits              []string `json:"commits"`
	ResetCommand         string   `json:"-"`
	// LeftBranch is the branch the run switched away from, or the commit when none was checked out. It is empty when the run stayed on its branch.
	LeftBranch  string `json:"-"`
	ForkEventID string `json:"-"`
}

// MarshalJSON writes the report with reset_command, left_branch and fork_event_id as null when the undo has none, so the members are always present.
func (result undoReport) MarshalJSON() ([]byte, error) {
	type plain undoReport
	text := func(value string) *string {
		if value == "" {
			return nil
		}
		return &value
	}
	return json.Marshal(struct {
		plain
		ResetCommand *string `json:"reset_command"`
		LeftBranch   *string `json:"left_branch"`
		ForkEventID  *string `json:"fork_event_id"`
	}{plain(result), text(result.ResetCommand), text(result.LeftBranch), text(result.ForkEventID)})
}

// overlap is another conversation's run in the same project folder whose snapshots overlapped in time with the undone run, and the files both runs changed.
type overlap struct {
	Conversation string   `json:"conversation_id"`
	RunID        string   `json:"run_id"`
	Files        []string `json:"files"`
}

// Undo puts back the files of a run as they were before it, or with Redo as the run left them, under the conversation's lease so no run of the conversation changes files meanwhile.
func Undo(ctx context.Context, dependencies Dependencies, conversation store.Conversation, request UndoRequest) error {
	action := "undo"
	if request.Redo {
		action = "redo"
	}
	if conversation.Origin == "subagent" {
		return exitcode.With(core.ExitRefused, fmt.Errorf("a subagent's file changes belong to its primary agent's run; %s that run from the primary conversation", action))
	}
	if !snapshot.Available() {
		return exitcode.With(core.ExitFailure, snapshot.ErrNoGit)
	}
	var result undoReport
	var err error
	if dependencies.Parent != nil {
		// The primary already holds the lease. A preview must not reacquire it or recover unfinished work.
		if !request.DryRun || request.Force || conversation.ID != dependencies.Parent.Conversation {
			return exitcode.With(core.ExitRefused, errors.New("agents may only preview restores in their own conversation"))
		}
		result, err = restoreRun(ctx, dependencies, conversation, request, action, core.Run{}, store.PendingRestore{})
	} else {
		err = withConversationLease(ctx, dependencies, conversation.ID, true, 0, &request, func(heldLease *lease) (err error) {
			result, err = restoreRun(ctx, dependencies, conversation, request, action, heldLease.run, heldLease.pending)
			return err
		})
	}
	var exitError *exitcode.Error
	if errors.As(err, &exitError) {
		return err
	}
	if err != nil {
		return leaseFailure(ctx, err, core.ExitFailure)
	}
	if err = dependencies.inspectionReporter().Write(result, func() error { printUndo(ctx, dependencies, result); return nil }); err != nil {
		return err
	}
	if result.Kept > 0 && !result.DryRun {
		return exitcode.With(core.ExitConflict, fmt.Errorf("no files changed; review with uio diff -c %s --run %s; %s discards conflicting work", conversation.ID, result.RunID, restoreCommand(action, conversation.ID, result.RunID, "--force", request.Paths)))
	}
	return nil
}

// restoreRun checks every path before recording an intent. Only a retry of the same operation can complete an interrupted intent.
func restoreRun(ctx context.Context, dependencies Dependencies, conversation store.Conversation, request UndoRequest, action string, lease core.Run, pending store.PendingRestore) (undoReport, error) {
	runs, err := dependencies.Store.FileRuns(ctx, conversation.ID)
	if err != nil {
		return undoReport{}, err
	}
	if len(runs) == 0 && conversation.ParentID != "" {
		return undoReport{}, forkWithoutRuns(conversation)
	}
	target, err := retryTarget(runs, request, pending, conversation.ID)
	if err != nil {
		if request.Run != "" && conversation.ParentID != "" {
			if _, lookupErr := findRun(runs, request.Run); lookupErr != nil {
				return undoReport{}, exitcode.With(core.ExitUsage, fmt.Errorf("run %s is not in this fork's own file changes; runs inherited before the fork belong to conversation %s, so use uio undo -c %s --run %s", request.Run, conversation.ParentID, conversation.ParentID, request.Run))
			}
		}
		return undoReport{}, err
	}
	snapshots, err := openReportSnapshots(ctx, dependencies, conversation, &target.FileRun, target.Paths)
	if err != nil {
		return undoReport{}, err
	}
	changes, err := target.snapshotChanges(ctx, snapshots)
	if err != nil {
		return undoReport{}, err
	}
	// Undo expects the files as the run left them and writes the earlier ones; redo the other way round.
	expected, err := snapshots.Matches(ctx, changes, !request.Redo)
	if err != nil {
		return undoReport{}, err
	}
	reached, err := snapshots.Matches(ctx, changes, request.Redo)
	if err != nil {
		return undoReport{}, err
	}
	undone := len(target.UndoGroups)
	coverageExclusions := loadCoverageExclusions(ctx, snapshots, target.FileRun)
	result := undoReport{
		State:              store.RestoreState(undone, len(target.Changes)),
		Action:             action,
		RunID:              target.RunID,
		DryRun:             request.DryRun,
		Files:              []store.RestoredFile{},
		Uncovered:          target.Uncovered,
		CoverageExclusions: coverageExclusions,
		Overlapping:        []overlap{},
		Commits:            []string{},
	}
	if result.Uncovered == nil {
		result.Uncovered = []string{}
	}
	assessment, err := describeRun(ctx, dependencies, snapshots, target, request, &result)
	if err != nil {
		return result, err
	}
	result.RecoveredFinalSnapshot = assessment.Recovered
	uncertain := assessment.Uncertain()
	result.CanApplyWithoutForce = !uncertain
	for index := range changes {
		if !reached[index] && !expected[index] {
			result.CanApplyWithoutForce = false
		}
	}
	allowUncertain := request.Force && request.Run != ""
	tree := target.BeforeTree
	if request.Redo {
		tree = target.AfterTree
	}
	plan, err := buildRestorePlan(changes, expected, reached, request, uncertain, allowUncertain)
	if err != nil {
		return result, err
	}
	result.Files = plan.files
	result.Kept = plan.kept
	result.PathCount = len(plan.files)
	result.RemoveCount = plan.willRemove
	if result.Kept > 0 {
		// A conflict must leave the entire group in place so a forced retry targets the same paths.
		for index := range result.Files {
			file := &result.Files[index]
			if file.Action != "kept" {
				file.Action, file.Reason = "kept", "another file conflicts"
			}
		}
		result.Kept = len(result.Files)
		return result, nil
	}
	if err = snapshots.CheckLayout(plan.remove, plan.write); err != nil {
		return result, exitcode.With(core.ExitConflict, err)
	}
	if request.DryRun {
		return result, nil
	}
	restore := store.FileRestore{Action: action, Files: plan.notified}
	newRestore := pending.ID == 0
	if newRestore {
		if pending.ID, err = dependencies.Store.BeginRestore(ctx, lease, target.RunID, target.Paths, restore); err != nil {
			return result, err
		}
	}
	if err = dependencies.at(ctx, "before_restore_files"); err != nil {
		return result, err
	}
	goalSide := "before"
	if request.Redo {
		goalSide = "after"
	}
	goal, err := snapshots.LoadMetadata(ctx, target.RunID, goalSide)
	if err != nil {
		return result, err
	}
	if err = snapshots.Restore(ctx, tree, plan.remove, plan.write, plan.writeModes, goal, plan.verify, !request.Redo, func() error { return dependencies.at(ctx, "after_first_restore_file") }); err != nil {
		if errors.Is(err, snapshot.ErrChanged) {
			if newRestore {
				err = errors.Join(err, dependencies.Store.CancelRestore(ctx, lease, pending.ID))
			}
			return result, exitcode.With(core.ExitConflict, fmt.Errorf("%w; inspect with %s", err, restoreCommand(action, conversation.ID, target.RunID, "--dry-run", target.Paths)))
		}
		return result, exitcode.With(core.ExitFailure, fmt.Errorf("%s stopped: %w; run %s to see what is left", action, err, restoreCommand(action, conversation.ID, target.RunID, "--dry-run", target.Paths)))
	}
	if request.Redo {
		undone -= len(target.Paths)
	} else {
		undone += len(target.Paths)
	}
	result.State = store.RestoreState(undone, len(target.Changes))
	return result, dependencies.Store.CompleteRestore(ctx, lease, pending.ID)
}

// restorePlan holds the classified file operations for one undo or redo invocation.
type restorePlan struct {
	files      []store.RestoredFile
	notified   []store.RestoredFile
	remove     []string
	write      []string
	writeModes map[string]fs.FileMode
	verify     []snapshot.Change
	kept       int
	willRemove int
}

// buildRestorePlan classifies each selected change into remove, write, or kept, and refuses destructive removals that lack coverage evidence.
func buildRestorePlan(changes []snapshot.Change, expected, reached []bool, request UndoRequest, uncertain, allowUncertain bool) (restorePlan, error) {
	plan := restorePlan{
		files:      []store.RestoredFile{},
		notified:   []store.RestoredFile{},
		writeModes: map[string]fs.FileMode{},
	}
	var unsafeRemove []string
	for index, change := range changes {
		goal, start := change.BeforeMode, change.AfterMode
		goalCoverage, goalPerm := change.BeforeCoverage, change.BeforePerm
		if request.Redo {
			goal, start = start, goal
			goalCoverage, goalPerm = change.AfterCoverage, change.AfterPerm
		}
		if goal == "" && goalCoverage != snapshot.CoverageAbsent {
			unsafeRemove = append(unsafeRemove, change.Path)
			continue
		}
		file := store.RestoredFile{Path: change.Path, Action: "restored"}
		switch {
		case goal == "":
			file.Action = "removed"
		case start == "":
			file.Action = "recreated"
		}
		if goal == "" && !reached[index] {
			plan.willRemove++
		}
		switch {
		case reached[index]:
			// The file already holds what this would write, for example because the user put it back by hand.
		case uncertain && !allowUncertain:
			file.Action = "kept"
			file.Reason = "snapshot may include other work"
			plan.kept++
		case !expected[index] && !request.Force:
			file.Reason = "changed after the run"
			file.Action = "kept"
			plan.kept++
		case goal == "":
			plan.remove = append(plan.remove, change.Path)
		default:
			plan.write = append(plan.write, change.Path)
			if goalPerm != 0 {
				plan.writeModes[change.Path] = goalPerm
			}
		}
		if !reached[index] {
			plan.notified = append(plan.notified, file)
		}
		if !request.Force && !reached[index] {
			plan.verify = append(plan.verify, change)
		}
		plan.files = append(plan.files, file)
	}
	if len(unsafeRemove) > 0 {
		return plan, exitcode.With(core.ExitRefused, fmt.Errorf("cannot safely remove %s: snapshot record lacks coverage evidence", strings.Join(unsafeRemove, ", ")))
	}
	return plan, nil
}

// runIDs lists the IDs of runs, so a printed run ID can be shortened as far as findRun still tells it apart.
func runIDs(runs []store.FileRun) []string {
	ids := make([]string, 0, len(runs))
	for _, run := range runs {
		ids = append(ids, run.RunID)
	}
	return ids
}

// findRun returns the position of the run whose ID starts with prefix, and refuses a prefix that matches no run or several.
func findRun(runs []store.FileRun, prefix string) (int, error) {
	index := -1
	for position, run := range runs {
		if run.RunID == prefix || len(prefix) >= store.ShortIDLength && strings.HasPrefix(run.RunID, prefix) {
			if index >= 0 {
				return -1, exitcode.With(core.ExitUsage, fmt.Errorf("run %s is ambiguous; give more of its ID", prefix))
			}
			index = position
		}
	}
	if index < 0 {
		return -1, exitcode.With(core.ExitUsage, fmt.Errorf("no run %s with recorded file changes in this conversation; uio history --runs lists the runs", prefix))
	}
	return index, nil
}

// describeRun returns the store's assessment of the run for both audiences. Only people receive details of other conversations, commits and fork points.
func describeRun(ctx context.Context, dependencies Dependencies, snapshots *snapshot.Store, target restoreTarget, request UndoRequest, result *undoReport) (store.RestoreAssessment, error) {
	assessment, err := dependencies.Store.AssessRun(ctx, target.FileRun)
	if err != nil {
		return assessment, err
	}
	result.Uncertainty = assessment.Reasons()
	if dependencies.Parent != nil {
		return assessment, nil
	}
	paths := indexPaths(target.Paths)
	for _, other := range assessment.Overlapping {
		shared := []string{}
		for _, change := range other.Changes {
			if paths.related(change.Path) {
				shared = append(shared, change.Path)
			}
		}
		result.Overlapping = append(result.Overlapping, overlap{Conversation: other.Conversation, RunID: other.RunID, Files: shared})
	}
	if request.Redo {
		return assessment, nil
	}
	before, after := snapshots.RunBranches(ctx, target.RunID)
	switched := before != "" && after != "" && before != after
	if switched {
		result.LeftBranch = before
		if before == "HEAD" {
			result.LeftBranch = shortCommit(target.BeforeHead)
		}
	}
	if target.AfterHead != target.BeforeHead && target.AfterHead != "" {
		var since time.Time
		if switched {
			since = target.Started
		}
		commits, err := snapshots.Commits(ctx, target.BeforeHead, target.AfterHead, since)
		if err != nil {
			return assessment, err
		}
		result.Commits = append(result.Commits, commits...)
		// The command moves the branch that is checked out when the user runs it, so that has to be the branch the run moved.
		if target.BeforeHead != "" && !switched && (after == "" || after == snapshots.Branch()) {
			result.ResetCommand = "git reset --soft " + shortCommit(target.BeforeHead)
		}
	}
	result.ForkEventID, err = dependencies.Store.ForkPoint(ctx, target.Conversation, target.RunID)
	return assessment, err
}

// shortCommit shortens a commit ID for display and for commands.
func shortCommit(commit string) string { return commit[:min(12, len(commit))] }

// shortRun shortens a run ID for display. A failed lookup only costs brevity, so it prints the whole ID instead of failing the command.
func shortRun(ctx context.Context, dependencies Dependencies, id string) string {
	if dependencies.Parent != nil {
		return id
	}
	short, err := dependencies.Store.ShortRunID(ctx, id)
	if err != nil {
		return id
	}
	return short
}

// shortConversation shortens a conversation ID for display, printing the whole ID when the lookup fails.
func shortConversation(ctx context.Context, dependencies Dependencies, id string) string {
	short, err := dependencies.Store.ShortConversationID(ctx, id)
	if err != nil {
		return id
	}
	return short
}

// shortEvent shortens an event key for display, printing the whole key when the lookup fails.
func shortEvent(ctx context.Context, dependencies Dependencies, key string) string {
	short, err := dependencies.Store.ShortEventKey(ctx, key)
	if err != nil {
		return key
	}
	return short
}

// loadCoverageExclusions collects every excluded path or folder recorded across the run's before and after snapshot metadata plus oversized uncovered files.
func loadCoverageExclusions(ctx context.Context, snapshots *snapshot.Store, run store.FileRun) []string {
	exclusions := append([]string{}, run.Uncovered...)
	for _, side := range []string{"before", "after"} {
		metadata, err := snapshots.LoadMetadata(ctx, run.RunID, side)
		if err == nil && metadata != nil {
			exclusions = append(exclusions, metadata.Excluded...)
		}
	}
	if len(exclusions) == 0 {
		return []string{}
	}
	sort.Strings(exclusions)
	return slices.Compact(exclusions)
}

// formatUndoDryRunSummary builds the single-line stderr preview summary naming path count, new files that will disappear, coverage exclusions and recovery status.
func formatUndoDryRunSummary(result undoReport) string {
	pathsText := fmt.Sprintf("%d %s", result.PathCount, report.Plural(result.PathCount, "path", "paths"))
	removeLabel := "new " + report.Plural(result.RemoveCount, "file", "files")
	if result.Action == "redo" {
		removeLabel = report.Plural(result.RemoveCount, "file", "files")
	}
	removeText := fmt.Sprintf("%d %s will be removed", result.RemoveCount, removeLabel)
	exclusionsText := "coverage exclusions: none"
	if len(result.CoverageExclusions) > 0 {
		shown := result.CoverageExclusions
		suffix := ""
		if len(shown) > 5 {
			suffix = fmt.Sprintf(" (+%d more)", len(shown)-5)
			shown = shown[:5]
		}
		exclusionsText = "coverage exclusions: " + strings.Join(shown, ", ") + suffix
	}
	recoveredText := "recovered final snapshot: no"
	if result.RecoveredFinalSnapshot {
		recoveredText = "recovered final snapshot: yes"
	}
	return fmt.Sprintf("uio: preview: %s, %s, %s, %s", pathsText, removeText, exclusionsText, recoveredText)
}

// printUndo writes the text form: one line per file, then a summary and what undo does not cover.
func printUndo(ctx context.Context, dependencies Dependencies, result undoReport) {
	presentation := dependencies.Presentation
	would := ""
	if result.DryRun {
		would = "would be "
		_ = presentation.Line(output.Metadata, formatUndoDryRunSummary(result))
		presentation.Println("Dry run: no file was changed.")
	}
	for _, file := range result.Files {
		if file.Action == "kept" {
			presentation.Println("kept " + file.Path + ": " + file.Reason)
			continue
		}
		presentation.Println(would + file.Action + " " + file.Path)
	}
	changed := len(result.Files) - result.Kept
	verb := map[string]string{"undo": "Undid", "redo": "Redid"}[result.Action]
	if result.DryRun {
		verb = map[string]string{"undo": "Would undo", "redo": "Would redo"}[result.Action]
	}
	if result.Kept > 0 {
		if dependencies.Parent != nil {
			presentation.Println("No files changed. Ask the user to review the conflicts.")
		} else {
			presentation.Println("No files changed for run " + result.RunID + ". Review the conflicts before using --force.")
		}
	} else {
		presentation.Println(fmt.Sprintf("%s the file changes of run %s: %d %s.", verb, shortRun(ctx, dependencies, result.RunID), changed, report.Plural(changed, "file", "files")))
	}
	large, nested := splitUncovered(result.Uncovered)
	if len(large) > 0 {
		presentation.Println("Not covered, because they are larger than 10 MiB: " + strings.Join(large, ", ") + ".")
	}
	if len(nested) > 0 {
		presentation.Println("Not covered, because they are repositories of their own: " + strings.Join(nested, ", ") + ".")
	}
	for _, warning := range uncertaintyWarnings(result.Uncertainty, len(result.Overlapping) > 0) {
		presentation.Println("Warning: " + warning + ".")
	}
	for _, other := range result.Overlapping {
		line := fmt.Sprintf("Warning: conversation %s ran in this project at the same time (run %s)", shortConversation(ctx, dependencies, other.Conversation), shortRun(ctx, dependencies, other.RunID))
		if len(other.Files) > 0 {
			line += " and changed the same files: " + strings.Join(other.Files, ", ")
		}
		presentation.Println(line + ".")
	}
	if result.Kept > 0 {
		return
	}
	if len(result.Commits) > 0 {
		presentation.Println("The run made commits, which undo does not remove:")
		for _, commit := range result.Commits {
			presentation.Println("  " + commit)
		}
	}
	if result.LeftBranch != "" {
		presentation.Println("The run switched away from " + result.LeftBranch + ", which undo does not take back.")
	}
	if result.ResetCommand != "" {
		presentation.Println("To move the branch back too, keeping the restored files: " + result.ResetCommand)
	}
	if result.Action == "undo" {
		presentation.Println("Ignored files and changes outside the project are not restored.")
		if result.ForkEventID != "" {
			presentation.Println("The conversation still holds the run. To continue without it: uio fork --at " + shortEvent(ctx, dependencies, result.ForkEventID))
		}
	}
}
