package usecase

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/snapshot"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// fileTracker lazily takes the two snapshots of a run's project files that uio undo restores from. Nothing runs until the first command of the run starts, so answer-only prompts pay no snapshot cost and write no file_changes row; when commands run, sync.Once guarantees every command starts only after the first snapshot completes.
type fileTracker struct {
	conversationStore *store.Store
	dataDirectory     string
	hidden            sandbox.Hidden
	snapshots         *snapshot.Store
	run               core.Run
	startOnce         sync.Once
	started           atomic.Bool
	before            snapshot.Snapshot
	err               error
	// policy is the sandbox of the run's commands, or nil without one, and operations the Git operations that were unfinished before the first command.
	policy     *sandbox.Policy
	operations map[sandbox.GitOperation]string
	// presentation takes the warnings that belong before the first command.
	presentation *output.Presentation
}

// trackFiles returns a lazy file tracker for a primary run with tools, or nil when the run cannot change files. No Git process starts until the run launches its first command.
func trackFiles(dependencies Dependencies, run core.Run, tools bool) *fileTracker {
	if dependencies.Parent != nil || !tools || dependencies.DataDirectory == "" {
		return nil
	}
	return &fileTracker{
		conversationStore: dependencies.Store,
		dataDirectory:     dependencies.DataDirectory,
		hidden:            dependencies.Catalog.Sandbox.Hidden(),
		run:               run,
		presentation:      dependencies.Presentation,
	}
}

// ensureStarted takes the run's first snapshot once before the first command executes. Concurrent commands block in startOnce until the snapshot finishes.
func (tracker *fileTracker) ensureStarted() {
	if tracker == nil {
		return
	}
	tracker.startOnce.Do(func() {
		tracker.started.Store(true)
		if tracker.policy != nil {
			tracker.operations = tracker.policy.GitOperations()
			for _, problem := range tracker.policy.UnreadableGit() {
				_ = tracker.presentation.Line(output.Warning, "uio: "+problem+". Check your Git configuration with git config --list")
			}
		}
		// The snapshot must complete even when the run is interrupted at once, so that a command already started cannot change files the snapshot has not seen.
		ctx := context.Background()
		tracker.snapshots, tracker.err = snapshot.Open(ctx, tracker.dataDirectory, tracker.run.WorkDir, tracker.hidden)
		if tracker.err != nil {
			return
		}
		if tracker.err = tracker.conversationStore.OpenFiles(ctx, tracker.run, tracker.snapshots.ProjectRoot(), time.Now()); tracker.err != nil {
			return
		}
		if tracker.before, tracker.err = tracker.snapshots.Take(ctx, tracker.run.ID, "before"); tracker.err != nil {
			// An open row counts as a run in progress for other conversations, so a failed snapshot must not leave one behind.
			tracker.err = errors.Join(tracker.err, tracker.conversationStore.DropOpenFiles(context.WithoutCancel(ctx), tracker.run.ID))
			return
		}
		tracker.err = tracker.conversationStore.BeginFiles(ctx, tracker.run.ID, tracker.before.Tree, tracker.before.Head, tracker.before.Uncovered)
	})
}

// finish takes the second snapshot after a run that launched at least one command and records what changed. Runs that executed no commands skip snapshots and write no file_changes row.
func (tracker *fileTracker) finish(presentation *output.Presentation) {
	if tracker == nil || !tracker.started.Load() {
		return
	}
	tracker.warnGitOperations(presentation)
	err := tracker.err
	if err == nil {
		var unavailable []string
		unavailable, err = completeFiles(context.Background(), tracker.conversationStore, tracker.snapshots, tracker.run.ID, tracker.before.Tree, tracker.before.Uncovered, false)
		if len(unavailable) > 0 {
			_ = presentation.Line(output.Warning, "uio: undo cannot restore "+shortList(unavailable)+", because a snapshot of this run left it out")
		}
	}
	if err == nil || errors.Is(err, snapshot.ErrNoGit) {
		return
	}
	var tooLarge *snapshot.TooLargeError
	if errors.As(err, &tooLarge) {
		if claimNotice(tracker.dataDirectory, tooLarge.Root, "undo-too-large-noticed") {
			_ = presentation.Line(output.Warning, "uio: "+tooLarge.Error())
		}
		return
	}
	_ = presentation.Line(output.Warning, "uio: this run cannot be undone: "+err.Error())
}

// warnGitOperations warns about each rebase, cherry-pick or bisect that the run started and did not finish, or whose remaining steps it changed. The steps can hold commands, which Git runs outside the sandbox when the user continues.
func (tracker *fileTracker) warnGitOperations(presentation *output.Presentation) {
	if tracker.policy == nil {
		return
	}
	after := tracker.policy.GitOperations()
	for _, operation := range slices.SortedFunc(maps.Keys(after), func(first, second sandbox.GitOperation) int {
		return strings.Compare(first.Repository+first.Name, second.Repository+second.Name)
	}) {
		if before, open := tracker.operations[operation]; open && before == after[operation] {
			continue
		}
		_ = presentation.Line(output.Warning, "uio: this run left a "+operation.Name+" open in "+operation.Repository+". Check its remaining steps before you continue it, because they can run commands outside the sandbox.")
	}
}

// claimNotice creates a marker file for a notice in the project's private folder and returns true only the first time, so a fact that stays true prints once per project instead of on every run.
func claimNotice(dataDirectory, root, marker string) bool {
	if dataDirectory == "" || root == "" {
		return true
	}
	folder := sandbox.ProjectFolder(dataDirectory, root)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return true
	}
	file, err := os.OpenFile(filepath.Join(folder, marker), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return !errors.Is(err, os.ErrExist)
	}
	_ = file.Close()
	return true
}

// shortList joins names for a message and only counts those after the fifth.
func shortList(names []string) string {
	const shown = 5
	if len(names) <= shown {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:shown], ", "), len(names)-shown)
}

// completeFiles takes the second snapshot of a run, keeps both snapshots in the store and records the changed files. It returns the changed files that undo cannot restore, because one of the snapshots left them out.
func completeFiles(ctx context.Context, conversationStore *store.Store, snapshots *snapshot.Store, run, before string, uncovered []string, recovered bool) ([]string, error) {
	after, err := snapshots.Take(ctx, run, "after")
	if err != nil {
		return nil, err
	}
	changes, unavailable, err := snapshots.PlanChanges(ctx, run, before, after.Tree)
	if err != nil {
		return nil, err
	}
	if err = snapshots.Keep(ctx, run, before, after.Tree, changes); err != nil {
		return nil, err
	}
	recorded := make([]store.FileChange, len(changes))
	for index, change := range changes {
		recorded[index] = store.FileChange{
			Path:      change.Path,
			Status:    change.Status,
			Recovered: recovered,
			Version:   2,
			Before: &store.PathRecord{
				Coverage: change.BeforeCoverage,
				Mode:     change.BeforeMode,
				Digest:   change.BeforeBlob,
				Perm:     uint32(change.BeforePerm),
			},
			After: &store.PathRecord{
				Coverage: change.AfterCoverage,
				Mode:     change.AfterMode,
				Digest:   change.AfterBlob,
				Perm:     uint32(change.AfterPerm),
			},
		}
	}
	for _, path := range after.Uncovered {
		if !slices.Contains(uncovered, path) {
			uncovered = append(uncovered, path)
		}
	}
	return unavailable, conversationStore.FinishFiles(ctx, run, time.Now(), after.Tree, after.Head, recorded, uncovered)
}

// recoverFiles marks late snapshots because they may include work saved after a crash. Matching the late snapshot cannot prove that the run made those changes.
func recoverFiles(ctx context.Context, conversationStore *store.Store, dataDirectory string, hidden sandbox.Hidden, conversation string) error {
	if dataDirectory == "" {
		return nil
	}
	records, err := conversationStore.UnfinishedFileRuns(ctx, conversation)
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.BeforeTree == "" {
			if err = conversationStore.DropOpenFiles(ctx, record.RunID); err != nil {
				return err
			}
			continue
		}
		snapshots, err := snapshot.Open(ctx, dataDirectory, record.Root, hidden)
		if errors.Is(err, snapshot.ErrNoGit) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err = completeFiles(ctx, conversationStore, snapshots, record.RunID, record.BeforeTree, record.Uncovered, true); err != nil {
			return err
		}
	}
	return nil
}

// trackedTool waits for the run's first snapshot before it launches a command, so no command changes a file the snapshot has not recorded yet.
type trackedTool struct {
	core.Tool
	tracker *fileTracker
}

// Launch ensures the first snapshot has completed before launching the command.
func (tool trackedTool) Launch(ctx context.Context, run core.Run, command core.Command, authorize func(core.Process) error, progress func(string) error) (core.Result, error) {
	tool.tracker.ensureStarted()
	return tool.Tool.Launch(ctx, run, command, authorize, progress)
}
