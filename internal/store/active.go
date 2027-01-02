package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// ActiveRun holds only public metadata and the directory needed for project filtering.
type ActiveRun struct {
	ConversationID, Name, WorkDir string
	RunID, RootRunID, Model       string
	AcquiredAt                    int64
	Owner, Phase                  string
	SettledRequests               int
}

// RunLookup holds the read-only diagnostic state of one run without triggering recovery or writing to storage.
type RunLookup struct {
	RunID            string
	ConversationID   string
	ConversationName string
	Kind             string
	Model            string
	Status           string
	Cause            string
	OwnerAlive       *bool
	OwnerState       string
	HasEnding        bool
	HasAnswer        bool
	RecoveryPending  *bool
	FileCoverage     string
	StartedAtMS      *int64
	FinishedAtMS     *int64
}

// LookupRun finds one run by its full ID or unique prefix (optionally restricted to conversationID or agent scope) and inspects its owner process, stored ending, stored answer, pending recovery and file coverage read-only without changing storage.
func (store *Store) LookupRun(ctx context.Context, runPrefix, conversationID, scope string) (RunLookup, error) {
	if runPrefix == "" {
		return RunLookup{}, ErrNotFound
	}
	type candidate struct {
		runID            string
		conversationID   string
		conversationName string
		intent           string
		model            string
		status           sql.NullString
		cause            sql.NullString
		finishedAt       sql.NullInt64
		tools            int
		owner            procinfo.Identity
	}
	rows, err := queryAll(ctx, store.DB, `SELECT r.id, r.conversation_id, coalesce(c.name,''), r.intent, `+runModel+`,
		r.status, r.cause, r.finished_at_ms, r.tools,
		r.owner_boot_id, r.owner_pid, r.owner_start_us
		FROM runs r
		JOIN conversations c ON c.id=r.conversation_id
		WHERE (r.id=?1 OR r.id LIKE ?2 ESCAPE '\')
		AND (?3='' OR r.conversation_id=?3)
		AND (?4='' OR c.id=?4 OR c.name_scope=?4)
		ORDER BY r.rowid DESC LIMIT 2`, func(rows *sql.Rows) (candidate, error) {
		var item candidate
		scanErr := rows.Scan(&item.runID, &item.conversationID, &item.conversationName, &item.intent, &item.model,
			&item.status, &item.cause, &item.finishedAt, &item.tools,
			&item.owner.Boot, &item.owner.PID, &item.owner.Start)
		return item, scanErr
	}, runPrefix, escapeLikePrefix(runPrefix)+"%", conversationID, scope)
	if err != nil {
		return RunLookup{}, err
	}
	if len(rows) == 0 {
		return RunLookup{}, ErrNotFound
	}
	if len(rows) > 1 && rows[0].runID != runPrefix {
		return RunLookup{}, fmt.Errorf("%w: %s matches multiple runs", ErrAmbiguousRun, runPrefix)
	}
	selected := rows[0]
	result := RunLookup{
		RunID:            selected.runID,
		ConversationID:   selected.conversationID,
		ConversationName: selected.conversationName,
		Kind:             "prompt",
		Model:            selected.model,
		OwnerState:       "unknown",
		FileCoverage:     "unknown",
	}
	if selected.intent == string(core.IntentCompaction) {
		result.Kind = "compaction"
	}
	if selected.status.Valid {
		result.Status = selected.status.String
	}
	if selected.cause.Valid {
		result.Cause = selected.cause.String
	}
	if selected.finishedAt.Valid {
		finished := selected.finishedAt.Int64
		result.FinishedAtMS = &finished
	}

	// Probe whether the recorded owner process still lives without taking or modifying any lease.
	if selected.owner.Boot != "" && selected.owner.PID > 0 {
		alive, probeErr := store.alive(selected.owner)
		if probeErr == nil {
			result.OwnerAlive = &alive
			if alive {
				result.OwnerState = "alive"
			} else {
				result.OwnerState = "dead"
			}
		}
	}

	// Check stored start/finish markers.
	var startedAt, finishedEvent sql.NullInt64
	if scanErr := store.DB.QueryRowContext(ctx, `SELECT
		max(CASE kind WHEN 'run_started' THEN created_at_ms END),
		max(CASE kind WHEN 'run_finished' THEN created_at_ms END)
		FROM events WHERE conversation_id=? AND run_id=? AND kind IN ('run_started','run_finished') AND kind IN ('run_started','user_message','run_finished')`,
		selected.conversationID, selected.runID).Scan(&startedAt, &finishedEvent); scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
		return RunLookup{}, scanErr
	}
	if startedAt.Valid {
		started := startedAt.Int64
		result.StartedAtMS = &started
	}
	result.HasEnding = result.FinishedAtMS != nil || finishedEvent.Valid

	// Check whether a final assistant answer was stored for this run.
	var lastTurnPayload sql.NullString
	if scanErr := store.DB.QueryRowContext(ctx, `SELECT payload_json FROM events
		WHERE conversation_id=?1 AND run_id=?2 AND kind='assistant_turn'
		AND id>(SELECT id FROM events WHERE conversation_id=?1 AND run_id=?2 AND kind='run_started' AND kind IN ('run_started','user_message','run_finished'))
		ORDER BY id DESC LIMIT 1`, selected.conversationID, selected.runID).Scan(&lastTurnPayload); scanErr == nil && lastTurnPayload.Valid {
		var turn core.Turn
		if json.Unmarshal([]byte(lastTurnPayload.String), &turn) == nil && turn.Text != "" && len(turn.Calls) == 0 {
			result.HasAnswer = true
		}
	} else if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
		return RunLookup{}, scanErr
	}

	// Inspect lease ownership, file snapshot state and pending restores for recovery status and file coverage.
	leaseDead, leaseUnknown, err := store.lookupRunLease(ctx, selected.conversationID, selected.runID)
	if err != nil {
		return RunLookup{}, err
	}
	coverage, snapshotPending, err := store.lookupRunFileCoverage(ctx, selected.conversationID, selected.runID, selected.tools != 0, result.HasEnding, result.OwnerState)
	if err != nil {
		return RunLookup{}, err
	}
	result.FileCoverage = coverage

	var pendingRestores int
	if scanErr := store.DB.QueryRowContext(ctx, `SELECT count(*) FROM file_restores WHERE run_id=? AND pending=1`, selected.runID).Scan(&pendingRestores); scanErr != nil {
		return RunLookup{}, scanErr
	}

	switch {
	case leaseDead || snapshotPending || pendingRestores > 0 || (!result.HasEnding && result.OwnerState == "dead"):
		pending := true
		result.RecoveryPending = &pending
	case (!result.HasEnding && result.OwnerState == "unknown") || leaseUnknown:
		result.RecoveryPending = nil
	default:
		pending := false
		result.RecoveryPending = &pending
	}
	return result, nil
}

// lookupRunLease inspects any lease pointing at runID read-only and reports whether its recorded owner is dead or unverifiable.
func (store *Store) lookupRunLease(ctx context.Context, conversationID, runID string) (dead, unknown bool, err error) {
	var leaseBoot string
	var leasePID int
	var leaseStart int64
	leaseErr := store.DB.QueryRowContext(ctx, `SELECT owner_boot_id, owner_pid, owner_start_us FROM leases
		WHERE conversation_id=? AND run_id=?`, conversationID, runID).Scan(&leaseBoot, &leasePID, &leaseStart)
	if errors.Is(leaseErr, sql.ErrNoRows) {
		return false, false, nil
	}
	if leaseErr != nil {
		return false, false, leaseErr
	}
	alive, probeErr := store.alive(procinfo.Identity{Boot: leaseBoot, PID: leasePID, Start: leaseStart})
	if probeErr != nil {
		return false, true, nil //nolint:nilerr // an unverifiable owner is reported as unknown rather than failing the read-only lookup
	}
	return !alive, false, nil
}

// lookupRunFileCoverage inspects file_changes read-only and reports coverage ("complete", "partial", "none" or "unknown") and whether an unfinished snapshot waits for recovery.
func (store *Store) lookupRunFileCoverage(ctx context.Context, conversationID, runID string, toolsEnabled, hasEnding bool, ownerState string) (coverage string, snapshotPending bool, err error) {
	var beforeTree string
	var afterTree, uncoveredJSON sql.NullString
	var overlapped int
	fileErr := store.DB.QueryRowContext(ctx, `SELECT before_tree, after_tree, uncovered_json, overlapped FROM file_changes WHERE run_id=?`,
		runID).Scan(&beforeTree, &afterTree, &uncoveredJSON, &overlapped)
	switch {
	case fileErr == nil:
		if beforeTree == "" {
			return "unknown", false, nil
		}
		if !afterTree.Valid || afterTree.String == "" {
			return "partial", hasEnding || ownerState == "dead", nil
		}
		var uncovered []string
		if uncoveredJSON.Valid && uncoveredJSON.String != "" {
			_ = json.Unmarshal([]byte(uncoveredJSON.String), &uncovered)
		}
		if len(uncovered) > 0 || overlapped != 0 {
			return "partial", false, nil
		}
		return "complete", false, nil
	case errors.Is(fileErr, sql.ErrNoRows):
		if !toolsEnabled {
			return "none", false, nil
		}
		var toolCount int
		if scanErr := store.DB.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE conversation_id=?1 AND run_id=?2 AND kind='tool_started' AND id>(SELECT id FROM events WHERE conversation_id=?1 AND run_id=?2 AND kind='run_started' AND kind IN ('run_started','user_message','run_finished'))`,
			conversationID, runID).Scan(&toolCount); scanErr == nil && toolCount == 0 && hasEnding {
			return "none", false, nil
		}
		return "unknown", false, nil
	default:
		return "unknown", false, fileErr
	}
}

// escapeLikePrefix escapes SQLite LIKE wildcard characters so a run prefix matches literally.
func escapeLikePrefix(prefix string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(prefix)
}

// A declared call can still be waiting its turn. Only a start without a matching result is evidence of tool activity.
// Recovery can temporarily hold a dead run under a new lease. Match both identities to exclude that handover.
const activeRunsQuery = `SELECT r.conversation_id,coalesce(c.name,''),coalesce(c.work_dir,''),
	r.id,coalesce(r.root_run_id,''),` + runModel + `,l.acquired_at_ms,
	l.owner_boot_id,l.owner_pid,l.owner_start_us,
	(SELECT count(*) FROM provider_requests WHERE run_id=r.id AND finished_at_ms IS NOT NULL),
	CASE WHEN EXISTS (SELECT 1 FROM provider_requests WHERE run_id=r.id AND status='pending') THEN 'provider'
	WHEN EXISTS (SELECT 1 FROM events s WHERE s.conversation_id=r.conversation_id AND s.run_id=r.id AND s.kind='tool_started'
		AND s.id>(SELECT b.id FROM events b WHERE b.conversation_id=r.conversation_id AND b.run_id=r.id AND b.kind='run_started' AND b.kind IN ('run_started','user_message','run_finished'))
		AND NOT EXISTS (SELECT 1 FROM events e WHERE e.conversation_id=s.conversation_id AND e.run_id=s.run_id AND e.call_id=s.call_id AND e.kind='tool_result')) THEN 'tool'
	ELSE 'unknown' END
FROM runs r INDEXED BY runs_open
JOIN leases l ON l.conversation_id=r.conversation_id AND l.run_id=r.id
	AND (l.owner_boot_id,l.owner_pid,l.owner_start_us)=(r.owner_boot_id,r.owner_pid,r.owner_start_us)
JOIN conversations c ON c.id=r.conversation_id
WHERE r.finished_at_ms IS NULL AND (?1='' OR r.root_run_id=?1)
ORDER BY coalesce(r.root_run_id,r.id),r.root_run_id IS NOT NULL,l.acquired_at_ms,r.id`

// ActiveRuns scopes agents to children of the verified root before inspecting any owners. The snapshot closes before process checks, leaving stale leases for normal recovery.
func (store *Store) ActiveRuns(ctx context.Context, rootRunID string) ([]ActiveRun, error) {
	type candidate struct {
		ActiveRun
		identity procinfo.Identity
	}
	candidates, err := queryAll(ctx, store.DB, activeRunsQuery, func(rows *sql.Rows) (candidate, error) {
		var run candidate
		err := rows.Scan(&run.ConversationID, &run.Name, &run.WorkDir, &run.RunID, &run.RootRunID, &run.Model, &run.AcquiredAt,
			&run.identity.Boot, &run.identity.PID, &run.identity.Start, &run.SettledRequests, &run.Phase)
		return run, err
	}, rootRunID)
	if err != nil {
		return nil, err
	}
	var runs []ActiveRun
	for _, run := range candidates {
		alive, err := store.alive(run.identity)
		switch {
		case err != nil:
			run.Owner = "unknown"
		case !alive:
			continue
		default:
			run.Owner = "live"
		}
		runs = append(runs, run.ActiveRun)
	}
	return runs, nil
}
