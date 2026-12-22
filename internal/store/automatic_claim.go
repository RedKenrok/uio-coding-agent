package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// automaticCleanupClaim is the meta row that records the latest automatic cleanup. Owner is set while the pass runs, so a pass that died does not block the next one; Token lets only the claiming process finish its own claim.
type automaticCleanupClaim struct {
	LastMS int64              `json:"last_ms"`
	Owner  *procinfo.Identity `json:"owner,omitempty"`
	Token  string             `json:"token"`
}

// ClaimAutomaticCleanup lets at most one process run automatic cleanup per interval. A claim whose owner has stopped no longer blocks; one inside the interval still does.
func (store *Store) ClaimAutomaticCleanup(ctx context.Context, hours int) (string, error) {
	// Nearly every invocation finds a claim inside the interval. Reading it on the open connection settles that without a second connection, which would parse the schema again, and without the write lock. A claim that may be due is decided under the lock below, because another process can claim it in between.
	if due, err := store.automaticCleanupDue(ctx, hours); err != nil || !due {
		return "", err
	}
	maintenance, err := store.maintenanceStore(ctx)
	if err != nil {
		return "", err
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = maintenance.Close() }()
	owner, err := store.self()
	if err != nil {
		return "", err
	}
	token, err := newID()
	if err != nil {
		return "", err
	}
	claimed := false
	err = maintenance.transaction(ctx, func(connection *sql.Conn) error {
		var storedClaim string
		err := connection.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='automatic_cleanup'`).Scan(&storedClaim)
		if err == nil {
			var prior automaticCleanupClaim
			if err = json.Unmarshal([]byte(storedClaim), &prior); err != nil {
				return err
			}
			if prior.Owner != nil {
				alive, err := store.alive(*prior.Owner)
				if err != nil {
					return err
				}
				if alive {
					return nil
				}
			}
			if max(int64(0), now()-prior.LastMS) < int64(hours)*3600000 {
				return nil
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		encoded, err := textutil.EncodeJSON(automaticCleanupClaim{LastMS: now(), Owner: &owner, Token: token})
		if err != nil {
			return err
		}
		_, err = connection.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES ('automatic_cleanup',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, string(encoded))
		claimed = err == nil
		return err
	})
	if err != nil || !claimed {
		return "", err
	}
	return token, nil
}

// automaticCleanupDue reports whether the last automatic cleanup started at least hours ago, or never ran. A claim inside the interval blocks whether or not its owner still runs.
func (store *Store) automaticCleanupDue(ctx context.Context, hours int) (bool, error) {
	var storedClaim string
	err := store.DB.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='automatic_cleanup'`).Scan(&storedClaim)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var prior automaticCleanupClaim
	if err = json.Unmarshal([]byte(storedClaim), &prior); err != nil {
		return false, err
	}
	return max(int64(0), now()-prior.LastMS) >= int64(hours)*3600000, nil
}

// FinishAutomaticCleanup clears the owner of the claim token took, so the interval alone decides when the next pass runs. A claim another process has taken since is left alone.
func (store *Store) FinishAutomaticCleanup(ctx context.Context, token string) error {
	maintenance, err := store.maintenanceStore(ctx)
	if err != nil {
		return err
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = maintenance.Close() }()
	return maintenance.transaction(ctx, func(connection *sql.Conn) error {
		var storedClaim string
		if err := connection.QueryRowContext(ctx, `SELECT value FROM meta WHERE key='automatic_cleanup'`).Scan(&storedClaim); err != nil {
			return err
		}
		var claim automaticCleanupClaim
		if err := json.Unmarshal([]byte(storedClaim), &claim); err != nil {
			return err
		}
		if claim.Token != token {
			return nil
		}
		claim.Owner = nil
		encoded, err := textutil.EncodeJSON(claim)
		if err != nil {
			return err
		}
		_, err = connection.ExecContext(ctx, `UPDATE meta SET value=? WHERE key='automatic_cleanup'`, string(encoded))
		return err
	})
}
