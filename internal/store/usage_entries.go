package store

import (
	"context"
)

// RemoveUsage removes the journal rows of purged conversations whose request started at or before startedBeforeMS, and reports how many it removed. A dry run only counts them. Requests of conversations that are still stored stay, because their history refers to them.
func (maintenance *Maintenance) RemoveUsage(ctx context.Context, startedBeforeMS int64, dryRun bool) (int, error) {
	const condition = `conversation_id IS NULL AND started_at_ms<=?`
	if dryRun {
		var count int
		err := maintenance.connection.QueryRowContext(ctx, `SELECT count(*) FROM provider_requests WHERE `+condition, startedBeforeMS).Scan(&count)
		return count, err
	}
	result, err := maintenance.connection.ExecContext(ctx, `DELETE FROM provider_requests WHERE `+condition, startedBeforeMS)
	if err != nil {
		return 0, err
	}
	removed, err := result.RowsAffected()
	return int(removed), err
}
