package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// FastAttachedLabel opens uio.db read-only with minimal setup and executes one indexed query to return the attached conversation's name or short ID, or "" when unattached or missing. It never creates storage or triggers recovery.
func FastAttachedLabel(dataDirectory, shellKey string) string {
	if dataDirectory == "" || shellKey == "" {
		return ""
	}
	databasePath := filepath.Join(dataDirectory, "uio.db")
	if _, err := os.Stat(databasePath); err != nil {
		return ""
	}
	location := url.URL{Scheme: "file", Path: databasePath}
	database, err := sql.Open("sqlite3", location.String()+"?mode=ro&_busy_timeout=200&_query_only=on")
	if err != nil {
		return ""
	}
	defer func() { _ = database.Close() }()
	var id, name string
	err = database.QueryRow(`SELECT c.id, coalesce(c.name, '')
		FROM shell_attachments a
		JOIN conversations c ON c.id = a.conversation_id
		WHERE a.shell_key = ?
		  AND a.id = (SELECT max(id) FROM shell_attachments WHERE shell_key = ?)
		  AND c.deleted_at_ms IS NULL`, shellKey, shellKey).Scan(&id, &name)
	if err != nil {
		return ""
	}
	if name != "" {
		return name
	}
	return id[:min(len(id), ShortIDLength)]
}

// promptCachePath returns the per-shell-PID prompt cache file path under dataDirectory/prompts.
func promptCachePath(dataDirectory string, pid int) string {
	return filepath.Join(dataDirectory, "prompts", "pid-"+strconv.Itoa(pid)+".txt")
}

// WritePromptCacheFile atomically writes label to the shell PID's prompt cache file, or removes the file when label is empty. It never creates the prompts directory when removing a missing file.
func WritePromptCacheFile(dataDirectory string, pid int, label string) {
	if dataDirectory == "" || pid <= 0 {
		return
	}
	target := promptCachePath(dataDirectory, pid)
	if label == "" {
		_ = os.Remove(target)
		return
	}
	folder := filepath.Dir(target)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return
	}
	tempFile, err := os.CreateTemp(folder, ".pid-*")
	if err != nil {
		return
	}
	tempPath := tempFile.Name()
	_, writeErr := tempFile.WriteString(label + "\n")
	closeErr := tempFile.Close()
	if writeErr != nil || closeErr != nil || os.Chmod(tempPath, 0o600) != nil || os.Rename(tempPath, target) != nil {
		_ = os.Remove(tempPath)
	}
}

// SyncPromptCache refreshes the pure-shell prompt cache file for route's shell PID from the open store. When refreshAll is true (after name, delete, restore or cleanup), it also updates cache files for other attached shells and removes stale files for detached PIDs.
func (store *Store) SyncPromptCache(ctx context.Context, dataDirectory string, route procinfo.Route, refreshAll bool) {
	if store == nil || store.DB == nil || dataDirectory == "" {
		return
	}
	if route.Owner != nil && route.Owner.PID > 0 && route.Key != "" {
		label := store.attachedLabel(ctx, route.Key)
		WritePromptCacheFile(dataDirectory, route.Owner.PID, label)
	}
	if !refreshAll {
		return
	}
	rows, err := store.DB.QueryContext(ctx, `SELECT a.shell_pid, c.id, coalesce(c.name, ''), c.deleted_at_ms IS NULL
		FROM shell_attachments a
		JOIN conversations c ON c.id = a.conversation_id
		WHERE a.shell_pid > 0
		  AND a.id = (SELECT max(b.id) FROM shell_attachments b WHERE b.shell_key = a.shell_key)`)
	if err != nil {
		return
	}
	active := map[int]string{}
	for rows.Next() {
		var pid int
		var id, name string
		var live bool
		if rows.Scan(&pid, &id, &name, &live) != nil {
			continue
		}
		if !live {
			continue
		}
		label := name
		if label == "" {
			label = id[:min(len(id), ShortIDLength)]
		}
		active[pid] = label
	}
	_ = rows.Close()
	for pid, label := range active {
		WritePromptCacheFile(dataDirectory, pid, label)
	}
	entries, err := os.ReadDir(filepath.Join(dataDirectory, "prompts"))
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "pid-") || !strings.HasSuffix(name, ".txt") {
			continue
		}
		rawPID := strings.TrimSuffix(strings.TrimPrefix(name, "pid-"), ".txt")
		pid, parseErr := strconv.Atoi(rawPID)
		if parseErr != nil {
			continue
		}
		if _, ok := active[pid]; !ok {
			_ = os.Remove(filepath.Join(dataDirectory, "prompts", name))
		}
	}
}

// attachedLabel returns the attached conversation's name or short ID for shellKey using the open store connection, or "" when unattached.
func (store *Store) attachedLabel(ctx context.Context, shellKey string) string {
	var id, name string
	err := store.DB.QueryRowContext(ctx, `SELECT c.id, coalesce(c.name, '')
		FROM shell_attachments a
		JOIN conversations c ON c.id = a.conversation_id
		WHERE a.shell_key = ?
		  AND a.id = (SELECT max(id) FROM shell_attachments WHERE shell_key = ?)
		  AND c.deleted_at_ms IS NULL`, shellKey, shellKey).Scan(&id, &name)
	if err != nil {
		return ""
	}
	if name != "" {
		return name
	}
	return id[:min(len(id), ShortIDLength)]
}

// RecentRunIDs opens uio.db read-only and returns up to limit recent run IDs, newest first, for offline shell completion.
func RecentRunIDs(dataDirectory string, limit int) []string {
	if dataDirectory == "" || limit <= 0 {
		return nil
	}
	databasePath := filepath.Join(dataDirectory, "uio.db")
	if _, err := os.Stat(databasePath); err != nil {
		return nil
	}
	location := url.URL{Scheme: "file", Path: databasePath}
	database, err := sql.Open("sqlite3", location.String()+"?mode=ro&_busy_timeout=200&_query_only=on")
	if err != nil {
		return nil
	}
	defer func() { _ = database.Close() }()
	rows, err := database.Query(`SELECT id FROM runs ORDER BY rowid DESC LIMIT ?`, limit)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// Attached returns the ID of the conversation this shell is attached to, or "" when there is none. Unlike Select it never creates or attaches a conversation, so listing stays read-only.
func (store *Store) Attached(ctx context.Context, shellKey string) (string, error) {
	if shellKey == "" {
		return "", nil
	}
	var id string
	err := store.DB.QueryRowContext(ctx, `SELECT c.id FROM shell_attachments a JOIN conversations c ON c.id=a.conversation_id WHERE a.shell_key=? AND a.id=(SELECT max(id) FROM shell_attachments WHERE shell_key=?) AND c.deleted_at_ms IS NULL`, shellKey, shellKey).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// FirstPrompts maps each conversation to the instruction of its first message, which is usually the most recognisable description of what the conversation was about.
func (store *Store) FirstPrompts(ctx context.Context) (map[string]string, error) {
	// first is one conversation id with the text of its first message.
	type first struct{ id, prompt string }
	rows, err := queryAll(ctx, store.DB, `SELECT conversation_id,coalesce(json_extract(payload_json,'$.instruction'),'') FROM events WHERE id IN (SELECT min(id) FROM events WHERE kind='user_message' GROUP BY conversation_id)`, func(rows *sql.Rows) (first, error) {
		var row first
		err := rows.Scan(&row.id, &row.prompt)
		return row, err
	})
	prompts := make(map[string]string, len(rows))
	for _, row := range rows {
		prompts[row.id] = row.prompt
	}
	return prompts, err
}

// ErrNotFound reports a lookup that matched no row. Callers match it instead of the database driver's own sentinel, which stays an implementation detail of the store.
var ErrNotFound = errors.New("not found")

// NotFoundError reports a reference that matches no conversation. It matches ErrNotFound, and the store's own code can still branch on sql.ErrNoRows, but its message tells the user what was looked up and where to find valid references.
type NotFoundError struct {
	Ref     string
	Deleted bool
}

// Error tells the user what was looked up and where to find valid references.
func (notFoundError *NotFoundError) Error() string {
	if notFoundError.Deleted {
		return fmt.Sprintf("no deleted conversation matches %q; it may already have been purged by cleanup", notFoundError.Ref)
	}
	return fmt.Sprintf("no conversation matches %q; run \"uio list\" to see them", notFoundError.Ref)
}

// Is lets errors.Is match both the public sentinel and the driver sentinel.
func (notFoundError *NotFoundError) Is(target error) bool {
	return target == ErrNotFound || target == sql.ErrNoRows
}

// missingRow keeps the driver's message for a missing row while matching ErrNotFound.
type missingRow struct{ error }

// Is matches the public sentinel in addition to the wrapped driver error.
func (missing missingRow) Is(target error) bool { return target == ErrNotFound }

// Unwrap keeps the driver error reachable, so code inside the store can still match sql.ErrNoRows.
func (missing missingRow) Unwrap() error { return missing.error }

// public translates a missing row into ErrNotFound where an error leaves the store.
func public(err error) error {
	if errors.Is(err, sql.ErrNoRows) && !errors.Is(err, ErrNotFound) {
		return missingRow{err}
	}
	return err
}

// notFound replaces a bare missing-row error with one that names the reference.
func notFound(err error, reference string, deleted bool) error {
	if errors.Is(err, sql.ErrNoRows) {
		return &NotFoundError{Ref: reference, Deleted: deleted}
	}
	return err
}
