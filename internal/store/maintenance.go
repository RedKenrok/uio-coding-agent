package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// ResolveDeleted finds a deleted conversation by ID or ID prefix. It uses IDs only because a tombstone's old name may already identify a different live conversation.
func (store *Store) ResolveDeleted(ctx context.Context, reference string) (conversation Conversation, err error) {
	err = store.transaction(ctx, func(connection *sql.Conn) error {
		rows, operationErr := connection.QueryContext(ctx, `SELECT `+conversationColumns+` FROM conversations WHERE deleted_at_ms IS NOT NULL AND (id=? OR (length(?)>=? AND substr(id,1,length(?))=?)) ORDER BY id=? DESC`, reference, reference, ShortIDLength, reference, reference, reference)
		if operationErr != nil {
			return operationErr
		}
		// The operation's result is already determined; closing this handle is cleanup only.
		defer func() { _ = rows.Close() }()
		if !rows.Next() {
			return &NotFoundError{Ref: reference, Deleted: true}
		}
		conversation, operationErr = scanConversation(rows)
		if operationErr != nil {
			return operationErr
		}
		if conversation.ID != reference && rows.Next() {
			return fmt.Errorf("ambiguous deleted conversation prefix %s", reference)
		}
		return rows.Err()
	})
	return
}

// maintenanceCheck verifies that the caller holds the conversation's lease with no active run, that the conversation is in the live or deleted state the operation needs, and that no work is still extending it.
func (store *Store) maintenanceCheck(ctx context.Context, connection *sql.Conn, run core.Run, deleted bool) error {
	if run.ID != "" {
		return errors.New("maintenance requires a lease without an active run")
	}
	if err := check(ctx, connection, run); err != nil {
		return err
	}
	var tombstone sql.NullInt64
	if err := connection.QueryRowContext(ctx, `SELECT deleted_at_ms FROM conversations WHERE id=?`, run.Conversation).Scan(&tombstone); err != nil {
		return err
	}
	if tombstone.Valid != deleted {
		return errors.New("conversation no longer has the required live/deleted state")
	}
	return store.idle(ctx, connection, run.Conversation)
}

// idle refuses a conversation with an unfinished run, or with a subagent that is still running or leased, because maintenance would change history that work still extends. The lease of a subagent that stopped before its run started counts for nothing: its owner is gone and it left no work to recover.
func (store *Store) idle(ctx context.Context, connection *sql.Conn, id string) error {
	var pending int
	if err := connection.QueryRowContext(ctx, `SELECT count(*) FROM runs WHERE conversation_id=? AND finished_at_ms IS NULL`, id).Scan(&pending); err != nil {
		return err
	}
	if pending != 0 {
		return errors.New("unfinished run must be recovered before maintenance")
	}
	if err := connection.QueryRowContext(ctx, `WITH RECURSIVE tree(id) AS (SELECT id
		FROM conversations
		WHERE parent_id=? AND origin='subagent'
		UNION ALL SELECT c.id
		FROM conversations c
		JOIN tree t ON c.parent_id=t.id
		WHERE c.origin='subagent') SELECT EXISTS(SELECT 1
		FROM runs
		WHERE conversation_id IN (SELECT id
		FROM tree) AND finished_at_ms IS NULL)`, id).Scan(&pending); err != nil {
		return err
	}
	if pending != 0 {
		return &BusyError{}
	}
	owners, err := queryAll(ctx, connection, `WITH RECURSIVE tree(id) AS (SELECT id
		FROM conversations
		WHERE parent_id=? AND origin='subagent'
		UNION ALL SELECT c.id
		FROM conversations c
		JOIN tree t ON c.parent_id=t.id
		WHERE c.origin='subagent') SELECT owner_boot_id,owner_pid,owner_start_us
		FROM leases
		WHERE conversation_id IN (SELECT id
		FROM tree)`, func(rows *sql.Rows) (procinfo.Identity, error) {
		var owner procinfo.Identity
		err := rows.Scan(&owner.Boot, &owner.PID, &owner.Start)
		return owner, err
	}, id)
	if err != nil {
		return err
	}
	for _, owner := range owners {
		// An owner that cannot be checked counts as running.
		if alive, err := store.alive(owner); err != nil || alive {
			return &BusyError{PID: owner.PID}
		}
	}
	return nil
}

// ForkBoundary returns the key of the earliest completed-run boundary, other than the latest, where fits accepts the replay size a fork would start with, or "" when none does. Only boundaries whose epoch used the current provider and model qualify, since a fork keeps that epoch.
func (store *Store) ForkBoundary(ctx context.Context, id string, fits func(current, size int64) bool) (string, error) {
	items, err := store.events(ctx, id)
	if err != nil {
		return "", err
	}
	var currentEpoch int64
	var provider, model string
	if err = store.DB.QueryRowContext(ctx, `SELECT id,provider,model FROM projection_epochs WHERE conversation_id=? ORDER BY id DESC LIMIT 1`, id).Scan(&currentEpoch, &provider, &model); err != nil {
		return "", err
	}
	current, err := epochSegments(ctx, store.DB, currentEpoch)
	if err != nil {
		return "", err
	}
	var currentBytes int64
	for _, segment := range current {
		currentBytes += int64(len(segment.bytes))
	}
	var boundaries []core.Event
	for _, event := range items {
		if event.Conversation == id && event.Kind == core.EventRunFinished {
			boundaries = append(boundaries, event)
		}
	}
	if len(boundaries) < 2 {
		return "", nil
	}
	for _, boundary := range boundaries[:len(boundaries)-1] {
		boundaryEvent := boundary.ID
		var epoch int64
		var candidateProvider, candidateModel string
		err = store.DB.QueryRowContext(ctx, `SELECT id,provider,model FROM projection_epochs WHERE conversation_id=? AND (reset_event_id IS NULL OR reset_event_id<=?) ORDER BY id DESC LIMIT 1`, id, boundaryEvent).Scan(&epoch, &candidateProvider, &candidateModel)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return "", err
		}
		if candidateProvider != provider || candidateModel != model {
			continue
		}
		parts, err := epochSegments(ctx, store.DB, epoch)
		if err != nil {
			return "", err
		}
		// A superseded epoch has no segments left, and a fork there would rebuild its whole history instead of starting small.
		if len(parts) == 0 {
			continue
		}
		allowed := map[int64]bool{}
		for _, event := range items {
			if event.Conversation != id || event.ID <= boundaryEvent {
				allowed[event.ID] = true
			}
		}
		var size int64
		for _, part := range parts {
			if part.source.Valid && !allowed[part.source.Int64] {
				break
			}
			size += int64(len(part.bytes))
		}
		if fits(currentBytes, size) {
			return boundary.Key, nil
		}
	}
	return "", nil
}

// eventByReference returns the local number of the conversation's own event whose key is reference or starts with it. A prefix needs ShortIDLength characters, and one that matches several events is refused rather than guessed.
func eventByReference(ctx context.Context, connection *sql.Conn, conversation, reference string) (int64, error) {
	if len(reference) < ShortIDLength {
		return 0, fmt.Errorf("--at requires an event ID of at least %d characters", ShortIDLength)
	}
	matches, err := queryAll(ctx, connection, `SELECT id FROM events WHERE conversation_id=? AND substr(key,1,length(?))=? LIMIT 2`, scanInt64, conversation, reference, reference)
	if err != nil {
		return 0, err
	}
	switch len(matches) {
	case 0:
		return 0, fmt.Errorf("--at must select an event of the immediate parent: no event %s", reference)
	case 1:
		return matches[0], nil
	}
	return 0, fmt.Errorf("event ID %s is ambiguous; give more characters", reference)
}

// Fork creates a conversation that inherits the parent's history up to a completed run and attaches the shell to it. Without a boundary event it forks at the parent's latest completed run, and with one at the last completed run at or before that event. The fork reuses the parent's projection epoch at that boundary, so the provider cache of the shared prefix stays valid.
func (store *Store) Fork(ctx context.Context, run core.Run, route procinfo.Route, name string, boundaryEvent string) (Conversation, error) {
	return store.ForkInto(ctx, run, route, name, boundaryEvent, "")
}

// ForkInto is Fork with an optional new working directory (for uio fork --here). When workDirectory is non-empty, the fork pins that directory while still inheriting the parent's prompt hash, context hash and projection epoch so the prompt cache stays valid.
func (store *Store) ForkInto(ctx context.Context, run core.Run, route procinfo.Route, name, boundaryEvent, workDirectory string) (conversation Conversation, err error) {
	err = store.transaction(ctx, func(connection *sql.Conn) error {
		if operationErr := store.maintenanceCheck(ctx, connection, run, false); operationErr != nil {
			return operationErr
		}
		if name != "" {
			if operationErr := validateName(ctx, connection, name); operationErr != nil {
				return operationErr
			}
		}
		var boundary sql.NullInt64
		if boundaryEvent != "" {
			// Any event of the parent selects the last completed run at or before it, so an event ID from a search or from history events branches right before the run that holds it. An event of the first run leaves no completed run, and the fork then starts without the parent's events.
			found, operationErr := eventByReference(ctx, connection, run.Conversation, boundaryEvent)
			if operationErr != nil {
				return operationErr
			}
			if operationErr := connection.QueryRowContext(ctx, `SELECT max(id) FROM events WHERE conversation_id=? AND kind='run_finished' AND id<=?`, run.Conversation, found).Scan(&boundary); operationErr != nil {
				return operationErr
			}
		} else {
			if operationErr := connection.QueryRowContext(ctx, `SELECT max(id) FROM events WHERE conversation_id=? AND kind='run_finished'`, run.Conversation).Scan(&boundary); operationErr != nil {
				return operationErr
			}
		}
		id, operationErr := newID()
		if operationErr != nil {
			return operationErr
		}
		var nameValue any
		if name != "" {
			nameValue = name
		}
		var workDirOverride any
		if workDirectory != "" {
			workDirOverride = workDirectory
		}
		_, operationErr = connection.ExecContext(ctx, `INSERT INTO conversations(id,name,origin,parent_id,fork_event_id,prompt_hash,work_dir,context_hash,created_at_ms,last_active_at_ms) SELECT ?,?,'fork',id,?,prompt_hash,coalesce(?,work_dir),context_hash,?,?
			FROM conversations
			WHERE id=?`, id, nameValue, boundary, workDirOverride, now(), now(), run.Conversation)
		if operationErr != nil {
			return operationErr
		}
		// Keep media referenced by the parent conversation alive for the fork through retention and later compactions.
		if _, operationErr = connection.ExecContext(ctx, `INSERT OR IGNORE INTO conversation_media(conversation_id,hash) SELECT ?,hash FROM conversation_media WHERE conversation_id=?`, id, run.Conversation); operationErr != nil {
			return operationErr
		}
		// Select the epoch at the chosen boundary, rather than today's latest model or reset in the parent.
		var epoch int64
		operationErr = connection.QueryRowContext(ctx, `SELECT id FROM projection_epochs WHERE conversation_id=? AND (reset_event_id IS NULL OR reset_event_id<=?) ORDER BY id DESC LIMIT 1`, run.Conversation, boundary).Scan(&epoch)
		if operationErr != nil && !errors.Is(operationErr, sql.ErrNoRows) {
			return operationErr
		}
		if operationErr == nil {
			items, operationErr := history(ctx, connection, id, true)
			if operationErr != nil {
				return operationErr
			}
			allowed := map[int64]bool{}
			for _, event := range items {
				allowed[event.ID] = true
			}
			parts, operationErr := epochSegments(ctx, connection, epoch)
			if operationErr != nil {
				return operationErr
			}
			// A superseded epoch has no segments left, so through stays -1: the fork then gets no epoch, and its first admission renders its history into a new one.
			through := -1
			for index, part := range parts {
				if part.source.Valid && !allowed[part.source.Int64] {
					break
				}
				through = index
			}
			if through >= 0 {
				var contract epochContract
				if contract, operationErr = epochContractOf(ctx, connection, epoch); operationErr != nil {
					return operationErr
				}
				// The branch records the parent's renderer version, because that version rendered the bytes it inherits. When it differs from this build, the branch's first admission rebuilds the epoch like any contract change.
				if _, operationErr = newEpoch(ctx, connection, id, epochSpecification{contract: contract, inherit: epoch, through: through}); operationErr != nil {
					return operationErr
				}
			}
		}
		if operationErr = attach(ctx, connection, route, id); operationErr != nil {
			return operationErr
		}
		conversation, operationErr = scanConversation(connection.QueryRowContext(ctx, `SELECT `+conversationColumns+` FROM conversations WHERE id=?`, id))
		return operationErr
	})
	return
}

// QueueInstructionsRefresh records a refreshed AGENTS.md notice for the conversation under its maintenance lease so the next prompt appends it after the inherited history without modifying the cached prefix.
func (store *Store) QueueInstructionsRefresh(ctx context.Context, run core.Run, notice core.Notice) error {
	encoded, err := textutil.EncodeJSON(notice)
	if err != nil {
		return err
	}
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := store.maintenanceCheck(ctx, connection, run, false); err != nil {
			return err
		}
		_, err := connection.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, instructionsRefreshKey(run.Conversation), string(encoded))
		return err
	})
}

// Delete marks a conversation as deleted without removing data, so it can still be restored until cleanup purges it. Shells attached to it move to fresh conversations first.
func (store *Store) Delete(ctx context.Context, run core.Run) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := store.maintenanceCheck(ctx, connection, run, false); err != nil {
			return err
		}
		if err := store.reattachShells(ctx, connection, run.Conversation); err != nil {
			return err
		}
		_, err := connection.ExecContext(ctx, `UPDATE conversations SET deleted_at_ms=? WHERE id=?`, now(), run.Conversation)
		return err
	})
}

// reattachShells moves every live shell whose current conversation is id to a fresh empty conversation, so its next prompt does not land in a conversation that is going away.
func (store *Store) reattachShells(ctx context.Context, connection *sql.Conn, id string) error {
	routes, err := queryAll(ctx, connection, `SELECT a.shell_key,a.owner_boot_id,a.shell_pid,a.shell_start_us FROM shell_attachments a WHERE a.conversation_id=? AND a.id=(SELECT max(b.id) FROM shell_attachments b WHERE b.shell_key=a.shell_key)`, func(rows *sql.Rows) (procinfo.Route, error) {
		var route procinfo.Route
		var boot sql.NullString
		var pid, start sql.NullInt64
		err := rows.Scan(&route.Key, &boot, &pid, &start)
		if boot.Valid {
			route.Owner = &procinfo.Identity{Boot: boot.String, PID: int(pid.Int64), Start: start.Int64}
		}
		return route, err
	}, id)
	if err != nil {
		return err
	}
	for _, route := range routes {
		// Unknown owners stay attached conservatively; a dead shell needs no replacement.
		if route.Owner != nil {
			alive, inspectError := store.alive(*route.Owner)
			if inspectError == nil && !alive {
				continue
			}
		}
		fresh, err := create(ctx, connection, "shell", "")
		if err != nil {
			return err
		}
		if err = attach(ctx, connection, route, fresh.ID); err != nil {
			return err
		}
	}
	return nil
}

// Restore brings a deleted conversation back. It keeps the old name unless explicit is set, in which case name replaces it (an empty name restores it unnamed). A name that a live conversation now uses is refused.
func (store *Store) Restore(ctx context.Context, run core.Run, name string, explicit bool) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := store.maintenanceCheck(ctx, connection, run, true); err != nil {
			return err
		}
		var previousName, scope string
		if err := connection.QueryRowContext(ctx, `SELECT coalesce(name,''),name_scope FROM conversations WHERE id=?`, run.Conversation).Scan(&previousName, &scope); err != nil {
			return err
		}
		if !explicit {
			name = previousName
		}
		var nameValue any
		if name != "" {
			if err := validateName(ctx, connection, name); err != nil {
				return err
			}
			var used int
			if err := connection.QueryRowContext(ctx, `SELECT count(*) FROM conversations WHERE name=? AND name_scope=? AND deleted_at_ms IS NULL`, name, scope).Scan(&used); err != nil {
				return err
			}
			if used != 0 {
				return fmt.Errorf("name %q is in use; restore with --name NEW_NAME or --name \"\"", name)
			}
			nameValue = name
		}
		_, err := connection.ExecContext(ctx, `UPDATE conversations SET deleted_at_ms=NULL,name=? WHERE id=?`, nameValue, run.Conversation)
		return err
	})
}
