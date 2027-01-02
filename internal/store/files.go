package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// PathRecord records one side of a changed file for the restore planner.
type PathRecord struct {
	// Coverage is "captured", "absent", or "unknown".
	Coverage string `json:"coverage"`
	// Mode is the Git file mode ("100644", "100755", or "120000"), empty when absent.
	Mode string `json:"mode,omitempty"`
	// Digest is the raw content digest (Git raw blob SHA-1) of the file on this side, empty when absent.
	Digest string `json:"digest,omitempty"`
	// Perm is the POSIX permission bits for a regular file, zero when absent or symlink.
	Perm uint32 `json:"perm,omitempty"`
}

// FileChange is one file a run changed, relative to the project root.
type FileChange struct {
	Path string `json:"path"`
	// Status is "added", "modified" or "deleted".
	Status string `json:"status"`
	// State is added to diff reports only. Snapshots never store mutable restore state.
	State string `json:"state,omitempty"`
	// Recovered flags a late snapshot so a later command cannot silently undo unrelated work.
	Recovered bool `json:"recovered,omitempty"`
	// Version is 2 when Before and After carry per-path coverage, raw digest, and permission metadata. Zero means an older record without coverage evidence.
	Version int `json:"version,omitempty"`
	// Before and After hold the recorded per-path state on each side of the run.
	Before *PathRecord `json:"before,omitempty"`
	After  *PathRecord `json:"after,omitempty"`
	// Permissions is added to diff reports only, for a file whose permission bits changed.
	Permissions *PermissionChange `json:"permissions,omitempty"`
}

// PermissionChange is a change of a file's permission bits, written in octal such as "0600". A Git patch records only whether a file is executable, so InPatch says whether the patch holds the whole change.
type PermissionChange struct {
	Before  string `json:"before"`
	After   string `json:"after"`
	InPatch bool   `json:"in_patch"`
}

// RestoredFile is what an undo or redo did to one file: "restored", "removed", "recreated", or "kept" when the file changed after the run and was left alone.
type RestoredFile struct {
	Path   string `json:"path"`
	Action string `json:"action"`
	Reason string `json:"reason,omitempty"`
}

// FileRestore is one undo or redo, as the next user message reports it to the model.
type FileRestore struct {
	// Action is "undo" or "redo".
	Action string         `json:"action"`
	Files  []RestoredFile `json:"files"`
}

// FileRun is the record of the files one run changed.
type FileRun struct {
	RunID        string
	Conversation string
	// Root is the project folder the snapshots cover.
	Root string
	// Started and Finished are when the snapshots were taken; Finished is zero until the second one.
	Started, Finished time.Time
	// BeforeTree and AfterTree name the snapshots in the project's private store; AfterTree is empty until the second one.
	BeforeTree, AfterTree string
	// BeforeHead and AfterHead are the project's HEAD commits, empty outside Git.
	BeforeHead, AfterHead string
	Changes               []FileChange
	// Uncovered lists the files left out of the snapshots for their size.
	Uncovered []string
	// UndoGroups maps each outstanding path to the undo that removed it. Restore is the newest group still outstanding.
	UndoGroups map[string]int64
	Restore    int64
	Undone     bool
	// Overlapped is set once a run of another conversation in the same folder overlapped this one in time, and stays set after that run's record is deleted.
	Overlapped bool
}

// fileRunColumns are the columns scanFileRun reads, in its order.
const fileRunColumns = `f.run_id, f.conversation_id, f.root, f.started_at_ms, f.finished_at_ms, f.before_tree, f.after_tree, f.before_head, f.after_head, f.changes_json, f.uncovered_json, f.overlapped,
	(SELECT json_group_array(json_object('id',id,'action',action,'paths',json(selection_json))) FROM
		(SELECT id, action, selection_json FROM file_restores r WHERE r.run_id=f.run_id AND r.pending=0 ORDER BY id))`

// OpenFiles records that a run is about to take its first snapshot in root. The row exists before the snapshot does, so a purge of another conversation that ran meanwhile marks this run as overlapped even while the snapshot is still being taken.
func (store *Store) OpenFiles(ctx context.Context, run core.Run, root string, started time.Time) error {
	_, err := store.DB.ExecContext(ctx, `INSERT INTO file_changes(run_id,conversation_id,root,started_at_ms,before_tree) VALUES (?,?,?,?,'')`, run.ID, run.Conversation, root, started.UnixMilli())
	if err != nil {
		return err
	}
	return markOverlaps(ctx, store.DB, run.ID)
}

// BeginFiles records the snapshot taken before a run changed anything, in the row OpenFiles wrote.
func (store *Store) BeginFiles(ctx context.Context, run string, tree, head string, uncovered []string) error {
	encoded, err := json.Marshal(uncovered)
	if err != nil {
		return err
	}
	_, err = store.DB.ExecContext(ctx, `UPDATE file_changes SET before_tree=?, before_head=?, uncovered_json=? WHERE run_id=? AND before_tree=''`, tree, nullable(head), string(encoded), run)
	return err
}

// DropOpenFiles removes the row of a run that never finished its first snapshot. No command of such a run started, because commands wait for that snapshot, so there is nothing to restore.
func (store *Store) DropOpenFiles(ctx context.Context, run string) error {
	_, err := store.DB.ExecContext(ctx, `DELETE FROM file_changes WHERE run_id=? AND before_tree=''`, run)
	return err
}

// overlapSpan is the condition that the file_changes row p overlapped the row s in time, in the same folder and another conversation. A run that has not finished counts as running until now.
const overlapSpan = `p.root=s.root AND p.conversation_id<>s.conversation_id AND p.started_at_ms<=COALESCE(s.finished_at_ms, CAST(unixepoch('subsec')*1000 AS INTEGER)) AND COALESCE(p.finished_at_ms, CAST(unixepoch('subsec')*1000 AS INTEGER))>=s.started_at_ms`

// execer is a database handle or connection that runs a statement, so markOverlaps works both alone and inside a purge's transaction.
type execer interface {
	ExecContext(ctx context.Context, query string, arguments ...any) (sql.Result, error)
}

// markOverlaps sets the overlapped flag on a run and on every run of another conversation that overlapped it. Both sides are marked, so the evidence survives when either record is deleted later.
func markOverlaps(ctx context.Context, querier execer, run string) error {
	_, err := querier.ExecContext(ctx, `UPDATE file_changes SET overlapped=1 WHERE overlapped=0 AND run_id IN (
		SELECT p.run_id FROM file_changes s JOIN file_changes p ON `+overlapSpan+` WHERE s.run_id=?
		UNION SELECT s.run_id FROM file_changes s JOIN file_changes p ON `+overlapSpan+` WHERE s.run_id=?)`, run, run)
	return err
}

// FinishFiles fills the missing second snapshot once, including when recovery supplies it.
func (store *Store) FinishFiles(ctx context.Context, run string, finished time.Time, tree, head string, changes []FileChange, uncovered []string) error {
	if changes == nil {
		changes = []FileChange{}
	}
	encodedChanges, err := json.Marshal(changes)
	if err != nil {
		return err
	}
	encodedUncovered, err := json.Marshal(uncovered)
	if err != nil {
		return err
	}
	_, err = store.DB.ExecContext(ctx, `UPDATE file_changes SET finished_at_ms=?, after_tree=?, after_head=?, changes_json=?, uncovered_json=? WHERE run_id=? AND after_tree IS NULL`, finished.UnixMilli(), tree, nullable(head), string(encodedChanges), string(encodedUncovered), run)
	if err != nil {
		return err
	}
	// A run that started after this one began is marked by its own OpenFiles; checking again at the end also covers a run whose record appeared in between by another path, such as recovery.
	return markOverlaps(ctx, store.DB, run)
}

// FileRoots lists the project folders whose snapshots hold runs of the conversation.
func (store *Store) FileRoots(ctx context.Context, conversation string) ([]string, error) {
	return queryAll(ctx, store.DB, `SELECT DISTINCT root FROM file_changes WHERE conversation_id=?`, scanString, conversation)
}

// SnapshotRoots lists the project folders whose snapshots hold runs of any conversation.
func (store *Store) SnapshotRoots(ctx context.Context) ([]string, error) {
	return queryAll(ctx, store.DB, `SELECT DISTINCT root FROM file_changes`, scanString)
}

// UnfinishedFileRuns returns the file records of a conversation whose second snapshot is missing, oldest first. Under the conversation's lease every such run has ended: its process died, or it has not taken the snapshot yet.
func (store *Store) UnfinishedFileRuns(ctx context.Context, conversation string) ([]FileRun, error) {
	return store.fileRuns(ctx, `WHERE f.conversation_id=? AND f.after_tree IS NULL ORDER BY f.started_at_ms, f.rowid`, conversation)
}

// FileRuns returns the finished file records of a conversation, oldest first.
func (store *Store) FileRuns(ctx context.Context, conversation string) ([]FileRun, error) {
	return store.fileRuns(ctx, `WHERE f.conversation_id=? AND f.after_tree IS NOT NULL ORDER BY f.started_at_ms, f.rowid`, conversation)
}

// overlapCondition finds the runs of other conversations in a folder whose snapshots overlapped a span in time.
const overlapCondition = `WHERE f.root=? AND f.conversation_id<>? AND f.started_at_ms<=? AND COALESCE(f.finished_at_ms, ?)>=?`

// RestoreAssessment is what the store knows about whether a run's snapshots may hold work that the run did not do. Diff, status and undo all read this one assessment, so they never disagree about a restore.
type RestoreAssessment struct {
	// Overlapping are the runs of other conversations whose records still exist and overlapped the run in time. Only a person may see them.
	Overlapping []FileRun
	// OverlapExpired means that a run of another conversation overlapped this one, but its record has since been deleted.
	OverlapExpired bool
	// Recovered means the run's second snapshot was taken by recovery, after its process stopped, so it can include later work.
	Recovered bool
}

// The reasons a RestoreAssessment gives, as JSON reports name them.
const (
	ReasonOverlappingRun = "overlapping_run"
	ReasonOverlapExpired = "overlap_expired"
	ReasonRecovered      = "recovered_snapshot"
)

// Uncertain reports whether a restore of the run needs --force with an explicit run.
func (assessment RestoreAssessment) Uncertain() bool { return len(assessment.Reasons()) > 0 }

// Reasons lists why the run's snapshots may hold other work, without naming other conversations, so agents may see them.
func (assessment RestoreAssessment) Reasons() []string {
	reasons := []string{}
	if len(assessment.Overlapping) > 0 {
		reasons = append(reasons, ReasonOverlappingRun)
	}
	if assessment.OverlapExpired {
		reasons = append(reasons, ReasonOverlapExpired)
	}
	if assessment.Recovered {
		reasons = append(reasons, ReasonRecovered)
	}
	return reasons
}

// AssessRun reports whether the snapshots of a finished run may hold work that it did not do: another conversation ran in the folder at the same time, now or in records since deleted, or recovery took the second snapshot.
func (store *Store) AssessRun(ctx context.Context, run FileRun) (RestoreAssessment, error) {
	others, err := store.fileRuns(ctx, overlapCondition+` ORDER BY f.started_at_ms`, run.Root, run.Conversation, run.Finished.UnixMilli(), time.Now().UnixMilli(), run.Started.UnixMilli())
	if err != nil {
		return RestoreAssessment{}, err
	}
	return RestoreAssessment{
		Overlapping:    others,
		OverlapExpired: run.Overlapped && len(others) == 0,
		Recovered:      len(run.Changes) > 0 && run.Changes[0].Recovered,
	}, nil
}

// FileRunIDs returns every run whose snapshots pruning must keep: each run with a file record, and each stored run, because a run takes its first snapshot before its file record exists.
func (store *Store) FileRunIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := store.DB.QueryContext(ctx, `SELECT run_id FROM file_changes UNION SELECT id FROM runs`)
	if err != nil {
		return nil, err
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = rows.Close() }()
	runs := map[string]bool{}
	for rows.Next() {
		var run string
		if err := rows.Scan(&run); err != nil {
			return nil, err
		}
		runs[run] = true
	}
	return runs, rows.Err()
}

// ForkPoint returns the key of the run_finished event just before run started, the boundary a fork takes to leave the run out, or "" when the run was the conversation's first.
func (store *Store) ForkPoint(ctx context.Context, conversation, run string) (string, error) {
	var boundary sql.NullString
	err := store.DB.QueryRowContext(ctx, `SELECT (SELECT key FROM events WHERE id=(SELECT max(id) FROM events WHERE conversation_id=? AND kind='run_finished' AND id < (SELECT id FROM events WHERE conversation_id=? AND run_id=? AND kind='run_started' AND kind IN ('run_started','user_message','run_finished'))))`, conversation, conversation, run).Scan(&boundary)
	return boundary.String, err
}

// RunStartEvent returns the key of the run_started event for run in conversation, so rewind can branch before the very first run when ForkPoint is empty.
func (store *Store) RunStartEvent(ctx context.Context, conversation, run string) (string, error) {
	var key sql.NullString
	err := store.DB.QueryRowContext(ctx, `SELECT key FROM events WHERE conversation_id=? AND run_id=? AND kind='run_started' AND kind IN ('run_started','user_message','run_finished')`, conversation, run).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return key.String, err
}

// PendingRestore is an undo or redo that started changing files and has not been completed.
type PendingRestore struct {
	Paths  []string
	ID     int64
	RunID  string
	Action string
}

// BeginRestore records an undo or redo of a run before it changes any file, as pending, and returns its ID. A crash before CompleteRestore leaves the row pending, so an explicit retry can finish it without applying another run. lease is the caller's conversation lease.
func (store *Store) BeginRestore(ctx context.Context, lease core.Run, run string, paths []string, restore FileRestore) (int64, error) {
	encoded, err := json.Marshal(restore.Files)
	if err != nil {
		return 0, err
	}
	selection, err := json.Marshal(paths)
	if err != nil {
		return 0, err
	}
	var id int64
	err = store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, lease); err != nil {
			return err
		}
		return connection.QueryRowContext(ctx, `INSERT INTO file_restores(conversation_id,run_id,action,files_json,created_at_ms,pending,selection_json) VALUES (?,?,?,?,?,1,?) RETURNING id`, lease.Conversation, run, restore.Action, string(encoded), time.Now().UnixMilli(), string(selection)).Scan(&id)
	})
	return id, err
}

// CancelRestore drops a new intent only when the final file check refused it before the first write. A prior interrupted restore may already have changed files and must stay pending.
func (store *Store) CancelRestore(ctx context.Context, lease core.Run, id int64) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, lease); err != nil {
			return err
		}
		_, err := connection.ExecContext(ctx, `DELETE FROM file_restores WHERE id=? AND conversation_id=? AND pending=1`, id, lease.Conversation)
		return err
	})
}

// CompleteRestore marks a pending undo or redo as done, with the files it changed. Only then does it count for the run's state, and the next user message of the conversation tells the model about it.
func (store *Store) CompleteRestore(ctx context.Context, lease core.Run, id int64) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, lease); err != nil {
			return err
		}
		_, err := connection.ExecContext(ctx, `UPDATE file_restores SET pending=0 WHERE id=? AND conversation_id=?`, id, lease.Conversation)
		return err
	})
}

// PendingRestores lists the undos and redos of a conversation that never completed, oldest first.
func (store *Store) PendingRestores(ctx context.Context, conversation string) ([]PendingRestore, error) {
	return queryAll(ctx, store.DB, `SELECT id, run_id, action, coalesce(selection_json,'null') FROM file_restores WHERE conversation_id=? AND pending=1 ORDER BY id`, func(rows *sql.Rows) (PendingRestore, error) {
		var pending PendingRestore
		var selection string
		if err := rows.Scan(&pending.ID, &pending.RunID, &pending.Action, &selection); err != nil {
			return pending, err
		}
		err := json.Unmarshal([]byte(selection), &pending.Paths)
		return pending, err
	}, conversation)
}

// pendingRestores returns the undos and redos the model has not been told about yet, oldest first.
func pendingRestores(ctx context.Context, connection *sql.Conn, conversation string) ([]FileRestore, error) {
	return queryAll(ctx, connection, `SELECT action, files_json FROM file_restores WHERE conversation_id=? AND notified_event_id IS NULL AND pending=0 AND (selection_json IS NULL OR json_array_length(files_json)>0) ORDER BY id`, func(rows *sql.Rows) (FileRestore, error) {
		var restore FileRestore
		var files string
		if err := rows.Scan(&restore.Action, &files); err != nil {
			return restore, err
		}
		return restore, json.Unmarshal([]byte(files), &restore.Files)
	}, conversation)
}

// fileRuns reads file records with the given condition and arguments.
func (store *Store) fileRuns(ctx context.Context, condition string, arguments ...any) ([]FileRun, error) {
	return queryAll(ctx, store.DB, `SELECT `+fileRunColumns+` FROM file_changes f `+condition, scanFileRun, arguments...)
}

// nullable stores an empty string as NULL, for columns where empty means unknown.
func nullable(value string) any {
	if value == "" {
		return nil
	}
	return value
}

// scanFileRun reads one row of fileRunColumns.
func scanFileRun(rows *sql.Rows) (FileRun, error) {
	var run FileRun
	var history string
	var started int64
	var finished sql.NullInt64
	var after, beforeHead, afterHead, changes, uncovered sql.NullString
	if err := rows.Scan(&run.RunID, &run.Conversation, &run.Root, &started, &finished, &run.BeforeTree, &after, &beforeHead, &afterHead, &changes, &uncovered, &run.Overlapped, &history); err != nil {
		return run, err
	}
	run.Started = time.UnixMilli(started)
	if finished.Valid {
		run.Finished = time.UnixMilli(finished.Int64)
	}
	run.AfterTree, run.BeforeHead, run.AfterHead = after.String, beforeHead.String, afterHead.String
	if changes.Valid {
		if err := json.Unmarshal([]byte(changes.String), &run.Changes); err != nil {
			return run, err
		}
	}
	if uncovered.Valid {
		if err := json.Unmarshal([]byte(uncovered.String), &run.Uncovered); err != nil {
			return run, err
		}
	}
	err := run.readRestores(history)
	return run, err
}

// readRestores replays completed groups in order. A legacy row always moved the whole run, even if its notification listed kept files.
func (run *FileRun) readRestores(history string) error {
	var restores []struct {
		ID     int64
		Action string
		Paths  []string
	}
	if err := json.Unmarshal([]byte(history), &restores); err != nil {
		return err
	}
	run.UndoGroups = make(map[string]int64)
	for _, restore := range restores {
		if restore.Paths == nil {
			for _, change := range run.Changes {
				restore.Paths = append(restore.Paths, change.Path)
			}
		}
		for _, path := range restore.Paths {
			if restore.Action == "undo" {
				run.UndoGroups[path] = restore.ID
			} else {
				delete(run.UndoGroups, path)
			}
		}
	}
	for _, group := range run.UndoGroups {
		run.Restore = max(run.Restore, group)
	}
	run.Undone = len(run.Changes) > 0 && len(run.UndoGroups) == len(run.Changes)
	return nil
}

// RestoreState describes the original run, not just the paths in the current selection.
func RestoreState(undone, total int) string {
	if undone == 0 {
		return "applied"
	}
	if undone == total {
		return "undone"
	}
	return "partial"
}

// projectPrefixPattern returns a SQL LIKE pattern matching any path strictly below root, with LIKE wildcards escaped using backslash.
func projectPrefixPattern(root string) string {
	trimmed := strings.TrimRight(root, "/")
	if trimmed == "" {
		return "/%"
	}
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(trimmed)
	return escaped + "/%"
}

// ProjectSnapshotIdle reports whether root has no remaining conversations, file records, file restores, or unfinished runs, so its snapshot cache reference can be dropped safely.
func (store *Store) ProjectSnapshotIdle(ctx context.Context, root string) (bool, error) {
	if root == "" {
		return false, nil
	}
	prefix := projectPrefixPattern(root)
	connection, err := store.DB.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = connection.Close() }()
	idle := false
	err = readConnection(ctx, connection, func(connection *sql.Conn) error {
		checks := []struct {
			query     string
			arguments []any
		}{
			{`SELECT EXISTS(SELECT 1 FROM conversations WHERE work_dir=? OR work_dir LIKE ? ESCAPE '\')`, []any{root, prefix}},
			{`SELECT EXISTS(SELECT 1 FROM file_changes WHERE root=?)`, []any{root}},
			{`SELECT EXISTS(SELECT 1 FROM file_restores r JOIN file_changes f ON f.run_id=r.run_id WHERE f.root=?)`, []any{root}},
			{`SELECT EXISTS(SELECT 1 FROM runs r JOIN conversations c ON c.id=r.conversation_id WHERE r.finished_at_ms IS NULL AND (c.work_dir=? OR c.work_dir LIKE ? ESCAPE '\'))`, []any{root, prefix}},
		}
		for _, check := range checks {
			var found int
			if err := connection.QueryRowContext(ctx, check.query, check.arguments...).Scan(&found); err != nil {
				return err
			}
			if found != 0 {
				return nil
			}
		}
		idle = true
		return nil
	})
	return idle, err
}

// ProjectConversations lists remaining top-level or fork conversations in root (live or deleted), forks before parents so purge commands stay in dependency order.
func (store *Store) ProjectConversations(ctx context.Context, root string) ([]Conversation, error) {
	if root == "" {
		return nil, nil
	}
	prefix := projectPrefixPattern(root)
	return queryAll(ctx, store.DB, `SELECT `+conversationColumns+` FROM conversations WHERE origin<>'subagent' AND (work_dir=? OR work_dir LIKE ? ESCAPE '\') ORDER BY CASE WHEN origin='fork' THEN 0 ELSE 1 END, created_at_ms DESC, id`, func(rows *sql.Rows) (Conversation, error) {
		return scanConversation(rows)
	}, root, prefix)
}
