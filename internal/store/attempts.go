package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// BeginAttempt records the start of one physical HTTP attempt of the run's pending provider request and returns its row ID. One request can take several attempts when the provider fails and the transport retries.
func (store *Store) BeginAttempt(ctx context.Context, run core.Run, ordinal int) (id int64, err error) {
	err = store.transaction(ctx, func(connection *sql.Conn) error {
		var operationErr error
		id, operationErr = store.beginAttempt(ctx, connection, run, ordinal)
		return operationErr
	})
	return
}

// beginAttempt is BeginAttempt inside an open transaction. It fails unless the run still holds its lease and the request is pending, so a stale process cannot add attempts.
func (store *Store) beginAttempt(ctx context.Context, connection *sql.Conn, run core.Run, ordinal int) (id int64, err error) {
	err = func() error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		result, err := connection.ExecContext(ctx, `INSERT INTO provider_attempts(request_id,ordinal,status,started_at_ms) SELECT id,?,'pending',? FROM provider_requests WHERE id=? AND run_id=? AND status='pending'`, ordinal, now(), run.RequestID, run.ID)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return errors.New("physical attempt requires a pending coordinator request")
		}
		id, err = result.LastInsertId()
		return err
	}()
	return
}

// EndAttempt closes a pending attempt with its outcome. Only a failure or a success still awaiting usage is accepted, because the final usage and status of a completed request are written when the whole request finishes. An attempt awaiting usage can still fail, when its stream breaks and the transport retries the request.
func (store *Store) EndAttempt(ctx context.Context, run core.Run, id int64, attemptResult core.AttemptResult) error {
	if attemptResult.Status != "failed" && attemptResult.Status != "awaiting_usage" {
		return errors.New("invalid physical attempt result")
	}
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		values := append([]any{attemptResult.Status, attemptResult.HTTPStatus, nullable(attemptResult.ProviderRequestID), nullable(attemptResult.ErrorMessage)}, usageValues(attemptResult.Usage)...)
		values = append(values, micro(attemptResult.CostUSD), micro(attemptResult.EquivalentUSD), now(), id, run.RequestID)
		result, err := connection.ExecContext(ctx, `UPDATE provider_attempts
			SET status=?,http_status=?,provider_request_id=coalesce(?,provider_request_id),error_message=coalesce(?,error_message),`+usageAssignments+`,cost_micro_usd=?,equivalent_micro_usd=?,finished_at_ms=?
			WHERE id=? AND request_id=? AND (status='pending' OR status='awaiting_usage' AND ?='failed')`, append(values, attemptResult.Status)...)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return errors.New("physical attempt result requires its pending attempt")
		}
		return nil
	})
}
