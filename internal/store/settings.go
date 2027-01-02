package store

import (
	"context"
	"database/sql"
	"errors"
)

// Choice returns the model and effort of the conversation's latest run, following fork boundaries to the parent when the conversation has not run yet. Both are empty when no run exists.
func (store *Store) Choice(ctx context.Context, id string) (string, string, error) {
	return choice(ctx, store.DB, id, nil, false, map[string]bool{})
}

// choice is Choice for any reader. It follows a fork to its parent only up to the fork boundary, so later runs of the parent never change what a fork continues with.
func choice(ctx context.Context, querier reader, id string, boundary *int64, inheritedOnly bool, seen map[string]bool) (string, string, error) {
	if seen[id] {
		return "", "", errors.New("conversation ancestry cycle")
	}
	seen[id] = true
	var model, effort string
	if !inheritedOnly {
		err := querier.QueryRowContext(ctx, `SELECT `+runModel+`,coalesce(r.effort,'') FROM runs r JOIN events e ON e.conversation_id=r.conversation_id AND e.run_id=r.id WHERE e.conversation_id=? AND e.kind='run_started' AND (? IS NULL OR e.id<=?) ORDER BY e.id DESC LIMIT 1`, id, boundary, boundary).Scan(&model, &effort)
		if err == nil {
			return model, effort, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", "", err
		}
	}
	var origin string
	var parent sql.NullString
	var forkEvent sql.NullInt64
	if err := querier.QueryRowContext(ctx, `SELECT origin,parent_id,fork_event_id FROM conversations WHERE id=?`, id).Scan(&origin, &parent, &forkEvent); err != nil {
		return "", "", err
	}
	if origin == "fork" {
		var parentBoundary *int64
		if forkEvent.Valid {
			parentBoundary = &forkEvent.Int64
		}
		return choice(ctx, querier, parent.String, parentBoundary, !forkEvent.Valid, seen)
	}
	return "", "", nil
}

// Notice reports whether the permissions notice is shown for the first time. It records the display in the same step, so concurrent processes cannot both show it.
func (store *Store) Notice(ctx context.Context) (bool, error) {
	fresh := false
	err := store.transaction(ctx, func(connection *sql.Conn) error {
		result, err := connection.ExecContext(ctx, `INSERT OR IGNORE INTO meta(key,value) VALUES ('permissions_notice','shown')`)
		if err != nil {
			return err
		}
		inserted, err := result.RowsAffected()
		fresh = inserted == 1
		return err
	})
	return fresh, err
}

// LatestRun returns the ID of the conversation's newest run, or "" when it has none.
func (store *Store) LatestRun(ctx context.Context, id string) (string, error) {
	var run string
	err := store.DB.QueryRowContext(ctx, `SELECT id FROM runs WHERE conversation_id=? ORDER BY rowid DESC LIMIT 1`, id).Scan(&run)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return run, err
}

// FrozenTools returns the tool schema the conversation froze, with its schema version. A conversation without an admitted message has frozen nothing yet; its version is zero.
func (store *Store) FrozenTools(ctx context.Context, id string) (int, string, error) {
	var version sql.NullInt64
	var tools sql.NullString
	err := store.DB.QueryRowContext(ctx, `SELECT p.schema_version,p.tools_json FROM conversations c LEFT JOIN prompts p ON p.hash=c.prompt_hash WHERE c.id=?`, id).Scan(&version, &tools)
	return int(version.Int64), tools.String, err
}
