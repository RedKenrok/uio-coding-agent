package store

import (
	"context"
	"database/sql"
)

// RemoveUsage removes the journal rows of purged conversations whose request started at or before startedBeforeMS, and reports how many it removed. A dry run only counts them. Requests of conversations that are still stored stay, because their history refers to them.
func (maintenance *Maintenance) RemoveUsage(ctx context.Context, startedBeforeMS int64, dryRun bool) (int, error) {
	const condition = `conversation_id IS NULL AND started_at_ms<=?`
	if dryRun {
		var count int
		err := maintenance.connection.QueryRowContext(ctx, `SELECT count(*) FROM provider_requests WHERE `+condition, startedBeforeMS).Scan(&count)
		return count, err
	}
	var removed int64
	err := transactionConnection(ctx, maintenance.connection, func(connection *sql.Conn) error {
		result, err := connection.ExecContext(ctx, `DELETE FROM provider_requests WHERE `+condition, startedBeforeMS)
		if err != nil {
			return err
		}
		if removed, err = result.RowsAffected(); err != nil || removed == 0 {
			return err
		}
		// The rows name project folders.
		return markRemovedText(ctx, connection)
	})
	return int(removed), err
}
