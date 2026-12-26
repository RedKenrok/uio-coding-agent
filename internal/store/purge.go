package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// ForkedError refuses to purge a conversation that forks still read their history through: a fork inherits its parent's events by reference, so purging the parent would destroy part of every fork.
type ForkedError struct{ Forks []Conversation }

// Error lists the forks by name and short ID, so the user knows which to purge first.
func (forkedError *ForkedError) Error() string {
	labels := make([]string, len(forkedError.Forks))
	for i, fork := range forkedError.Forks {
		labels[i] = fork.ID[:min(12, len(fork.ID))]
		if fork.Name != "" {
			labels[i] = fork.Name + " (" + labels[i] + ")"
		}
	}
	return "conversation has forks that read its history: " + strings.Join(labels, ", ") + "; purge them first"
}

// ErrReferenced reports a conversation that a run or budget outside it still depends on, for example a subagent run whose parent has not finished.
var ErrReferenced = errors.New("conversation is still referenced by another conversation's unfinished run or held budget; retry after it finishes")

// Purged describes a completed purge.
type Purged struct {
	// Parent is the conversation a purged fork inherited its earlier history from. That history stays there. Its ID is empty for a conversation that is not a fork.
	Parent Conversation
	// Subagents is the count of nested subagent conversations removed with the purged conversation.
	Subagents int
	// UsageRequests is the count of orphaned provider_requests rows for this project that remain in storage after the purge.
	UsageRequests int
	// WALPending reports that another connection was reading, so the write-ahead log still holds frames of the purged rows until a later checkpoint truncates it.
	WALPending bool
}

// Purge removes a conversation and its subagents from storage now, live or deleted, under the caller's maintenance lease. Freed pages are zeroed and the WAL is truncated when no other connection reads, so the content does not survive in free pages or old frames. vacuumPages bounds how many free pages go back to the filesystem; pages left over are already zeroed, so they hold no content.
func (store *Store) Purge(ctx context.Context, run core.Run, vacuumPages int) (purged Purged, err error) {
	connection, err := store.DB.Conn(ctx)
	if err != nil {
		return purged, err
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = connection.Close() }()
	err = public(transactionConnection(ctx, connection, func(connection *sql.Conn) error {
		if run.ID != "" {
			return errors.New("maintenance requires a lease without an active run")
		}
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		if err := store.idle(ctx, connection, run.Conversation); err != nil {
			return err
		}
		group, err := nestedGroup(ctx, connection, run.Conversation)
		if err != nil {
			return err
		}
		marks, arguments := placeholders(group)
		forks, err := queryAll(ctx, connection, `SELECT `+conversationColumns+` FROM conversations WHERE origin='fork' AND parent_id IN (`+marks+`) ORDER BY created_at_ms,id`, func(rows *sql.Rows) (Conversation, error) { return scanConversation(rows) }, arguments...)
		if err != nil {
			return err
		}
		if len(forks) > 0 {
			return &ForkedError{Forks: forks}
		}
		if purged.Parent, err = forkParent(ctx, connection, run.Conversation); err != nil {
			return err
		}
		if err := store.reattachShells(ctx, connection, run.Conversation); err != nil {
			return err
		}
		// Candidate counts any lease in the group as protection, including the one this purge holds, so it is released first; a refusal rolls the release back.
		if _, err := connection.ExecContext(ctx, `DELETE FROM leases WHERE conversation_id=? AND token=?`, run.Conversation, run.Token); err != nil {
			return err
		}
		candidate, found, err := retentionConnection{connection}.Candidate(ctx, run.Conversation)
		if err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		if candidate.Protected {
			return ErrReferenced
		}
		purged.Subagents = max(len(candidate.Group)-1, 0)
		groupMarks, groupArguments := placeholders(candidate.Group)
		projects, err := queryAll(ctx, connection, `SELECT DISTINCT work_dir FROM conversations WHERE id IN (`+groupMarks+`) AND work_dir IS NOT NULL AND work_dir<>''`, scanString, groupArguments...)
		if err != nil {
			return err
		}
		if _, err := deleteGroup(ctx, connection, candidate.Group); err != nil {
			return err
		}
		if len(projects) > 0 {
			projectMarks, projectArguments := placeholders(projects)
			if err := connection.QueryRowContext(ctx, `SELECT count(*) FROM provider_requests WHERE conversation_id IS NULL AND project IN (`+projectMarks+`)`, projectArguments...).Scan(&purged.UsageRequests); err != nil {
				return err
			}
		}
		_, err = sweep(ctx, connection)
		return err
	}))
	if err != nil {
		return purged, err
	}
	if err = vacuum(ctx, connection, vacuumPages); err != nil {
		return purged, err
	}
	purged.WALPending, err = truncateWAL(ctx, connection)
	return purged, err
}

// truncateWAL empties the WAL file and reports whether frames had to stay. A checkpoint waits for other connections' reads to end; the store's long busy timeout would let another uio stall the purge, so the wait is shortened and a leftover is reported instead.
func truncateWAL(ctx context.Context, connection *sql.Conn) (pending bool, err error) {
	var previous int
	if err = connection.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&previous); err != nil {
		return false, err
	}
	if _, err = connection.ExecContext(ctx, `PRAGMA busy_timeout=200`); err != nil {
		return false, err
	}
	defer func() {
		if _, resetError := connection.ExecContext(context.Background(), fmt.Sprintf(`PRAGMA busy_timeout=%d`, previous)); resetError != nil && err == nil {
			err = resetError
		}
	}()
	complete, err := checkpoint(ctx, connection, "TRUNCATE")
	if IsDatabaseBusy(err) {
		return true, nil
	}
	return !complete, err
}

// forkParent returns the conversation a fork inherits from, live or deleted, or an empty Conversation when id is not a fork.
func forkParent(ctx context.Context, connection *sql.Conn, id string) (Conversation, error) {
	parent, err := scanConversation(connection.QueryRowContext(ctx, `SELECT p.id,coalesce(p.name,''),coalesce(p.work_dir,''),p.origin,p.last_active_at_ms,coalesce(p.parent_id,'') FROM conversations f JOIN conversations p ON p.id=f.parent_id WHERE f.id=? AND f.origin='fork'`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Conversation{}, nil
	}
	return parent, err
}
