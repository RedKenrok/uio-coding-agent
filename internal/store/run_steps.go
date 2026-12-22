package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// CompletedTurns counts the model turns a run completed. It excludes interrupted partial responses and provider retries, so completion summaries report only finished work.
func (store *Store) CompletedTurns(ctx context.Context, conversation, run string) (int, error) {
	var count int
	err := store.DB.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE conversation_id=? AND run_id=? AND kind='assistant_turn'`, conversation, run).Scan(&count)
	return count, err
}

// LastRequestSize returns the usage of the run's last completed model request, or nil when the run completed none. Its input plus output is what the next request sends at least, so it measures how full the context window is. Only the completed attempt counts: a failed attempt of the same request sent the same history, and summing them would double it.
func (store *Store) LastRequestSize(ctx context.Context, conversation, run string) (*core.Usage, error) {
	var usage usageRow
	err := store.DB.QueryRowContext(ctx, `SELECT `+usageSelection+` FROM provider_requests p
		JOIN provider_attempts a ON a.request_id=p.id AND a.status='completed'
		WHERE p.conversation_id=? AND p.run_id=? AND p.status='completed' AND p.intent='turn'
		ORDER BY p.id DESC LIMIT 1`, conversation, run).Scan(usage.targets()...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	size := usage.usage()
	return &size, nil
}
