package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// RequestCompaction stores the summary that an agent wrote for its own active run, which the run applies before its next model request. parent is the verified run and call whose command asks. The process holds no lease, so it only leaves the request and never touches the history. A later request of the same run replaces an earlier one that the run has not taken yet.
func (store *Store) RequestCompaction(ctx context.Context, parent Parent, summary string) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		result, err := connection.ExecContext(ctx, `INSERT INTO compaction_requests(run_id,turn_event_id,summary,requested_at_ms)
			SELECT r.id,t.assistant_event_id,?,?
			FROM runs r
			JOIN tool_calls t ON t.conversation_id=r.conversation_id AND t.run_id=r.id
			WHERE r.id=? AND r.conversation_id=? AND t.call_id=? AND r.finished_at_ms IS NULL
			ON CONFLICT(run_id) DO UPDATE SET turn_event_id=excluded.turn_event_id,summary=excluded.summary,requested_at_ms=excluded.requested_at_ms`,
			summary, now(), parent.Run, parent.Conversation, parent.Call)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count == 1 {
			return err
		}
		return errors.New("only a command of a run that is still working can ask for a compaction")
	})
}

// TakeCompaction removes and returns the compaction the run's agent asked for, and reports whether there was one. Nearly every model request finds none, so that case costs one lookup by primary key and no write.
func (store *Store) TakeCompaction(ctx context.Context, run core.Run) (request core.CompactionRequest, found bool, err error) {
	err = store.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM compaction_requests WHERE run_id=?)`, run.ID).Scan(&found)
	if err != nil || !found {
		return request, false, err
	}
	err = store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		return connection.QueryRowContext(ctx, `DELETE FROM compaction_requests WHERE run_id=? RETURNING turn_event_id,summary`, run.ID).Scan(&request.Turn, &request.Summary)
	})
	return request, err == nil, err
}

// CompactionSkipped tells the model why the compaction it asked for was not applied, so it does not work as if its history were gone.
func (store *Store) CompactionSkipped(ctx context.Context, run core.Run, reason string) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		_, err := recordEvent(ctx, connection, run, core.EventNotice, "", core.CompactionSkippedNotice(reason))
		return err
	})
}
