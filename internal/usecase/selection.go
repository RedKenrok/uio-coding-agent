package usecase

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/snapshot"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// restoreTarget keeps the full run intact so reports can describe the state outside the selection too.
type restoreTarget struct {
	store.FileRun
	Paths []string
}

// pickRun chooses a run before looking at paths. A missing file must never silently select an older run.
func pickRun(runs []store.FileRun, request UndoRequest) (restoreTarget, error) {
	index, err := restoreIndex(runs, request)
	if err != nil {
		return restoreTarget{}, err
	}
	run := runs[index]
	paths, err := selectPaths(run, request)
	if err != nil {
		return restoreTarget{}, err
	}
	if blocker := dependentRun(runs, index, paths, request.Redo); blocker != "" {
		verb := "undo"
		if request.Redo {
			verb = "redo"
		}
		return restoreTarget{}, exitcode.With(core.ExitConflict, fmt.Errorf("run %s changed the same files; %s it first", store.ShortPrefix(blocker, runIDs(runs)...), verb))
	}
	return restoreTarget{run, paths}, nil
}

// restoreIndex walks applied changes in run order and outstanding undo groups in restore order.
func restoreIndex(runs []store.FileRun, request UndoRequest) (int, error) {
	if request.Run != "" {
		return findRun(runs, request.Run)
	}
	index := -1
	for position := len(runs) - 1; position >= 0; position-- {
		run := runs[position]
		if !request.Redo && !run.Undone && len(run.Changes) > 0 {
			return position, nil
		}
		if request.Redo && run.Restore != 0 && (index < 0 || run.Restore > runs[index].Restore) {
			index = position
		}
	}
	if index >= 0 {
		return index, nil
	}
	if request.Redo {
		return -1, exitcode.With(core.ExitUsage, errors.New("nothing to redo: no run of this conversation is undone"))
	}
	message := "nothing to undo: no run of this conversation changed files that undo can restore"
	if len(runs) > 0 {
		if _, nested := splitUncovered(runs[len(runs)-1].Uncovered); len(nested) > 0 {
			message += "; it does not cover the repositories inside the project: " + shortList(nested)
		}
	}
	return -1, exitcode.With(core.ExitUsage, errors.New(message))
}

// splitUncovered tells the oversized files that a run's snapshots left out from the repositories inside the project, which end with a slash.
func splitUncovered(uncovered []string) (large, nested []string) {
	for _, name := range uncovered {
		if strings.HasSuffix(name, "/") {
			nested = append(nested, name)
		} else {
			large = append(large, name)
		}
	}
	return large, nested
}

// noteUncovered tells on stderr which files and repositories a diff cannot show.
func noteUncovered(presentation *output.Presentation, uncovered []string) {
	large, nested := splitUncovered(uncovered)
	if len(large) > 0 {
		_ = presentation.Line(output.Metadata, "uio: not shown, because they are larger than 10 MiB: "+strings.Join(large, ", "))
	}
	if len(nested) > 0 {
		_ = presentation.Line(output.Metadata, "uio: not shown, because they are repositories of their own: "+strings.Join(nested, ", "))
	}
}

// pathSelector matches the literal files and folders given after -- against stored names, the same way for undo, redo and every view of diff.
type pathSelector struct {
	arguments []string
	// matched maps each cleaned name to whether a stored name has matched it yet.
	matched map[string]bool
}

// newPathSelector refuses absolute names and names that leave the project, so no selection can reach outside the snapshots.
func newPathSelector(arguments []string) (*pathSelector, error) {
	selector := &pathSelector{arguments: arguments, matched: map[string]bool{}}
	for _, argument := range arguments {
		name := path.Clean(argument)
		if argument == "" || path.IsAbs(name) || slices.Contains(strings.Split(argument, "/"), "..") {
			return nil, exitcode.With(core.ExitUsage, fmt.Errorf("expected a project-relative path, got %q", argument))
		}
		selector.matched[name] = false
	}
	return selector, nil
}

// active reports whether any name was given; without one, every stored name matches.
func (selector *pathSelector) active() bool { return len(selector.matched) > 0 }

// match reports whether a stored name is selected. Walking each name's parents keeps folder matching literal and independent of the working tree. Every selector that matches is marked, so unmatched can name the ones that matched nothing.
func (selector *pathSelector) match(stored string) bool {
	selected := !selector.active()
	for name := stored; ; name = path.Dir(name) {
		if _, ok := selector.matched[name]; ok {
			selector.matched[name] = true
			selected = true
		}
		if name == "." {
			return selected
		}
	}
}

// unmatched returns the first argument that matched no stored name, or "" when every one matched.
func (selector *pathSelector) unmatched() string {
	for _, argument := range selector.arguments {
		if !selector.matched[path.Clean(argument)] {
			return argument
		}
	}
	return ""
}

// selectPaths matches only stored names, so a missing file can never select an older run.
func selectPaths(run store.FileRun, request UndoRequest) ([]string, error) {
	selector, err := newPathSelector(request.Paths)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, change := range run.Changes {
		if !fs.ValidPath(change.Path) || change.Path == "." {
			return nil, fmt.Errorf("invalid snapshot path %q", change.Path)
		}
		group := run.UndoGroups[change.Path]
		if (group != 0) != request.Redo {
			continue
		}
		if request.Redo && !selector.active() && group != run.Restore {
			continue
		}
		if selector.match(change.Path) {
			paths = append(paths, change.Path)
		}
	}
	if missing := selector.unmatched(); missing != "" {
		return nil, exitcode.With(core.ExitUsage, fmt.Errorf("no matching change for %q in run %s", missing, run.RunID))
	}
	if len(paths) == 0 {
		state := "has no changes to undo"
		if request.Redo {
			state = "is not undone"
		} else if run.Undone {
			state = "is already undone"
		}
		return nil, exitcode.With(core.ExitUsage, fmt.Errorf("run %s %s", run.RunID, state))
	}
	selected := indexPaths(paths)
	for _, change := range run.Changes {
		if !selected.files[change.Path] && selected.related(change.Path) {
			return nil, exitcode.With(core.ExitConflict, fmt.Errorf("file and directory replacement also needs %q; select the whole replacement", change.Path))
		}
	}
	return paths, nil
}

// pathIndex detects file-to-directory replacements without confusing names such as doc and docs.
type pathIndex struct{ files, parents map[string]bool }

// indexPaths records ancestors separately because two siblings do not depend on one another.
func indexPaths(paths []string) pathIndex {
	index := pathIndex{map[string]bool{}, map[string]bool{}}
	for _, name := range paths {
		index.files[name] = true
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			index.parents[parent] = true
		}
	}
	return index
}

// related includes both sides of a file and directory replacement.
func (index pathIndex) related(name string) bool {
	if index.parents[name] {
		return true
	}
	for ; name != "." && name != "/"; name = path.Dir(name) {
		if index.files[name] {
			return true
		}
	}
	return false
}

// dependentRun checks later applied paths for undo, or earlier outstanding paths for redo.
func dependentRun(runs []store.FileRun, index int, paths []string, redo bool) string {
	selected := indexPaths(paths)
	for position, run := range runs {
		if position == index || (position > index) == redo {
			continue
		}
		for _, change := range run.Changes {
			if (run.UndoGroups[change.Path] != 0) == redo && selected.related(change.Path) {
				return run.RunID
			}
		}
	}
	return ""
}

// restoreCommand pins the run and quotes each literal name so retrying cannot expand a wildcard or select extra files.
func restoreCommand(action, conversation, run, flag string, paths []string) string {
	command := "uio " + action + " -c " + conversation + " --run " + run + " " + flag
	if len(paths) > 0 {
		var names []string
		for _, name := range paths {
			names = append(names, textutil.ShellQuote(name))
		}
		command += " -- " + strings.Join(names, " ")
	}
	return command
}

// interruptedRestore keeps recovery instructions identical for an unrelated prompt and a mismatched retry.
func interruptedRestore(conversation string, pending store.PendingRestore) error {
	return exitcode.With(core.ExitConflict, fmt.Errorf("interrupted %s; inspect with %s, then repeat without --dry-run to finish", pending.Action, restoreCommand(pending.Action, conversation, pending.RunID, "--dry-run", pending.Paths)))
}

// retryTarget compares expanded groups, not argument spelling. A directory and an explicit list of its files can represent the same retry.
func retryTarget(runs []store.FileRun, request UndoRequest, pending store.PendingRestore, conversation string) (restoreTarget, error) {
	target, err := pickRun(runs, request)
	if pending.ID == 0 {
		return target, err
	}
	matches := slices.Equal(pending.Paths, target.Paths)
	if pending.Paths == nil {
		matches = len(target.Paths) == len(target.Changes)
	}
	if err != nil || !matches {
		return restoreTarget{}, interruptedRestore(conversation, pending)
	}
	return target, nil
}

// snapshotChanges checks that the original trees and coverage metadata still supply the entire selection before any file checks or writes.
func (target restoreTarget) snapshotChanges(ctx context.Context, snapshots *snapshot.Store) ([]snapshot.Change, error) {
	changes, unavailable, err := snapshots.PlanChanges(ctx, target.RunID, target.BeforeTree, target.AfterTree)
	if err != nil {
		return nil, err
	}
	selected := indexPaths(target.Paths)
	var blocked []string
	for _, relativePath := range unavailable {
		if selected.files[relativePath] {
			blocked = append(blocked, relativePath)
		}
	}
	if len(blocked) > 0 {
		return nil, exitcode.With(core.ExitRefused, fmt.Errorf("cannot restore %s: path was outside snapshot coverage", strings.Join(blocked, ", ")))
	}
	changes = slices.DeleteFunc(changes, func(change snapshot.Change) bool { return !selected.files[change.Path] })
	if len(changes) != len(target.Paths) {
		return nil, errors.New("snapshot does not match the recorded selection")
	}
	// If the snapshot store lacks metadata refs (for example after a manual copy), fall back to versioned per-path records stored in SQLite.
	recordedByPath := make(map[string]store.FileChange, len(target.Changes))
	for _, recorded := range target.Changes {
		recordedByPath[recorded.Path] = recorded
	}
	for index := range changes {
		recorded, ok := recordedByPath[changes[index].Path]
		if !ok || recorded.Version < 2 {
			continue
		}
		if changes[index].BeforeCoverage == snapshot.CoverageUnknown && recorded.Before != nil {
			changes[index].BeforeCoverage = recorded.Before.Coverage
			changes[index].BeforePerm = fs.FileMode(recorded.Before.Perm) & fs.ModePerm
		}
		if changes[index].AfterCoverage == snapshot.CoverageUnknown && recorded.After != nil {
			changes[index].AfterCoverage = recorded.After.Coverage
			changes[index].AfterPerm = fs.FileMode(recorded.After.Perm) & fs.ModePerm
		}
	}
	if err = snapshots.CheckParents(target.Paths); err != nil {
		return nil, exitcode.With(core.ExitConflict, err)
	}
	return changes, nil
}

// openReportSnapshots checks the agent's selection before Git reads content. Git tracks files the sandbox can hide, and an empty path list requests the entire patch.
func openReportSnapshots(ctx context.Context, dependencies Dependencies, conversation store.Conversation, run *store.FileRun, paths []string) (*snapshot.Store, error) {
	hidden := dependencies.Catalog.Sandbox.Hidden()
	if parent := dependencies.Parent; parent != nil {
		root, err := snapshot.Root(conversation.WorkDir)
		if err != nil || run.Conversation != parent.Conversation || run.Root != root {
			return nil, exitcode.With(core.ExitRefused, errors.New("file changes outside this run's project are not available to agents"))
		}
		if len(paths) == 0 {
			for _, change := range run.Changes {
				paths = append(paths, change.Path)
			}
		}
		for _, name := range paths {
			if hidden.Match(name) {
				return nil, exitcode.With(core.ExitRefused, errors.New("the selection includes files hidden from this agent"))
			}
		}
		run.Uncovered = slices.DeleteFunc(run.Uncovered, hidden.Match)
	}
	snapshots, err := snapshot.Open(ctx, dependencies.DataDirectory, run.Root, hidden)
	if err != nil {
		return nil, exitcode.With(core.ExitFailure, err)
	}
	return snapshots, nil
}
