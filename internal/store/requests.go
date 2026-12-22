package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// BeginRequestAttempt records a model request and its first attempt in one transaction. Neither intent may survive alone, and both commit before the adapter sends its first request. A subagent may only start a request while its root run is alive, so a child whose root died or finished stops before it spends more.
func (store *Store) BeginRequestAttempt(ctx context.Context, run core.Run, ordinal int) (request, attempt int64, err error) {
	if ordinal != 1 {
		return 0, 0, errors.New("coordinator request must start with attempt one")
	}
	err = store.transaction(ctx, func(connection *sql.Conn) error {
		if run.RootRunID != "" {
			if _, operationErr := store.rootPolicy(ctx, connection, run.RootRunID); operationErr != nil {
				return &core.LimitError{Kind: core.LimitParent, Message: operationErr.Error()}
			}
		}
		var operationErr error
		request, operationErr = beginRequest(ctx, connection, run)
		if operationErr != nil {
			return operationErr
		}
		run.RequestID = request
		attempt, operationErr = store.beginAttempt(ctx, connection, run, ordinal)
		return operationErr
	})
	if err != nil {
		request, attempt = 0, 0
	}
	return
}

// beginRequest inserts the pending provider request of the run. It records the epoch and its segment count, from which later requests measure how much of their prefix is shared.
func beginRequest(ctx context.Context, connection *sql.Conn, run core.Run) (id int64, err error) {
	err = func() error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		var epoch, segments any
		if run.Epoch != 0 {
			length, err := projectionLength(ctx, connection, run.Epoch)
			if err != nil {
				return err
			}
			epoch, segments = run.Epoch, length
		}
		intent := run.Intent
		if intent == "" {
			intent = core.IntentTurn
		}
		// A summary or checkpoint request carries no schema, even in a run that has one.
		var outputSchema any
		if intent == core.IntentTurn && run.OutputSchema != "" {
			outputSchema = run.OutputSchema
		}
		var requestBytes any
		if run.RequestBytes > 0 {
			requestBytes = run.RequestBytes
		}
		// The provider, model and project are copied from the run and its conversation, because the row outlives both when the conversation is purged.
		result, err := connection.ExecContext(ctx, `INSERT INTO provider_requests(conversation_id,run_id,provider,model,project,status,started_at_ms,epoch_id,segments,request_bytes,intent,output_schema) SELECT r.conversation_id,r.id,r.provider,r.model,coalesce(c.work_dir,''),'pending',?,?,?,?,?,?
			FROM runs r
			JOIN conversations c ON c.id=r.conversation_id
			WHERE r.id=?`, now(), epoch, segments, requestBytes, intent, outputSchema, run.ID)
		if err != nil {
			return err
		}
		id, err = result.LastInsertId()
		return err
	}()
	return
}

// FailRequest settles the run's pending request as failed, with unknown usage because the provider may have billed work the process never saw.
func (store *Store) FailRequest(ctx context.Context, run core.Run) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		return finishRequest(ctx, connection, run, core.Turn{Usage: core.ReportedUsage(nil, nil)}, "failed")
	})
}

// finishRequest settles the request and its open attempts with the usage, prices and first output time of turn, the answer the delivering attempt produced. A zero FirstOutputAtMS means that time is unknown.
func finishRequest(ctx context.Context, connection *sql.Conn, run core.Run, turn core.Turn, status string) error {
	if run.RequestID == 0 {
		return nil
	}
	firstOutput := turn.FirstOutputAtMS
	values := append([]any{status}, usageValues(turn.Usage)...)
	values = append(values, micro(turn.CostUSD), micro(turn.EquivalentUSD), now(), firstOutput, firstOutput, run.RequestID)
	if _, err := connection.ExecContext(ctx, `UPDATE provider_attempts
		SET status=?,`+usageAssignments+`,cost_micro_usd=?,equivalent_micro_usd=?,finished_at_ms=?,first_output_at_ms=CASE WHEN status='awaiting_usage' AND ?>0 THEN ? END
		WHERE request_id=? AND status IN ('pending','awaiting_usage')`, values...); err != nil {
		return err
	}
	_, err := connection.ExecContext(ctx, `UPDATE provider_requests SET status=?,finished_at_ms=? WHERE id=? AND run_id=? AND status='pending'`, status, now(), run.RequestID, run.ID)
	return err
}

// recoverRequests marks the requests and attempts a dead run left open as interrupted. Pending intents may have reached the provider; recovery must not refund them.
func recoverRequests(ctx context.Context, connection *sql.Conn, run core.Run) error {
	// An attempt awaiting usage may hold counters from its headers that the provider never confirmed, so recovery records its usage as unknown.
	values := append(usageValues(core.ReportedUsage(nil, nil)), now(), run.ID)
	if _, err := connection.ExecContext(ctx, `UPDATE provider_attempts SET status='interrupted',`+usageAssignments+`,finished_at_ms=? WHERE request_id IN (SELECT id FROM provider_requests WHERE run_id=?) AND status IN ('pending','awaiting_usage')`, values...); err != nil {
		return err
	}
	_, err := connection.ExecContext(ctx, `UPDATE provider_requests SET status='interrupted',finished_at_ms=? WHERE run_id=? AND status='pending'`, now(), run.ID)
	return err
}

// RejectRequest settles a summary request whose turn produced no compaction, such as an invalid summary. The provider completed it and reported its usage, so the request is a failure with known usage, which run totals count through the failed attempt.
func (store *Store) RejectRequest(ctx context.Context, run core.Run, turn core.Turn) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		return finishRequest(ctx, connection, run, turn, "failed")
	})
}

// ContextBase reads the last completed turn request of the run's epoch: the input tokens its provider reported and how many segments it sent, from which the next request's context estimate starts. A summary request is left out, because its input includes the summary instructions that no later request repeats.
func (store *Store) ContextBase(ctx context.Context, run core.Run) (core.ContextBase, error) {
	var base core.ContextBase
	var input sql.NullInt64
	err := store.DB.QueryRowContext(ctx, `SELECT a.input_tokens,p.segments
		FROM provider_requests p
		JOIN provider_attempts a ON a.request_id=p.id AND a.status='completed'
		WHERE p.epoch_id=? AND p.status='completed' AND p.intent='turn' AND p.segments IS NOT NULL
		ORDER BY p.id DESC LIMIT 1`, run.Epoch).Scan(&input, &base.Segments)
	if errors.Is(err, sql.ErrNoRows) {
		return core.ContextBase{}, nil
	}
	if err != nil {
		return base, err
	}
	base.Input = input.Int64
	return base, nil
}

// LearnedDensity returns the byte-to-token density learned from the latest completed turn request of modelName (provider/model) that recorded both request bytes and reported input tokens. It returns false when no such report exists, so callers keep the cautious default.
func (store *Store) LearnedDensity(ctx context.Context, modelName string) (core.Density, bool, error) {
	provider, model := splitModel(modelName)
	if provider == "" || model == "" {
		return core.DenseTokens, false, nil
	}
	var inputTokens, requestBytes int64
	err := store.DB.QueryRowContext(ctx, `SELECT a.input_tokens,p.request_bytes
		FROM provider_requests p
		JOIN provider_attempts a ON a.request_id=p.id AND a.status='completed'
		WHERE p.provider=? AND p.model=? AND p.status='completed' AND p.intent='turn' AND p.request_bytes>0 AND a.input_tokens>0
		ORDER BY p.id DESC LIMIT 1`, provider, model).Scan(&inputTokens, &requestBytes)
	if errors.Is(err, sql.ErrNoRows) {
		return core.DenseTokens, false, nil
	}
	if err != nil {
		return core.DenseTokens, false, err
	}
	density, ok := core.LearnedDensity(inputTokens, requestBytes)
	return density, ok, nil
}
