package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// This file holds what cleanup needs from storage: a dedicated maintenance connection, a read-only snapshot of the facts retention plans from, and small primitives that recheck and delete under the write lock. Which conversations expire, in what order and how much one pass may do is decided in internal/retention; nothing here knows it.

// ErrAncestryCycle reports fork or subagent parents that loop back on themselves. Schema rules prevent it, so meeting one means the database is damaged and nothing may be removed.
var ErrAncestryCycle = errors.New("conversation ancestry cycle during cleanup")

// RetentionConversation is one conversation as retention reads it: the facts that eligibility and protection depend on, without any judgment about them.
type RetentionConversation struct {
	ID           string
	Parent       string
	Origin       string
	Named        bool
	Deleted      bool
	DeletedAt    int64
	LastActiveAt int64
	// HasUserMessage reports a user message in the conversation's own events or in the history a fork inherits up to its fork boundary, because inherited history makes a fork worth keeping even before its first local prompt.
	HasUserMessage bool
	// Busy reports state that must survive: a lease, or an unfinished run or root run. Only the snapshot fills it; a recheck reports the same through RetentionCandidate.Protected.
	Busy bool
}

// RetentionAttachment is one shell attachment. Rank counts the attachments of the same shell at or after this one, so the newest attachment of a shell has rank 1.
type RetentionAttachment struct {
	ID           int64
	ShellKey     string
	Conversation string
	// Owner is nil when the shell identity was not recorded.
	Owner *procinfo.Identity
	Rank  int
}

// RetentionRunLink ties a run to the root run whose budget it shares. Active means either run is unfinished, because an unfinished child's cap still counts against the root's pool.
type RetentionRunLink struct {
	Root   string
	Child  string
	Active bool
}

// RetentionPromptUse pairs a stored prompt with a conversation that froze it; Conversation is "" for a prompt no conversation uses. A dry run counts from it the prompts a pass would free.
type RetentionPromptUse struct {
	Hash         string
	Conversation string
}

// RetentionGroupSize measures how much a group of conversations stores, so retention can judge how long deleting it would hold the write lock.
type RetentionGroupSize struct {
	Events       int64
	EventBytes   int64
	Segments     int64
	SegmentBytes int64
	Attachments  int64
}

// RetentionCandidate is a removal root reread under the write lock, with every fact that may have changed since planning.
type RetentionCandidate struct {
	Conversation RetentionConversation
	// Group is the root and its nested subagent conversations, deepest first.
	Group []string
	// Protected reports a lease, a dependent fork, an unfinished run, or a run outside the group that still depends on the group's runs. No policy may remove a protected group, because each of these would leave other stored data pointing at missing rows.
	Protected   bool
	Attachments []RetentionAttachment
}

// RetentionReader reads one consistent snapshot for planning.
type RetentionReader interface {
	Conversations(context.Context) ([]RetentionConversation, error)
	Attachments(context.Context) ([]RetentionAttachment, error)
	RunLinks(context.Context) ([]RetentionRunLink, error)
	PromptUses(context.Context) ([]RetentionPromptUse, error)
	GroupSize(context.Context, []string) (RetentionGroupSize, error)
}

// RetentionWriter rechecks and removes data inside one write transaction. A plan made from a snapshot is never authority to delete, so every removal starts with one of these rereads.
type RetentionWriter interface {
	Attachment(ctx context.Context, id int64) (RetentionAttachment, bool, error)
	DeleteAttachment(ctx context.Context, id int64) (int, error)
	Candidate(ctx context.Context, root string) (RetentionCandidate, bool, error)
	GroupSize(context.Context, []string) (RetentionGroupSize, error)
	// DeleteGroup removes every row of a candidate's group and reports how many shell attachments went with it.
	DeleteGroup(ctx context.Context, group []string) (int, error)
}

// Maintenance is a dedicated connection for cleanup.
type Maintenance struct {
	store      *Store
	connection *sql.Conn
}

// maintenanceStore opens a separate pool for maintenance, because maintenance gives up on a busy lock after 10 ms and that short timeout must not apply to normal event writes.
func (store *Store) maintenanceStore(ctx context.Context) (*Store, error) {
	var sequence int
	var name, path string
	if err := store.DB.QueryRowContext(ctx, `PRAGMA database_list`).Scan(&sequence, &name, &path); err != nil {
		return nil, err
	}
	location := url.URL{Scheme: "file", Path: path}
	database, err := sql.Open("sqlite3", location.String()+"?_busy_timeout=10&_foreign_keys=on&_synchronous=FULL&_secure_delete=on")
	if err != nil {
		return nil, err
	}
	database.SetMaxOpenConns(1)
	return &Store{DB: database, Pause: store.Pause, prompt: store.prompt, processes: store.processes}, nil
}

// Maintenance opens the maintenance connection. One pinned connection keeps a pass's read snapshot and its later write transactions on the same SQLite handle.
func (store *Store) Maintenance(ctx context.Context) (*Maintenance, error) {
	maintenance, err := store.maintenanceStore(ctx)
	if err != nil {
		return nil, err
	}
	connection, err := maintenance.DB.Conn(ctx)
	if err != nil {
		// The connection failure is the result; closing the pool is cleanup only.
		_ = maintenance.Close()
		return nil, err
	}
	return &Maintenance{store: maintenance, connection: connection}, nil
}

// ReadOnlyMaintenance pins a connection from this store for dry-run retention planning without opening a write handle. Close releases only that connection, leaving the store open.
func (store *Store) ReadOnlyMaintenance(ctx context.Context) (*Maintenance, error) {
	connection, err := store.DB.Conn(ctx)
	if err != nil {
		return nil, err
	}
	return &Maintenance{connection: connection}, nil
}

// Close releases the connection and, when Maintenance owns a separate pool, closes that pool too.
func (maintenance *Maintenance) Close() error {
	err := maintenance.connection.Close()
	if maintenance.store == nil {
		return err
	}
	// The pool close below reports any failure that matters.
	return maintenance.store.Close()
}

// Read runs fn on one read transaction, so a plan sees a single consistent state.
func (maintenance *Maintenance) Read(ctx context.Context, callback func(RetentionReader) error) error {
	return readConnection(ctx, maintenance.connection, func(connection *sql.Conn) error { return callback(retentionConnection{connection}) })
}

// Write runs fn in one write transaction; everything fn removes commits or rolls back together.
func (maintenance *Maintenance) Write(ctx context.Context, callback func(RetentionWriter) error) error {
	return transactionConnection(ctx, maintenance.connection, func(connection *sql.Conn) error { return callback(retentionConnection{connection}) })
}

// Sweep removes prompts and settings snapshots that nothing references any more, and reports how many prompts it removed.
func (maintenance *Maintenance) Sweep(ctx context.Context) (prompts int, err error) {
	err = transactionConnection(ctx, maintenance.connection, func(connection *sql.Conn) error {
		prompts, err = sweep(ctx, connection)
		return err
	})
	return
}

// sweep deletes unreferenced prompts and settings snapshots. They are shared between conversations, so they can only go once the last conversation using them has gone.
func sweep(ctx context.Context, connection *sql.Conn) (int, error) {
	snapshots, err := connection.ExecContext(ctx, `DELETE FROM settings_snapshots WHERE NOT EXISTS(SELECT 1 FROM events WHERE settings_digest=settings_snapshots.digest)`)
	if err != nil {
		return 0, err
	}
	// uio 0.1.0 left queued instruction refreshes behind when it purged a conversation.
	if _, err := connection.ExecContext(ctx, `DELETE FROM meta WHERE key LIKE 'instructions_refresh:%' AND NOT EXISTS(SELECT 1 FROM conversations c WHERE meta.key='instructions_refresh:'||c.id)`); err != nil {
		return 0, err
	}
	result, err := connection.ExecContext(ctx, `DELETE FROM prompts WHERE NOT EXISTS(SELECT 1 FROM conversations c WHERE c.prompt_hash=prompts.hash)`)
	if err != nil {
		return 0, err
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	removedSnapshots, err := snapshots.RowsAffected()
	if err != nil || removed+removedSnapshots == 0 {
		return 0, err
	}
	return int(removed), markRemovedText(ctx, connection)
}

// requestedWait is how long a removal that the user asked for waits for the reads of other connections before it empties the write-ahead log. backgroundWait is the same for work that the user does not wait for.
const (
	requestedWait  = 200 * time.Millisecond
	backgroundWait = 10 * time.Millisecond
)

// ReclaimSpace returns up to pages free pages to the filesystem and empties the WAL, so frames of removed rows do not stay on disk. It reports whether frames had to stay, because another connection was reading. requested lets it wait longer for such a reader, for a pass that the user asked for. While frames stay, the database file has not shrunk yet, even though Size already reports the smaller size.
func (maintenance *Maintenance) ReclaimSpace(ctx context.Context, pages int, requested bool) (walPending bool, err error) {
	if err = vacuum(ctx, maintenance.connection, pages); err != nil {
		return false, err
	}
	wait := backgroundWait
	if requested {
		wait = requestedWait
	}
	return emptyLog(ctx, maintenance.connection, wait)
}

// Size is the database size in bytes: its pages, including free ones not yet returned to the filesystem, without the write-ahead log. It reads committed changes that are still in the log, so it measures what the file holds once they are checkpointed, which can be smaller than the file on disk while another connection's read blocks that checkpoint.
func (maintenance *Maintenance) Size(ctx context.Context) (int64, error) {
	var pages, size int64
	if err := maintenance.connection.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pages); err != nil {
		return 0, err
	}
	err := maintenance.connection.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&size)
	return pages * size, err
}

// vacuumChunkPages is how many free pages one write transaction returns when the whole free list goes. Each chunk releases the write lock, so a prompt waiting to write gets it well within its busy timeout even when the free list is large.
const vacuumChunkPages = 16384

// vacuum returns up to pages free pages to the filesystem. Zero pages returns the whole free list, one chunk per write transaction.
func vacuum(ctx context.Context, connection *sql.Conn, pages int) error {
	if pages > 0 {
		return incrementalVacuum(ctx, connection, pages)
	}
	for {
		var free int
		if err := connection.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free); err != nil || free == 0 {
			return err
		}
		if err := incrementalVacuum(ctx, connection, vacuumChunkPages); err != nil {
			return err
		}
	}
}

// incrementalVacuum returns up to pages free pages to the filesystem in one write transaction. pages must be positive, because SQLite reads incremental_vacuum(0) as the whole free list.
func incrementalVacuum(ctx context.Context, connection *sql.Conn, pages int) error {
	// Vacuum emits rows as it works; consume them all so the bound applies to the requested page count.
	rows, err := connection.QueryContext(ctx, fmt.Sprintf(`PRAGMA incremental_vacuum(%d)`, pages))
	if err != nil {
		return err
	}
	for rows.Next() {
	}
	err = rows.Err()
	// The result is determined by the rows read; closing the handle is cleanup only.
	_ = rows.Close()
	return err
}

// checkpoint copies WAL frames into the database file and reports whether every frame was copied. A TRUNCATE checkpoint that another connection's read blocks degrades to PASSIVE and reports false, leaving the WAL file in place.
func checkpoint(ctx context.Context, connection *sql.Conn, mode string) (bool, error) {
	var busy, frames, copied int
	if err := connection.QueryRowContext(ctx, `PRAGMA wal_checkpoint(`+mode+`)`).Scan(&busy, &frames, &copied); err != nil {
		return false, err
	}
	return busy == 0 && frames == copied, nil
}

// retentionConnection implements both the reader and the writer on the transaction's connection, so a snapshot read and a recheck use the same queries.
type retentionConnection struct{ connection *sql.Conn }

// conversationAncestry is a snapshot row with the two event IDs that decide whether a fork inherits a user message: its fork boundary and its first local user message, 0 when absent.
type conversationAncestry struct {
	conversation            RetentionConversation
	forkEventID             int64
	firstUserMessageEventID int64
}

// Conversations returns every conversation with inherited user messages already resolved.
func (retention retentionConnection) Conversations(ctx context.Context) ([]RetentionConversation, error) {
	rows, err := queryAll(ctx, retention.connection, `SELECT c.id,coalesce(c.parent_id,''),c.origin,c.name IS NOT NULL,c.deleted_at_ms,c.last_active_at_ms,
 EXISTS(SELECT 1 FROM events e WHERE e.conversation_id=c.id AND e.kind='user_message'),
 EXISTS(SELECT 1 FROM leases l WHERE l.conversation_id=c.id) OR EXISTS(SELECT 1 FROM runs r LEFT JOIN runs root ON root.id=r.root_run_id
   WHERE r.conversation_id=c.id AND (r.finished_at_ms IS NULL OR (root.id IS NOT NULL AND root.finished_at_ms IS NULL))),
 coalesce(c.fork_event_id,0),coalesce((SELECT min(id) FROM events e WHERE e.conversation_id=c.id AND e.kind='user_message'),0)
 FROM conversations c`, func(rows *sql.Rows) (conversationAncestry, error) {
		var row conversationAncestry
		conversation := &row.conversation
		var deleted sql.NullInt64
		err := rows.Scan(&conversation.ID, &conversation.Parent, &conversation.Origin, &conversation.Named, &deleted, &conversation.LastActiveAt, &conversation.HasUserMessage, &conversation.Busy, &row.forkEventID, &row.firstUserMessageEventID)
		conversation.Deleted, conversation.DeletedAt = deleted.Valid, deleted.Int64
		return row, err
	})
	if err != nil {
		return nil, err
	}
	return inheritUserMessages(rows)
}

// inheritUserMessages marks each fork whose ancestors hold a user message at or before its fork boundary. It is the only place that decides what a fork inherits: the snapshot plan passes every conversation, and visibleUserMessage passes one fork with its ancestors. A fork whose parent is missing from rows inherits nothing.
func inheritUserMessages(rows []conversationAncestry) ([]RetentionConversation, error) {
	byID := make(map[string]*conversationAncestry, len(rows))
	for index := range rows {
		byID[rows[index].conversation.ID] = &rows[index]
	}
	visiting, inherited := map[string]bool{}, map[string]bool{}
	var inherits func(string) (bool, error)
	inherits = func(id string) (bool, error) {
		if value, found := inherited[id]; found {
			return value, nil
		}
		if visiting[id] {
			return false, ErrAncestryCycle
		}
		visiting[id] = true
		row := byID[id]
		result := false
		if parent := byID[row.conversation.Parent]; row.conversation.Origin == "fork" && parent != nil {
			result = row.forkEventID != 0 && parent.firstUserMessageEventID != 0 && parent.firstUserMessageEventID <= row.forkEventID
			if !result {
				var err error
				if result, err = inherits(parent.conversation.ID); err != nil {
					return false, err
				}
			}
		}
		delete(visiting, id)
		inherited[id] = result
		return result, nil
	}
	conversations := make([]RetentionConversation, len(rows))
	for index, row := range rows {
		conversation := row.conversation
		if !conversation.HasUserMessage && conversation.Origin == "fork" {
			var err error
			if conversation.HasUserMessage, err = inherits(conversation.ID); err != nil {
				return nil, err
			}
		}
		conversations[index] = conversation
	}
	return conversations, nil
}

// rankedAttachment selects attachments with their rank among the rows of the same shell. The shell_attachments_current index on (shell_key, id) keeps the rank subquery cheap.
const rankedAttachment = `SELECT a.id,a.shell_key,a.conversation_id,a.owner_boot_id,a.shell_pid,a.shell_start_us,(SELECT count(*) FROM shell_attachments b WHERE b.shell_key=a.shell_key AND b.id>=a.id) FROM shell_attachments a`

// Attachments returns every attachment, newest first.
func (retention retentionConnection) Attachments(ctx context.Context) ([]RetentionAttachment, error) {
	return queryAll(ctx, retention.connection, rankedAttachment+` ORDER BY a.id DESC`, func(rows *sql.Rows) (RetentionAttachment, error) {
		return scanAttachment(rows)
	})
}

// scanAttachment reads one rankedAttachment row.
func scanAttachment(row interface{ Scan(...any) error }) (RetentionAttachment, error) {
	var attachment RetentionAttachment
	var boot sql.NullString
	var processID, start sql.NullInt64
	if err := row.Scan(&attachment.ID, &attachment.ShellKey, &attachment.Conversation, &boot, &processID, &start, &attachment.Rank); err != nil {
		return attachment, err
	}
	if boot.Valid {
		attachment.Owner = &procinfo.Identity{Boot: boot.String, PID: int(processID.Int64), Start: start.Int64}
	}
	return attachment, nil
}

// RunLinks lists the root links cleanup must respect: those where either run is unfinished, and finished ones whose child run_started event lacks the root ID, because clearing such a link would lose the only record of which pool the child used.
func (retention retentionConnection) RunLinks(ctx context.Context) ([]RetentionRunLink, error) {
	return queryAll(ctx, retention.connection, `SELECT root.conversation_id,r.conversation_id,r.finished_at_ms IS NULL OR root.finished_at_ms IS NULL
		FROM runs r
		JOIN runs root ON root.id=r.root_run_id
		WHERE r.finished_at_ms IS NULL OR root.finished_at_ms IS NULL OR NOT EXISTS(SELECT 1
		FROM events e
		WHERE e.conversation_id=r.conversation_id AND e.run_id=r.id AND e.kind='run_started' AND e.kind IN ('run_started','user_message','run_finished') AND json_extract(e.payload_json,'$.root_run_id')=r.root_run_id)`, func(rows *sql.Rows) (RetentionRunLink, error) {
		var link RetentionRunLink
		err := rows.Scan(&link.Root, &link.Child, &link.Active)
		return link, err
	})
}

// PromptUses lists every stored prompt once per conversation that uses it.
func (retention retentionConnection) PromptUses(ctx context.Context) ([]RetentionPromptUse, error) {
	return queryAll(ctx, retention.connection, `SELECT p.hash,coalesce(c.id,'') FROM prompts p LEFT JOIN conversations c ON c.prompt_hash=p.hash`, func(rows *sql.Rows) (RetentionPromptUse, error) {
		var use RetentionPromptUse
		err := rows.Scan(&use.Hash, &use.Conversation)
		return use, err
	})
}

// placeholders returns one SQL parameter per ID and the IDs as arguments, for an IN list.
func placeholders(ids []string) (string, []any) {
	arguments := make([]any, len(ids))
	for index, id := range ids {
		arguments[index] = id
	}
	return strings.TrimSuffix(strings.Repeat("?,", len(ids)), ","), arguments
}

// GroupSize counts the rows and payload bytes that deleting the group would touch.
func (retention retentionConnection) GroupSize(ctx context.Context, ids []string) (RetentionGroupSize, error) {
	var size RetentionGroupSize
	marks, arguments := placeholders(ids)
	if err := retention.connection.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(length(payload_json)),0) FROM events WHERE conversation_id IN (`+marks+`)`, arguments...).Scan(&size.Events, &size.EventBytes); err != nil {
		return size, err
	}
	if err := retention.connection.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(length(replay_json)),0) FROM request_segments WHERE epoch_id IN (SELECT id FROM projection_epochs WHERE conversation_id IN (`+marks+`))`, arguments...).Scan(&size.Segments, &size.SegmentBytes); err != nil {
		return size, err
	}
	err := retention.connection.QueryRowContext(ctx, `SELECT count(*) FROM shell_attachments WHERE conversation_id IN (`+marks+`)`, arguments...).Scan(&size.Attachments)
	return size, err
}

// Attachment rereads one attachment and its current rank; false means it is already gone.
func (retention retentionConnection) Attachment(ctx context.Context, id int64) (RetentionAttachment, bool, error) {
	attachment, err := scanAttachment(retention.connection.QueryRowContext(ctx, rankedAttachment+` WHERE a.id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return attachment, false, nil
	}
	return attachment, err == nil, err
}

// DeleteAttachment removes one attachment row and reports how many rows went.
func (retention retentionConnection) DeleteAttachment(ctx context.Context, id int64) (int, error) {
	result, err := retention.connection.ExecContext(ctx, `DELETE FROM shell_attachments WHERE id=?`, id)
	if err != nil {
		return 0, err
	}
	removed, err := result.RowsAffected()
	return int(removed), err
}

// Candidate rereads a removal root and its group under the write lock. false means the root is already gone.
func (retention retentionConnection) Candidate(ctx context.Context, root string) (RetentionCandidate, bool, error) {
	var candidate RetentionCandidate
	conversation := &candidate.Conversation
	var deleted sql.NullInt64
	err := retention.connection.QueryRowContext(ctx, `SELECT id,origin,name IS NOT NULL,deleted_at_ms,last_active_at_ms,EXISTS(SELECT 1
		FROM events
		WHERE conversation_id=? AND kind='user_message')
		FROM conversations
		WHERE id=?`, root, root).Scan(&conversation.ID, &conversation.Origin, &conversation.Named, &deleted, &conversation.LastActiveAt, &conversation.HasUserMessage)
	if errors.Is(err, sql.ErrNoRows) {
		return candidate, false, nil
	}
	if err != nil {
		return candidate, false, err
	}
	conversation.Deleted, conversation.DeletedAt = deleted.Valid, deleted.Int64
	if conversation.Origin == "fork" && !conversation.HasUserMessage {
		if conversation.HasUserMessage, err = visibleUserMessage(ctx, retention.connection, root); err != nil {
			return candidate, false, err
		}
	}
	if candidate.Group, err = nestedGroup(ctx, retention.connection, root); err != nil {
		return candidate, false, err
	}
	marks, arguments := placeholders(candidate.Group)
	twice := append(append([]any{}, arguments...), arguments...)
	// Protection is rechecked under the write lock; a snapshot is never authority to delete after another process acts.
	for _, protection := range []struct {
		query     string
		arguments []any
	}{
		{`SELECT count(*) FROM leases WHERE conversation_id IN (` + marks + `)`, arguments},
		{`SELECT count(*) FROM conversations WHERE origin='fork' AND parent_id IN (` + marks + `)`, arguments},
		{`SELECT count(*) FROM runs r LEFT JOIN runs root ON root.id=r.root_run_id WHERE r.conversation_id IN (` + marks + `) AND (r.finished_at_ms IS NULL OR (root.id IS NOT NULL AND root.finished_at_ms IS NULL))`, arguments},
		// Cross-conversation budget links may be removed only after completion and when their original ID remains in event metadata.
		{`SELECT count(*)
			FROM runs r
			WHERE r.root_run_id IN (SELECT id
			FROM runs
			WHERE conversation_id IN (` + marks + `)) AND r.conversation_id NOT IN (` + marks + `) AND (r.finished_at_ms IS NULL OR NOT EXISTS(SELECT 1
			FROM events e
			WHERE e.conversation_id=r.conversation_id AND e.run_id=r.id AND e.kind='run_started' AND e.kind IN ('run_started','user_message','run_finished') AND json_extract(e.payload_json,'$.root_run_id')=r.root_run_id))`, twice},
	} {
		var count int
		if err = retention.connection.QueryRowContext(ctx, protection.query, protection.arguments...).Scan(&count); err != nil {
			return candidate, false, err
		}
		if count != 0 {
			candidate.Protected = true
			return candidate, true, nil
		}
	}
	candidate.Attachments, err = queryAll(ctx, retention.connection, rankedAttachment+` WHERE a.conversation_id IN (`+marks+`)`, func(rows *sql.Rows) (RetentionAttachment, error) {
		return scanAttachment(rows)
	}, arguments...)
	return candidate, true, err
}

// visibleUserMessage reports whether id or the history it inherits through forks holds a user message. Inherited messages count toward retention even when the branch has no local events. It reads only the fork's chain of ancestors and leaves the decision to inheritUserMessages, so the recheck under the write lock and the snapshot plan follow one rule.
func visibleUserMessage(ctx context.Context, querier reader, id string) (bool, error) {
	var rows []conversationAncestry
	// A conversation seen before ends the walk; inheritUserMessages then reports the loop as a cycle.
	for seen := map[string]bool{}; !seen[id]; {
		seen[id] = true
		var row conversationAncestry
		var parent sql.NullString
		var forkEventID, firstUserMessageEventID sql.NullInt64
		if err := querier.QueryRowContext(ctx, `SELECT origin,parent_id,fork_event_id,(SELECT min(id) FROM events WHERE conversation_id=? AND kind='user_message') FROM conversations WHERE id=?`, id, id).Scan(&row.conversation.Origin, &parent, &forkEventID, &firstUserMessageEventID); err != nil {
			return false, err
		}
		row.conversation.ID, row.conversation.Parent, row.conversation.HasUserMessage = id, parent.String, firstUserMessageEventID.Valid
		row.forkEventID, row.firstUserMessageEventID = forkEventID.Int64, firstUserMessageEventID.Int64
		rows = append(rows, row)
		if row.conversation.Origin != "fork" || !parent.Valid {
			break
		}
		id = parent.String
	}
	conversations, err := inheritUserMessages(rows)
	if err != nil {
		return false, err
	}
	return conversations[0].HasUserMessage, nil
}

// nestedGroup returns root and the subagent conversations it started, deepest first, because a subagent conversation never outlives the conversation that started it.
func nestedGroup(ctx context.Context, querier reader, root string) ([]string, error) {
	return queryAll(ctx, querier, `WITH RECURSIVE tree(id,depth) AS (SELECT id,0 FROM conversations WHERE id=? UNION ALL SELECT c.id,t.depth+1 FROM conversations c JOIN tree t ON c.parent_id=t.id WHERE c.origin='subagent') SELECT id FROM tree ORDER BY depth DESC,id`, scanString, root)
}

// DeleteGroup removes a rechecked candidate's group.
func (retention retentionConnection) DeleteGroup(ctx context.Context, group []string) (int, error) {
	return deleteGroup(ctx, retention.connection, group)
}

// deleteGroup deletes every row of a root and its nested subagents in dependency order, and reports how many shell attachments the deletion cascaded to. The caller has rechecked that nothing outside the group still needs them. Cleanup and an immediate purge both remove conversations through it, so the two can never leave different rows behind.
func deleteGroup(ctx context.Context, connection *sql.Conn, group []string) (int, error) {
	marks, arguments := placeholders(group)
	twice := append(append([]any{}, arguments...), arguments...)
	var attachments int
	if err := connection.QueryRowContext(ctx, `SELECT count(*) FROM shell_attachments WHERE conversation_id IN (`+marks+`)`, arguments...).Scan(&attachments); err != nil {
		return 0, err
	}
	// A finished child in another conversation can outlive its root. Only the link to the purged root goes: the child keeps its role, its root's ID stays in its run_started payload, and its usage stays in the request journal.
	if _, err := connection.ExecContext(ctx, `UPDATE runs SET root_run_id=NULL WHERE root_run_id IN (SELECT id FROM runs WHERE conversation_id IN (`+marks+`)) AND conversation_id NOT IN (`+marks+`)`, twice...); err != nil {
		return 0, err
	}
	// The request journal outlives the conversations, so a week's or a month's use does not shrink when cleanup removes them. Only the links to the purged rows go; the time, provider, model, project and every counter stay.
	if _, err := connection.ExecContext(ctx, `UPDATE provider_requests SET conversation_id=NULL,run_id=NULL,epoch_id=NULL,event_id=NULL WHERE conversation_id IN (`+marks+`)`, arguments...); err != nil {
		return 0, err
	}
	// A restore of a surviving run must stay as careful after the purge as before it, so the overlap evidence moves to the survivors before the purged records go.
	if _, err := connection.ExecContext(ctx, `UPDATE file_changes AS s SET overlapped=1 WHERE s.overlapped=0 AND s.conversation_id NOT IN (`+marks+`) AND EXISTS (SELECT 1 FROM file_changes p WHERE p.conversation_id IN (`+marks+`) AND `+overlapSpan+`)`, twice...); err != nil {
		return 0, err
	}
	for _, id := range group {
		for _, statement := range []string{
			`DELETE FROM request_segments WHERE epoch_id IN (SELECT id FROM projection_epochs WHERE conversation_id=?)`,
			`DELETE FROM projection_epochs WHERE conversation_id=?`,
			// A restore links to the user message that told the model about it, so it goes before the events.
			`DELETE FROM file_restores WHERE conversation_id=?`,
			`DELETE FROM tool_processes WHERE conversation_id=?`,
			`DELETE FROM events WHERE conversation_id=? AND kind IN ('tool_started','tool_result')`,
			`DELETE FROM tool_calls WHERE conversation_id=?`,
			`DELETE FROM events WHERE conversation_id=?`,
			`DELETE FROM leases WHERE conversation_id=?`,
			`DELETE FROM file_changes WHERE conversation_id=?`,
			`DELETE FROM conversation_media WHERE conversation_id=?`,
			`DELETE FROM runs WHERE conversation_id=?`,
			`DELETE FROM conversations WHERE id=?`,
		} {
			if _, err := connection.ExecContext(ctx, statement, id); err != nil {
				return 0, err
			}
		}
		// A queued refresh holds the text of instruction files that no prompt has used yet.
		if _, err := connection.ExecContext(ctx, `DELETE FROM meta WHERE key=?`, instructionsRefreshKey(id)); err != nil {
			return 0, err
		}
	}
	// A file stays while any remaining conversation refers to it; secure_delete zeroes the freed pages of the others.
	if _, err := connection.ExecContext(ctx, `DELETE FROM media WHERE NOT EXISTS (SELECT 1 FROM conversation_media WHERE conversation_media.hash=media.hash)`); err != nil {
		return 0, err
	}
	return attachments, markRemovedText(ctx, connection)
}
