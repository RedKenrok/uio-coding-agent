package store

import (
	"context"
	"database/sql"
)

// queryAll runs a query and scans every row with scan. It returns nil when no row matches.
func queryAll[T any](ctx context.Context, querier reader, query string, scan func(*sql.Rows) (T, error), arguments ...any) ([]T, error) {
	rows, err := querier.QueryContext(ctx, query, arguments...)
	if err != nil {
		return nil, err
	}
	// The result is determined by the rows read; closing the handle is cleanup only.
	defer func() { _ = rows.Close() }()
	var results []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		results = append(results, item)
	}
	return results, rows.Err()
}

// readConnection runs callback inside a deferred read transaction, which gives it one consistent view of the database without taking the write lock. It always rolls back.
func readConnection(ctx context.Context, connection *sql.Conn, callback func(*sql.Conn) error) error {
	if _, err := connection.ExecContext(ctx, `BEGIN`); err != nil {
		return err
	}
	// Rollback is best effort; a read transaction has nothing to commit.
	defer func() { _, _ = connection.ExecContext(context.Background(), `ROLLBACK`) }()
	return callback(connection)
}

// scanInt64 reads a single integer column.
func scanInt64(rows *sql.Rows) (int64, error) {
	var number int64
	err := rows.Scan(&number)
	return number, err
}

// scanString reads a single text column.
func scanString(rows *sql.Rows) (string, error) {
	var text string
	err := rows.Scan(&text)
	return text, err
}
