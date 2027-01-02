package usecase

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/discovery"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/prompt"
	"github.com/RedKenrok/uio-coding-agent/internal/report"
	"github.com/RedKenrok/uio-coding-agent/internal/retention"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/session"
	"github.com/RedKenrok/uio-coding-agent/internal/snapshot"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// Fork branches the conversation at its latest completed run, or at event at when it is not zero, names the branch name and attaches the shell route to it. When workDirectory is non-empty (--here), the fork is pinned to that folder instead of its parent's.
func Fork(ctx context.Context, dependencies Dependencies, conversation store.Conversation, route procinfo.Route, name string, at string, workDirectory string) error {
	label := report.ConversationLabel(ctx, dependencies.Store, conversation)
	var fork store.Conversation
	err := underLease(ctx, dependencies, conversation.ID, func(heldLease *lease) (err error) {
		fork, err = dependencies.Store.ForkInto(ctx, heldLease.run, route, name, at, workDirectory)
		return err
	})
	if err != nil {
		return err
	}
	return dependencies.reporter().Conversation(fork, "Forked "+label+" into "+report.ConversationLabel(ctx, dependencies.Store, fork)+"; this shell now uses the fork.")
}

// Delete deletes the conversation so that it can be restored until cleanup purges it. purge removes it and its subagents from storage now, without undo.
func Delete(ctx context.Context, dependencies Dependencies, conversation store.Conversation, purge bool) error {
	// The label is taken before deletion, while the conversation still counts as live.
	label := report.ConversationLabel(ctx, dependencies.Store, conversation)
	var purged store.Purged
	var roots []string
	err := underLease(ctx, dependencies, conversation.ID, func(heldLease *lease) (err error) {
		if purge {
			if roots, err = dependencies.Store.FileRoots(ctx, conversation.ID); err != nil {
				return err
			}
			if conversation.WorkDir != "" {
				projectRoot := conversation.WorkDir
				if paths, locateErr := discovery.Project(conversation.WorkDir); locateErr == nil && paths.Boundary != "" {
					projectRoot = paths.Boundary
				}
				roots = uniqueAppend(roots, projectRoot)
			}
			purged, err = dependencies.Store.Purge(ctx, heldLease.run, retention.ExplicitVacuumPages)
			return err
		}
		return dependencies.Store.Delete(ctx, heldLease.run)
	})
	if err != nil {
		return err
	}
	if purge {
		// The snapshots hold the content of files the purged runs changed, which a purge promises to remove from disk, so their stores are repacked now rather than at the next cleanup.
		cacheStatus := snapshotCacheStatus{}
		var latestTaken time.Time
		seenRemaining := map[string]bool{}
		var remaining []store.Conversation
		for _, root := range roots {
			_, state, pruneErr := snapshot.StoreOf(ctx, dependencies.DataDirectory, root).PruneProject(ctx, dependencies.Store.FileRunIDs, func(checkCtx context.Context) (bool, error) {
				return dependencies.Store.ProjectSnapshotIdle(checkCtx, root)
			}, true)
			if pruneErr != nil {
				_ = dependencies.Presentation.Line(output.Warning, "uio: the file snapshots of the purged conversation stay until uio cleanup: "+pruneErr.Error())
				continue
			}
			if state.Dropped {
				cacheStatus.Dropped = true
			}
			if state.Exists {
				cacheStatus.Kept = true
				if state.TakenAt.After(latestTaken) {
					latestTaken = state.TakenAt
				}
			}
			projectRemaining, listErr := dependencies.Store.ProjectConversations(ctx, root)
			if listErr == nil {
				for _, item := range projectRemaining {
					if !seenRemaining[item.ID] {
						seenRemaining[item.ID] = true
						remaining = append(remaining, item)
					}
				}
			}
		}
		if cacheStatus.Kept && !latestTaken.IsZero() {
			takenMS := latestTaken.UnixMilli()
			cacheStatus.TakenAtMS = &takenMS
		}
		return reportPurge(ctx, dependencies, conversation, label, purged, cacheStatus, remaining)
	}
	return dependencies.reporter().Write(deleteResult{ConversationChange: report.ConversationResult(conversation)}, func() error {
		dependencies.Presentation.Println("Deleted " + label + ". Undo with: uio restore " + conversation.ID[:min(12, len(conversation.ID))])
		return nil
	})
}

// snapshotCacheStatus describes what happened to the project's latest snapshot cache reference during delete --purge.
type snapshotCacheStatus struct {
	Kept      bool   `json:"kept"`
	Dropped   bool   `json:"dropped"`
	TakenAtMS *int64 `json:"taken_at_ms"`
}

// deleteResult is the JSON of delete. A soft delete reports purged and wal_pending as false, so a script reads the same fields with or without --purge. UpgradeCopy names the copy of the database that the last upgrade kept, which still holds a purged conversation until it expires.
type deleteResult struct {
	report.ConversationChange
	Purged        bool                 `json:"purged"`
	Subagents     int                  `json:"subagents,omitempty"`
	WALPending    bool                 `json:"wal_pending"`
	SnapshotCache *snapshotCacheStatus `json:"snapshot_cache,omitempty"`
	UsageRequests *int                 `json:"usage_requests,omitempty"`
	NextCommand   *string              `json:"next_command,omitempty"`
	UpgradeCopy   *store.UpgradeCopy   `json:"upgrade_copy,omitempty"`
	// RecordedFolder is the folder of the conversation in the list of folders that commands could change, which a purge keeps.
	RecordedFolder string `json:"recorded_folder,omitempty"`
}

// Restore restores the deleted conversation. nameSet tells a cleared name (--name "") apart from keeping the name it had.
func Restore(ctx context.Context, dependencies Dependencies, conversation store.Conversation, name string, nameSet bool) error {
	err := underLease(ctx, dependencies, conversation.ID, func(heldLease *lease) error {
		return dependencies.Store.Restore(ctx, heldLease.run, name, nameSet)
	})
	if err != nil {
		return err
	}
	if nameSet {
		conversation.Name = name
	}
	return dependencies.reporter().Conversation(conversation, "Restored "+report.ConversationLabel(ctx, dependencies.Store, conversation)+".")
}

// underLease runs change on the conversation under its lease and maps the failures that fork, delete and restore share to exit codes. A conversation that forks still depend on is refused rather than reported as a usage error.
func underLease(ctx context.Context, dependencies Dependencies, conversation string, change func(*lease) error) error {
	err := withLease(ctx, dependencies, conversation, false, func(heldLease *lease) error {
		err := change(heldLease)
		var forked *store.ForkedError
		if errors.As(err, &forked) || errors.Is(err, store.ErrReferenced) {
			return exitcode.With(core.ExitRefused, err)
		}
		if err != nil {
			return exitcode.With(exitcode.For(ctx, err, core.ExitUsage), err)
		}
		return nil
	})
	if err != nil {
		return leaseFailure(ctx, err, core.ExitFailure)
	}
	return nil
}

// purgeNextCommand returns the shortest command that removes what remains for this project without removing recent conversations of other projects.
func purgeNextCommand(cache snapshotCacheStatus, purged store.Purged, remaining []store.Conversation) string {
	var steps []string
	if cache.Kept && len(remaining) > 0 && len(remaining) <= 3 {
		for _, item := range remaining {
			steps = append(steps, "uio delete --purge "+item.ID[:min(12, len(item.ID))])
		}
	}
	if purged.UsageRequests > 0 || purged.WALPending {
		steps = append(steps, "uio cleanup")
	}
	return strings.Join(steps, " && ")
}

// reportPurge says what a purge removed and what stays behind: snapshot cache state, orphaned accounting rows, parent fork history, pending WAL checkpoint, upgrade copy, and the shortest command to remove the rest for this project.
func reportPurge(ctx context.Context, dependencies Dependencies, conversation store.Conversation, label string, purged store.Purged, cache snapshotCacheStatus, remaining []store.Conversation) error {
	// A dry run only reports the copy; the copy is the way back after an upgrade, so a purge does not remove it.
	upgradeCopy := dependencies.Store.ExpireUpgradeCopies(time.Now(), true)
	usageRequests := purged.UsageRequests
	nextCommand := purgeNextCommand(cache, purged, remaining)
	var nextCommandPtr *string
	if nextCommand != "" {
		nextCommandPtr = &nextCommand
	}
	value := deleteResult{
		ConversationChange: report.ConversationResult(conversation),
		Purged:             true,
		Subagents:          purged.Subagents,
		WALPending:         purged.WALPending,
		SnapshotCache:      &cache,
		UsageRequests:      &usageRequests,
		NextCommand:        nextCommandPtr,
		UpgradeCopy:        upgradeCopy,
		RecordedFolder:     recordedFolder(ctx, dependencies, conversation.WorkDir),
	}
	return dependencies.reporter().Write(value, func() error {
		removed := "Purged " + label + ". This cannot be undone."
		if purged.Subagents > 0 {
			removed += fmt.Sprintf(" Removed %d %s.", purged.Subagents, report.Plural(purged.Subagents, "subagent conversation", "subagent conversations"))
		}
		if cache.Dropped && !cache.Kept {
			removed += " Dropped the project snapshot cache (last conversation of this project)."
		}
		if purged.Parent.ID != "" {
			removed += " History before the fork stays in " + report.ConversationLabel(ctx, dependencies.Store, purged.Parent) + "."
		}
		if cache.Kept {
			taken := ""
			if cache.TakenAtMS != nil {
				taken = " (taken " + time.UnixMilli(*cache.TakenAtMS).Format("2006-01-02 15:04") + ")"
			}
			removed += " The project snapshot cache stays" + taken + " while other conversations in this project remain."
		}
		if purged.UsageRequests > 0 {
			removed += fmt.Sprintf(" %d accounting %s for this project %s in storage (project path and counters, without text or IDs).", purged.UsageRequests, report.Plural(purged.UsageRequests, "row", "rows"), report.Plural(purged.UsageRequests, "stays", "stay"))
		}
		if value.RecordedFolder != "" {
			removed += " The path " + value.RecordedFolder + " stays in the list of folders that commands could change, until the folder is gone."
		}
		if purged.WALPending {
			removed += " Removed content stays in the write-ahead log until the next prompt or uio cleanup ends while no other uio is active."
		}
		if upgradeCopy != nil {
			removed += " The copy of the database from the last upgrade still holds it until " + time.UnixMilli(upgradeCopy.RemoveAtMS).Format("2006-01-02") + "; delete " + upgradeCopy.Path + " to remove it now."
		}
		dependencies.Presentation.Println(removed)
		if nextCommand != "" {
			dependencies.Presentation.Println("To remove the rest for this project: " + nextCommand)
		}
		return nil
	})
}

// retentionPolicy is the retention policy of the settings, for a manual or an automatic pass. The settings count in days and the policy in hours.
func retentionPolicy(settings config.Settings, automatic bool) retention.Policy {
	return retention.Policy{InactiveHours: settings.Retention.InactiveDays * 24, DeletedHours: settings.Retention.DeletedDays * 24, Automatic: automatic}
}

// Cleanup applies the retention policy now. It first takes every stale lease, which finalizes runs that died holding one, so their conversations become eligible. dryRun reports what would be purged and changes nothing. olderThanHours, when set, replaces both the inactivity period and the restore window of deleted conversations for this pass, because a user who needs space wants deleted conversations gone first; that pass also vacuums the whole free list, so the size it reports holds no free pages. usage also removes the request records that purged conversations left behind: all of them, or with olderThanHours those of requests that started that long ago.
func Cleanup(ctx context.Context, dependencies Dependencies, dryRun bool, olderThanHours *int, usage bool) error {
	conversationStore, catalog := dependencies.Store, dependencies.Catalog
	var blocked error
	if !dryRun {
		var err error
		if blocked, err = recoverStaleLeases(ctx, dependencies); err != nil {
			return exitcode.With(core.ExitFailure, err)
		}
		// This comes before the pass, which measures the size. The database works with any page size, so a failure only leaves the larger pages until the next cleanup.
		_ = conversationStore.SmallPages(ctx)
	}
	policy := retentionPolicy(catalog.Settings, false)
	if olderThanHours != nil {
		policy.InactiveHours, policy.DeletedHours, policy.ReclaimAll = *olderThanHours, *olderThanHours, true
	}
	if usage {
		policy.UsageAgeHours = new(int)
		if olderThanHours != nil {
			policy.UsageAgeHours = olderThanHours
		}
	}
	result, err := collect(ctx, conversationStore, policy, dryRun)
	if err != nil {
		if store.IsDatabaseBusy(err) {
			err = fmt.Errorf("maintenance database is busy; retry later: %w", err)
		}
		return exitcode.With(exitcode.For(ctx, err, core.ExitFailure), err)
	}
	idleAge := sandbox.IdleCacheAge
	if olderThanHours != nil {
		idleAge = min(idleAge, time.Duration(*olderThanHours)*time.Hour)
	}
	folders, err := sandboxLeftovers(ctx, dependencies, idleAge, dryRun)
	if err != nil {
		return exitcode.With(exitcode.For(ctx, err, core.ExitFailure), err)
	}
	snapshotBytes, pruneErr := pruneSnapshots(ctx, dependencies, dryRun)
	upgradeCopy := conversationStore.ExpireUpgradeCopies(time.Now(), dryRun)
	prompts := conversationStore.ExpireSavedPrompts(time.Now(), time.Duration(policy.InactiveHours)*time.Hour, dryRun)
	if err = reportCleanup(dependencies, result, folders, snapshotBytes, upgradeCopy, prompts, dryRun, usage); err != nil {
		return err
	}
	if blocked != nil {
		return exitcode.With(core.ExitFailure, blocked)
	}
	if pruneErr != nil {
		return exitcode.With(exitcode.For(ctx, pruneErr, core.ExitFailure), pruneErr)
	}
	return nil
}

// ForgetFolder removes one folder from the list of folders that commands could change, so links in it count as the user's own again. The user names a folder of the list, in any form that leads to it.
func ForgetFolder(ctx context.Context, dependencies Dependencies, path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return exitcode.With(core.ExitUsage, err)
	}
	folders, err := dependencies.Store.SandboxFolders(ctx)
	if err != nil {
		return exitcode.With(exitcode.For(ctx, err, core.ExitFailure), err)
	}
	folder := absolute
	if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
		folder = resolved
	}
	if !slices.Contains(folders, folder) {
		return exitcode.With(core.ExitUsage, fmt.Errorf("%s is not in the list of folders that commands could change", folder))
	}
	if err = dependencies.Store.ForgetSandboxFolders(ctx, []string{folder}); err != nil {
		return exitcode.With(exitcode.For(ctx, err, core.ExitFailure), err)
	}
	value := struct {
		ForgottenFolder string `json:"forgotten_folder"`
	}{folder}
	return dependencies.reporter().Write(value, func() error {
		dependencies.Presentation.Println("Forgot " + folder + ". uio follows links in it again, unless a conversation still works there or the settings let commands write there.")
		return nil
	})
}

// recordedFolder returns the recorded folder that holds the working directory of a conversation, or an empty string.
func recordedFolder(ctx context.Context, dependencies Dependencies, workDirectory string) string {
	folders, err := dependencies.Store.SandboxFolders(ctx)
	if err != nil || workDirectory == "" {
		return ""
	}
	for _, folder := range folders {
		if sandbox.Inside(workDirectory, []string{folder}) {
			return folder
		}
	}
	return ""
}

// sandboxLeftovers removes the sandbox folders that nothing uses any more, after the retention pass so the private homes of purged conversations go too, and the private caches of projects without a turn for idleAge. It returns them. A dry run only lists them.
func sandboxLeftovers(ctx context.Context, dependencies Dependencies, idleAge time.Duration, dryRun bool) ([]string, error) {
	if dependencies.DataDirectory == "" {
		return []string{}, nil
	}
	if !dryRun {
		recorded, err := dependencies.Store.SandboxFolders(ctx)
		if err != nil {
			return nil, err
		}
		gone := sandbox.GoneFolders(recorded)
		if err = dependencies.Store.ForgetSandboxFolders(ctx, gone); err != nil {
			return nil, err
		}
		// A run can have made a folder again and still have found it in the list, so it goes back.
		stillGone := sandbox.GoneFolders(gone)
		back := slices.DeleteFunc(gone, func(folder string) bool { return slices.Contains(stillGone, folder) })
		if err = dependencies.Store.RecordSandboxFolders(ctx, back); err != nil {
			return nil, err
		}
	}
	directories, err := dependencies.Store.WorkDirectories(ctx)
	if err != nil {
		return nil, err
	}
	// A run may last without a limit, so only the store can tell that the folders of an old run are still in use.
	runs, err := dependencies.Store.ActiveRuns(ctx, "")
	if err != nil {
		return nil, err
	}
	active := make([]string, 0, len(runs))
	for _, run := range runs {
		active = append(active, run.RunID)
	}
	folders := sandbox.Leftovers(dependencies.DataDirectory, directories, active, time.Now())
	since := time.Now().Add(-idleAge).UnixMilli()
	idleCaches := func() ([]sandbox.IdleCache, error) {
		active, err := dependencies.Store.ActiveWorkDirectories(ctx, since)
		return sandbox.IdleCaches(dependencies.DataDirectory, directories, active), err
	}
	caches, err := idleCaches()
	if err != nil {
		return nil, err
	}
	if dryRun {
		listed := append([]string{}, folders...)
		for _, cache := range caches {
			listed = append(listed, cache.Path())
		}
		return listed, nil
	}
	removed := []string{}
	for _, cache := range caches {
		// A run can have started in the project while another cache was removed.
		if still, err := idleCaches(); err != nil || !slices.Contains(still, cache) {
			continue
		}
		if cache.Remove() == nil {
			removed = append(removed, cache.Path())
		}
	}
	for _, folder := range folders {
		// A folder that cannot be removed now is tried again by the next cleanup, so it does not fail this one.
		if sandbox.Remove(folder) == nil {
			removed = append(removed, folder)
		}
	}
	return removed, nil
}

// pruneSnapshots lets each project's snapshot store drop the snapshots of runs whose conversations are gone, after the retention pass and the removal of unused project folders, and returns the size of the stores that are left. A store that cannot be pruned does not stop the others, and the error names it. A dry run only measures them.
func pruneSnapshots(ctx context.Context, dependencies Dependencies, dryRun bool) (int64, error) {
	if dependencies.DataDirectory == "" {
		return 0, nil
	}
	stores := snapshot.Stores(dependencies.DataDirectory)
	var failures []error
	if !dryRun && len(stores) > 0 && snapshot.Available() {
		roots, err := dependencies.Store.SnapshotRoots(ctx)
		if err != nil {
			return 0, err
		}
		stores = snapshot.ProjectStores(ctx, dependencies.DataDirectory, roots)
		for _, snapshots := range stores {
			if _, err := snapshots.Prune(ctx, dependencies.Store.FileRunIDs, true); err != nil {
				failures = append(failures, fmt.Errorf("the file snapshots in %s could not be cleaned up: %w", snapshots.Directory(), err))
			}
		}
	}
	var total int64
	for _, snapshots := range stores {
		total += snapshots.Size()
	}
	return total, errors.Join(failures...)
}

// keptReasons words each reason a conversation was kept for the text report. The JSON report uses the keys themselves.
var keptReasons = map[string]string{
	retention.KeptRunning:  "used by a running or unfinished prompt",
	retention.KeptAttached: "attached to a running shell",
	retention.KeptSubagent: "linked to a subagent run",
	retention.KeptFork:     "a surviving fork reads its history",
}

// cleanupScheduleRow is one surviving conversation's cleanup outlook in cleanup --dry-run --json: when age rules first allow removal and what protection currently keeps it.
type cleanupScheduleRow struct {
	Conversation string  `json:"conversation_id"`
	EligibleAtMS *int64  `json:"eligible_at_ms"`
	KeptBy       *string `json:"kept_by"`
}

// reportCleanup writes what a cleanup pass purged, or would purge on a dry run, as text or as the JSON object of the JSON reference.
func reportCleanup(dependencies Dependencies, result retention.Report, sandboxFolders []string, snapshotBytes int64, upgradeCopy *store.UpgradeCopy, savedPrompts []string, dryRun, usage bool) error {
	var schedule []cleanupScheduleRow
	if dryRun {
		schedule = make([]cleanupScheduleRow, 0, len(result.Outlooks))
		for _, outlook := range result.Outlooks {
			var keptBy *string
			if outlook.KeptBy != "" {
				reason := outlook.KeptBy
				keptBy = &reason
			}
			schedule = append(schedule, cleanupScheduleRow{Conversation: outlook.ID, EligibleAtMS: outlook.EligibleAtMS, KeptBy: keptBy})
		}
	}
	value := struct {
		Conversations  []string       `json:"conversations"`
		Attachments    int            `json:"attachments"`
		Deferred       int            `json:"deferred"`
		Kept           map[string]int `json:"kept"`
		BytesBefore    int64          `json:"bytes_before"`
		BytesAfter     int64          `json:"bytes_after"`
		WALPending     bool           `json:"wal_pending"`
		SandboxFolders []string       `json:"sandbox_folders"`
		SnapshotBytes  int64          `json:"snapshot_bytes"`
		// UpgradeCopy is the copy of the database the last upgrade kept, or null when there is none.
		UpgradeCopy *store.UpgradeCopy `json:"upgrade_copy"`
		// SavedPrompts are the prompt files of uio --edit that were never sent and outlived retention.inactive_days.
		SavedPrompts []string `json:"saved_prompts"`
		// UsageRequests is null without --usage, so a script can tell "removed none" from "not asked".
		UsageRequests *int `json:"usage_requests"`
		// Schedule lists each surviving conversation's eligibility date and protection on --dry-run, or null on a real pass.
		Schedule []cleanupScheduleRow `json:"schedule"`
	}{result.Conversations, result.Attachments, result.Deferred, result.Kept, result.BytesBefore, result.BytesAfter, result.WALPending, sandboxFolders, snapshotBytes, upgradeCopy, savedPrompts, nil, schedule}
	if usage {
		value.UsageRequests = &result.UsageRequests
	}
	// Scripts read an empty list and an empty object more easily than null.
	if value.Conversations == nil {
		value.Conversations = []string{}
	}
	if value.Kept == nil {
		value.Kept = map[string]int{}
	}
	return dependencies.reporter().Write(value, func() error {
		printCleanup(dependencies.Presentation, result, dryRun)
		if count := len(sandboxFolders); count > 0 {
			verb := "Removed"
			if dryRun {
				verb = "Would remove"
			}
			dependencies.Presentation.Println(fmt.Sprintf("%s %d unused shell sandbox %s.", verb, count, report.Plural(count, "folder", "folders")))
		}
		if usage {
			verb := "Removed"
			if dryRun {
				verb = "Would remove"
			}
			dependencies.Presentation.Println(fmt.Sprintf("%s %d request %s of purged conversations.", verb, result.UsageRequests, report.Plural(result.UsageRequests, "record", "records")))
		}
		if snapshotBytes > 0 {
			dependencies.Presentation.Println("File snapshots for undo: " + textutil.Size(snapshotBytes) + ".")
		}
		printUpgradeCopy(dependencies.Presentation, upgradeCopy, dryRun)
		if count := len(savedPrompts); count > 0 {
			verb := "Removed"
			if dryRun {
				verb = "Would remove"
			}
			dependencies.Presentation.Println(fmt.Sprintf("%s %d unsent %s from uio --edit.", verb, count, report.Plural(count, "prompt", "prompts")))
		}
		return nil
	})
}

// printUpgradeCopy reports the copy of the database that the last upgrade kept: that it was removed, or until when it stays, so the user knows both what uses the space and how long going back stays possible.
func printUpgradeCopy(presentation *output.Presentation, upgradeCopy *store.UpgradeCopy, dryRun bool) {
	switch {
	case upgradeCopy == nil:
	case upgradeCopy.Removed && dryRun:
		presentation.Println("Would remove the database copy from the last upgrade (" + textutil.Size(upgradeCopy.Bytes) + ").")
	case upgradeCopy.Removed:
		presentation.Println("Removed the database copy from the last upgrade (" + textutil.Size(upgradeCopy.Bytes) + ").")
	default:
		presentation.Println("Database copy from the last upgrade: " + textutil.Size(upgradeCopy.Bytes) + ", kept until " + time.UnixMilli(upgradeCopy.RemoveAtMS).Format("2 January 2006") + " (" + upgradeCopy.Path + ").")
	}
}

// printCleanup writes the text report: the purged conversations, what was kept and why, and the database size.
func printCleanup(presentation *output.Presentation, result retention.Report, dryRun bool) {
	verb := "Purged"
	if dryRun {
		verb = "Would purge"
		presentation.Println("Dry run: nothing was removed. Later activity may change the result.")
	}
	count := len(result.Conversations)
	if count == 0 {
		presentation.Println(verb + " 0 conversations.")
	} else {
		presentation.Println(fmt.Sprintf("%s %d %s:", verb, count, report.Plural(count, "conversation", "conversations")))
		// A long purge would otherwise flood the terminal with IDs nobody reads one by one.
		shown := min(count, 20)
		for _, id := range result.Conversations[:shown] {
			presentation.Println("  " + id)
		}
		if count > shown {
			presentation.Println(fmt.Sprintf("  … and %d more", count-shown))
		}
	}
	if result.Attachments > 0 || result.Prompts > 0 {
		presentation.Println(fmt.Sprintf("Also: %d %s and %d %s.", result.Attachments, report.Plural(int(result.Attachments), "old shell attachment", "old shell attachments"), result.Prompts, report.Plural(int(result.Prompts), "unused prompt", "unused prompts")))
	}
	reasons := make([]string, 0, len(result.Kept))
	for reason := range result.Kept {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	for _, reason := range reasons {
		presentation.Println(fmt.Sprintf("%d kept: %s.", result.Kept[reason], keptReasons[reason]))
	}
	if dryRun {
		if len(result.Outlooks) > 0 {
			presentation.Println("Cleanup schedule (eligible means automatic cleanup may remove a conversation once unprotected, not that it is removed immediately):")
			shown := min(len(result.Outlooks), 20)
			for _, outlook := range result.Outlooks[:shown] {
				line := "  " + outlook.ID
				if outlook.EligibleAtMS != nil {
					line += "  eligible from " + time.UnixMilli(*outlook.EligibleAtMS).Format("2006-01-02 15:04")
				}
				if outlook.KeptBy != "" {
					line += " (kept: " + keptReasons[outlook.KeptBy] + ")"
				}
				presentation.Println(line)
			}
			if len(result.Outlooks) > shown {
				presentation.Println(fmt.Sprintf("  … and %d more", len(result.Outlooks)-shown))
			}
		}
		presentation.Println("Database size: " + textutil.Size(result.BytesBefore) + ".")
		return
	}
	sentence := fmt.Sprintf("Freed %s (%s to %s).", textutil.Size(max(result.BytesBefore-result.BytesAfter, 0)), textutil.Size(result.BytesBefore), textutil.Size(result.BytesAfter))
	// A reader blocked the checkpoint, so the file on disk still has its old size.
	if result.WALPending {
		sentence += " Space returns once no other uio is reading."
	}
	presentation.Println(sentence)
}

// recoverStaleLeases takes every lease whose owner process has stopped, which finalizes the run that died holding it, the way the next prompt in that conversation would. Until then the lease protects the conversation, so cleanup could never remove a conversation whose process was killed. A lease another process holds right now is not stale after all, so that conversation is skipped. A conversation that cannot be recovered keeps its lease, which protects it, and does not stop the others: blocked names each of them, and err reports a failure of the whole step.
func recoverStaleLeases(ctx context.Context, dependencies Dependencies) (blocked, err error) {
	ids, err := staleLeases(ctx, dependencies.Store, procinfo.Alive)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		err = withLease(ctx, dependencies, id, false, func(*lease) error { return nil })
		var busy *store.BusyError
		if ctx.Err() != nil {
			return blocked, ctx.Err()
		}
		if err != nil && !errors.As(err, &busy) {
			blocked = errors.Join(blocked, fmt.Errorf("conversation %s was skipped, because it cannot be recovered: %w", id, err))
		}
	}
	return blocked, nil
}

// automaticCleanup runs a bounded retention pass after a primary run when the last automatic pass is old enough. It never fails the run: errors only end the pass early. settings are the run's, which can differ from the catalog the dependencies carry.
func automaticCleanup(dependencies Dependencies, settings config.Settings) {
	conversationStore, dataDirectory, presentation, hold := dependencies.Store, dependencies.DataDirectory, dependencies.Presentation, core.PauseFunc(dependencies.at)
	ctx, cancel := context.WithTimeout(context.Background(), retention.AutomaticBudget)
	defer cancel()
	token, err := conversationStore.ClaimAutomaticCleanup(ctx, settings.Retention.AutoCleanupHours)
	if err != nil || token == "" {
		return
	}
	defer func() {
		finish, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		// The automatic claim expires; failing to finish it must not replace the run result.
		_ = conversationStore.FinishAutomaticCleanup(finish, token)
	}()
	if err = hold(ctx, "after_automatic_cleanup_claim"); err != nil {
		return
	}
	if _, err = recoverStaleLeases(ctx, dependencies); err != nil {
		return
	}
	policy := retentionPolicy(settings, true)
	result, err := collect(ctx, conversationStore, policy, false)
	if err == nil && len(result.Conversations) > 0 && snapshot.Available() {
		// Dropping the references of purged runs takes milliseconds and fits the budget; the repack that removes their content comes with a later snapshot once the store is crowded, or with uio cleanup.
		for _, snapshots := range snapshot.Stores(dataDirectory) {
			_, _ = snapshots.Prune(ctx, conversationStore.FileRunIDs, false)
		}
	}
	conversationStore.ExpireUpgradeCopies(time.Now(), false)
	conversationStore.ExpireSavedPrompts(time.Now(), time.Duration(policy.InactiveHours)*time.Hour, false)
	if settings.Verbose() && err == nil && (len(result.Conversations) > 0 || result.Deferred > 0) {
		_ = presentation.Line(output.Metadata, fmt.Sprintf("uio: automatic cleanup purged %d conversations; %d large conversations deferred to uio cleanup", len(result.Conversations), result.Deferred))
	}
}

// collect runs one retention pass on a dedicated maintenance connection.
func collect(ctx context.Context, conversationStore *store.Store, policy retention.Policy, dryRun bool) (retention.Report, error) {
	maintenance, err := conversationStore.Maintenance(ctx)
	if err != nil {
		return retention.Report{}, err
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = maintenance.Close() }()
	return retention.Collect(ctx, maintenance, procinfo.Alive, policy, dryRun)
}

// CleanupStatus reads what uio status shows about cleanup: when automatic cleanup may remove the conversation and what keeps it, and the storage that only uio cleanup reclaims. It plans an automatic pass without removing anything. A failure returns nil, because status must still show the rest.
func CleanupStatus(ctx context.Context, dependencies Dependencies, conversation string) *report.CleanupStatus {
	policy := retentionPolicy(dependencies.Catalog.Settings, true)
	policy.Focus = conversation
	planned, err := collect(ctx, dependencies.Store, policy, true)
	if err != nil {
		return nil
	}
	status := &report.CleanupStatus{DeferredConversations: planned.Deferred, DeferredBytes: planned.DeferredBytes}
	if planned.Focus != nil {
		status.EligibleAtMS = planned.Focus.EligibleAtMS
		if planned.Focus.KeptBy != "" {
			status.KeptBy = &planned.Focus.KeptBy
		}
	}
	if dependencies.DataDirectory != "" {
		for _, snapshots := range snapshot.Stores(dependencies.DataDirectory) {
			if snapshots.Crowded() {
				status.CrowdedSnapshotStores++
			}
		}
	}
	return status
}

// refreshResult is the JSON form of "uio status --refresh".
type refreshResult struct {
	ConversationID string                     `json:"conversation_id"`
	Refreshed      bool                       `json:"refreshed"`
	Instructions   []report.InstructionStatus `json:"instructions"`
}

// RefreshInstructions reads the current AGENTS.md files for conversation and queues an additive notice so the next prompt appends the refreshed instructions after history without rewriting the cached prompt prefix.
func RefreshInstructions(ctx context.Context, dependencies Dependencies, conversation store.Conversation) error {
	if conversation.WorkDir == "" {
		return exitcode.With(core.ExitUsage, errors.New("conversation has no admitted messages yet; send a prompt first"))
	}
	paths, err := discovery.Locate(conversation.WorkDir)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	catalog := dependencies.Catalog
	files, warnings, err := session.DiscoverInstructions(paths, filepath.Dir(catalog.Path), catalog.Limits.Instructions, catalog.Sandbox.Hidden())
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	for _, warning := range warnings {
		if strings.Contains(warning, "truncated") || strings.Contains(warning, "refused") || catalog.Verbose() {
			_ = dependencies.Presentation.Line(output.Warning, "uio: "+warning)
		}
	}
	encodedFiles, err := textutil.EncodeJSON(files)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	notice := core.InstructionsRefreshedNotice(prompt.InstructionsRefresh(conversation.WorkDir, files), encodedFiles)
	err = underLease(ctx, dependencies, conversation.ID, func(heldLease *lease) error {
		return dependencies.Store.QueueInstructionsRefresh(ctx, heldLease.run, notice)
	})
	if err != nil {
		return err
	}
	statuses := make([]report.InstructionStatus, 0, len(files))
	names := make([]string, 0, len(files))
	for _, file := range files {
		display := file.Path
		if file.Scope != "global" {
			if relative, found := strings.CutPrefix(file.Path, strings.TrimSuffix(paths.Boundary, "/")+"/"); found {
				display = relative
			}
		}
		statuses = append(statuses, report.InstructionStatus{Path: display, Scope: file.Scope, State: "refreshed"})
		names = append(names, display)
	}
	return dependencies.reporter().Write(refreshResult{ConversationID: conversation.ID, Refreshed: true, Instructions: statuses}, func() error {
		if len(names) == 0 {
			dependencies.Presentation.Println("Refreshed instructions for the next prompt: no AGENTS.md files found.")
			return nil
		}
		dependencies.Presentation.Println("Refreshed instructions for the next prompt: " + strings.Join(names, ", ") + ".")
		return nil
	})
}
