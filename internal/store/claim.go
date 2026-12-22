package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// Meta reads a value from the key-value table, or "" when the key is not set.
func (store *Store) Meta(ctx context.Context, key string) (string, error) {
	var value string
	err := store.DB.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return value, err
}

// SetMeta stores a value in the key-value table, replacing any earlier value for the key.
func (store *Store) SetMeta(ctx context.Context, key, value string) error {
	_, err := store.DB.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// WithClaim runs callback while this process holds the named claim, so only one process at a time rotates a credential token. The claim lives in a meta row instead of a lock file, because a row can be checked against the owner's identity and a crashed owner does not leave it stale. SQLite is not held while callback does network calls.
func (store *Store) WithClaim(ctx context.Context, key string, callback func() error) error {
	owner, err := store.self()
	if err != nil {
		return err
	}
	encoded, err := textutil.EncodeJSON(owner)
	if err != nil {
		return err
	}
	value := string(encoded)
	for {
		acquired := false
		err = store.transaction(ctx, func(connection *sql.Conn) error {
			var existingClaim string
			err := connection.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=?`, key).Scan(&existingClaim)
			if err == nil {
				var id procinfo.Identity
				if err = json.Unmarshal([]byte(existingClaim), &id); err != nil {
					return errors.New("invalid credential claim")
				}
				live, err := store.alive(id)
				if err != nil {
					return err
				}
				if live {
					return nil
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			_, err = connection.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
			acquired = err == nil
			return err
		})
		if err != nil {
			return err
		}
		if acquired {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	// The claim has no expiry. A release that fails here is still safe, because the next process takes the claim back once it finds this owner process dead.
	defer func() {
		_, _ = store.DB.ExecContext(context.Background(), `DELETE FROM meta WHERE key=? AND value=?`, key, value)
	}()
	return callback()
}
