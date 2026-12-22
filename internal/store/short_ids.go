package store

import (
	"context"
	"database/sql"
	"errors"
)

// ShortRunID returns the shortest prefix of a run ID, at least ShortIDLength characters, that no other run shares.
func (store *Store) ShortRunID(ctx context.Context, id string) (string, error) {
	return store.shortest(ctx, `SELECT (SELECT max(id) FROM runs WHERE id<?),(SELECT min(id) FROM runs WHERE id>?)`, id)
}

// ShortConversationID returns the shortest prefix of a conversation ID, at least ShortIDLength characters, that no other conversation shares, deleted ones included.
func (store *Store) ShortConversationID(ctx context.Context, id string) (string, error) {
	return store.shortest(ctx, `SELECT (SELECT max(id) FROM conversations WHERE id<?),(SELECT min(id) FROM conversations WHERE id>?)`, id)
}

// ShortEventKey returns the shortest prefix of an event key, at least ShortIDLength characters, that no other event shares, which "uio fork --at" accepts.
func (store *Store) ShortEventKey(ctx context.Context, key string) (string, error) {
	return store.shortest(ctx, `SELECT (SELECT max(key) FROM events WHERE key<?),(SELECT min(key) FROM events WHERE key>?)`, key)
}

// shortest shortens id against the IDs that neighbourQuery returns. Only the IDs sorted right before and after an ID can share a longer prefix with it than any other, so two primary key lookups give the answer however many rows the table holds.
func (store *Store) shortest(ctx context.Context, neighbourQuery, id string) (string, error) {
	var before, after sql.NullString
	err := store.DB.QueryRowContext(ctx, neighbourQuery, id, id).Scan(&before, &after)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return id, err
	}
	return ShortPrefix(id, before.String, after.String), nil
}

// ShortPrefix returns the shortest prefix of id, at least ShortIDLength characters, that none of others starts with.
func ShortPrefix(id string, others ...string) string {
	length := min(ShortIDLength, len(id))
	for _, other := range others {
		if other == id {
			continue
		}
		for length < len(id) && len(other) >= length && other[:length] == id[:length] {
			length++
		}
	}
	return id[:length]
}
