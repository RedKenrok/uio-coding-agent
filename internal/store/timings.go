package store

import (
	"context"
	"database/sql"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// RunTiming is when a run was admitted and, once it ended, when it finished, with the status and cause it ended with. Status is empty while the run has not finished; Cause is empty for a completed run.
type RunTiming struct {
	StartedMS  int64
	FinishedMS *int64
	Status     core.RunStatus
	Cause      core.Cause
	// Intent is turn for a prompt and compaction for uio compact or the summary before a model switch.
	Intent core.RequestIntent
}

// Timings holds the stored timing of some runs, the journal rows of their requests and the provider request IDs returned on their attempts: each run by its ID, each completed request by the assistant_turn or context_compacted event it produced, and the requests that produced no event by their run, in the order they were sent.
type Timings struct {
	Runs               map[string]RunTiming
	Requests           map[int64]LedgerRequest
	Unsettled          map[string][]LedgerRequest
	ProviderRequestIDs map[string][]string
}

// Timings reads the timing of the given runs, the journal rows of their settled requests and the provider request IDs returned on their attempts. Runs may belong to different conversations, such as a fork and the parent it inherits from.
func (store *Store) Timings(ctx context.Context, runs []string) (Timings, error) {
	timings := Timings{Runs: map[string]RunTiming{}, Requests: map[int64]LedgerRequest{}, Unsettled: map[string][]LedgerRequest{}, ProviderRequestIDs: map[string][]string{}}
	if len(runs) == 0 {
		return timings, nil
	}
	runIDs, err := textutil.EncodeJSON(runs)
	if err != nil {
		return timings, err
	}
	// The run markers are found through runs, which names each run's conversation, so the lookup uses the (conversation, run, kind) index of the markers.
	_, err = queryAll(ctx, store.DB, `SELECT r.id,max(CASE e.kind WHEN 'run_started' THEN e.created_at_ms END),max(CASE e.kind WHEN 'run_finished' THEN e.created_at_ms END),coalesce(r.status,''),coalesce(r.cause,''),r.intent
		FROM runs r
		JOIN events e ON e.conversation_id=r.conversation_id AND e.run_id=r.id AND e.kind IN ('run_started','run_finished') AND e.kind IN ('run_started','user_message','run_finished')
		WHERE r.id IN (SELECT value
		FROM json_each(?))
		GROUP BY r.id`, func(rows *sql.Rows) (struct{}, error) {
		var id string
		var started, finished sql.NullInt64
		var timing RunTiming
		if err := rows.Scan(&id, &started, &finished, &timing.Status, &timing.Cause, &timing.Intent); err != nil {
			return struct{}{}, err
		}
		timing.StartedMS = started.Int64
		if finished.Valid {
			timing.FinishedMS = &finished.Int64
		}
		timings.Runs[id] = timing
		return struct{}{}, nil
	}, string(runIDs))
	if err != nil {
		return timings, err
	}
	requests, err := queryAll(ctx, store.DB, ledgerQuery(`p.run_id IN (SELECT value FROM json_each(?))`), scanLedger, string(runIDs))
	if err != nil {
		return timings, err
	}
	for _, request := range requests {
		if request.EventID != 0 {
			timings.Requests[request.EventID] = request
		} else {
			timings.Unsettled[request.Run] = append(timings.Unsettled[request.Run], request)
		}
	}
	_, err = queryAll(ctx, store.DB, `SELECT p.run_id,a.provider_request_id
		FROM provider_requests p
		JOIN provider_attempts a ON a.request_id=p.id
		WHERE p.run_id IN (SELECT value FROM json_each(?)) AND a.provider_request_id IS NOT NULL AND a.provider_request_id<>''
		ORDER BY p.id,a.ordinal`, func(rows *sql.Rows) (struct{}, error) {
		var runID, providerRequestID string
		if err := rows.Scan(&runID, &providerRequestID); err != nil {
			return struct{}{}, err
		}
		timings.ProviderRequestIDs[runID] = append(timings.ProviderRequestIDs[runID], providerRequestID)
		return struct{}{}, nil
	}, string(runIDs))
	return timings, err
}
