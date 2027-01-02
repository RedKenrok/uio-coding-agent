package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// Conversation is the listing view of one conversation. WorkDir is the directory it was started in and LastActive is the Unix time in milliseconds of its latest activity.
type Conversation struct {
	ID         string `json:"id"`
	Name       string `json:"name,omitempty"`
	WorkDir    string `json:"work_dir,omitempty"`
	Origin     string `json:"origin"`
	LastActive int64  `json:"last_active_at_ms"`
	ParentID   string `json:"parent_id,omitempty"`
}

// Selection says which conversation a command wants: a reference (ID, ID prefix or name), a name that may be created on demand, or a new conversation. With none set, the shell's current conversation is used.
type Selection struct {
	Ref  string
	Name string
	New  bool
}

// ShortIDLength is the fewest characters of an ID that are printed or accepted as a prefix. IDs are random, so six characters (about a billion values) already tell apart the conversations of any real data directory, and a shorter typed word is never mistaken for an ID.
const ShortIDLength = 6

// idEncoding is Crockford's base32 in lower case: digits and letters without i, l, o and u, which are easy to misread or mistype.
var idEncoding = base32.NewEncoding("0123456789abcdefghjkmnpqrstvwxyz").WithPadding(base32.NoPadding)

// newID returns 26 random characters (128 bits). Random leading characters keep IDs unique when databases from several machines are combined and make short prefixes distinct from the first character, so order always comes from the time columns, never from the ID.
func newID() (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return idEncoding.EncodeToString(random[:]), nil
}

// now is the store's clock in Unix milliseconds. It is a variable so tests can move time forward, for example past a prompt cache lifetime, without waiting.
var now = func() int64 { return time.Now().UnixMilli() }

// scanConversation reads the columns of conversationColumns from a row.
func scanConversation(row interface{ Scan(...any) error }) (Conversation, error) {
	var conversation Conversation
	err := row.Scan(&conversation.ID, &conversation.Name, &conversation.WorkDir, &conversation.Origin, &conversation.LastActive, &conversation.ParentID)
	return conversation, err
}

// conversationColumns lists the columns scanConversation reads, in order.
const conversationColumns = `id,coalesce(name,''),coalesce(work_dir,''),origin,last_active_at_ms,coalesce(parent_id,'')`

// resolve finds a live conversation by exact ID, unique ID prefix, top-level name, qualified subagent name (PARENT/NAME) or unique bare subagent name, in that order. An ambiguous prefix or ambiguous bare subagent name is an error instead of a guess.
func resolve(ctx context.Context, connection *sql.Conn, reference string) (Conversation, error) {
	conversation, err := scanConversation(connection.QueryRowContext(ctx, `SELECT `+conversationColumns+` FROM conversations WHERE id=? AND deleted_at_ms IS NULL`, reference))
	if err == nil {
		return conversation, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return conversation, err
	}
	matches, err := byPrefix(ctx, connection, reference)
	if err != nil {
		return conversation, err
	}
	if len(matches) > 1 {
		return conversation, fmt.Errorf("ambiguous conversation prefix %s", reference)
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	conversation, err = scanConversation(connection.QueryRowContext(ctx, `SELECT `+conversationColumns+` FROM conversations WHERE name=? AND name_scope='' AND deleted_at_ms IS NULL`, reference))
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return conversation, err
	}
	if parentRef, childName, qualified := strings.Cut(reference, "/"); qualified && parentRef != "" && childName != "" {
		parent, parentErr := resolve(ctx, connection, parentRef)
		if parentErr != nil {
			if errors.Is(parentErr, ErrNotFound) {
				return Conversation{}, notFound(sql.ErrNoRows, reference, false)
			}
			return Conversation{}, parentErr
		}
		conversation, err = scanConversation(connection.QueryRowContext(ctx, `SELECT `+conversationColumns+` FROM conversations WHERE name=? AND name_scope=? AND origin='subagent' AND deleted_at_ms IS NULL`, childName, parent.ID))
		return conversation, notFound(err, reference, false)
	}
	children, err := queryAll(ctx, connection, `SELECT `+conversationColumns+` FROM conversations WHERE name=? AND origin='subagent' AND deleted_at_ms IS NULL ORDER BY last_active_at_ms DESC,id DESC LIMIT 2`, func(rows *sql.Rows) (Conversation, error) {
		return scanConversation(rows)
	}, reference)
	if err != nil {
		return Conversation{}, err
	}
	if len(children) > 1 {
		return Conversation{}, fmt.Errorf("ambiguous subagent name %q; use PARENT/%s or the conversation ID from uio list", reference, reference)
	}
	if len(children) == 1 {
		return children[0], nil
	}
	return Conversation{}, notFound(sql.ErrNoRows, reference, false)
}

// validateName rejects names that are empty, padded, contain control characters, or could be mistaken for a conversation ID or ID prefix, because references try the ID first. A name shorter than ShortIDLength is never read as a prefix.
func validateName(ctx context.Context, connection *sql.Conn, name string) error {
	if name == "" || strings.TrimSpace(name) != name || strings.ContainsAny(name, "\x00\n\r\t") {
		return errors.New("invalid conversation name")
	}
	var matching int
	err := connection.QueryRowContext(ctx, `SELECT count(*) FROM conversations WHERE id=? OR (length(?)>=? AND substr(id,1,length(?))=? AND deleted_at_ms IS NULL)`, name, name, ShortIDLength, name, name).Scan(&matching)
	if err != nil {
		return err
	}
	if matching > 0 {
		return errors.New("name collides with a conversation ID")
	}
	return nil
}

// create inserts an empty conversation, optionally named.
func create(ctx context.Context, connection *sql.Conn, origin, name string) (Conversation, error) {
	if name != "" {
		if err := validateName(ctx, connection, name); err != nil {
			return Conversation{}, err
		}
	}
	id, err := newID()
	if err != nil {
		return Conversation{}, err
	}
	var nameValue any
	if name != "" {
		nameValue = name
	}
	timestamp := now()
	_, err = connection.ExecContext(ctx, `INSERT INTO conversations(id,name,origin,created_at_ms,last_active_at_ms) VALUES (?,?,?,?,?)`, id, nameValue, origin, timestamp, timestamp)
	return Conversation{ID: id, Name: name, Origin: origin, LastActive: timestamp}, err
}

// attach records that the shell now works in the conversation. Attachments are appended, so the newest row is the current conversation and the one before it is where "continue -" returns to.
func attach(ctx context.Context, connection *sql.Conn, route procinfo.Route, id string) error {
	if route.Key == "" {
		return errors.New("no shell identity; use -c to select a conversation")
	}
	var bootID, pid, startTime any
	if route.Owner != nil {
		bootID = route.Owner.Boot
		pid = route.Owner.PID
		startTime = route.Owner.Start
	}
	_, err := connection.ExecContext(ctx, `INSERT INTO shell_attachments(shell_key,conversation_id,owner_boot_id,shell_pid,shell_start_us,attached_at_ms) VALUES (?,?,?,?,?,?)`, route.Key, id, bootID, pid, startTime, now())
	return err
}

// current returns the conversation the shell attached to most recently, as long as it has not been deleted.
func current(ctx context.Context, connection *sql.Conn, shellKey string) (Conversation, error) {
	return scanConversation(connection.QueryRowContext(ctx, `SELECT c.id,coalesce(c.name,''),coalesce(c.work_dir,''),c.origin,c.last_active_at_ms,coalesce(c.parent_id,'')
		FROM shell_attachments a
		JOIN conversations c ON c.id=a.conversation_id
		WHERE a.shell_key=? AND a.id=(SELECT max(id)
		FROM shell_attachments
		WHERE shell_key=?) AND c.deleted_at_ms IS NULL`, shellKey, shellKey))
}

// Select resolves the selection to a conversation. When makeMissing is set, a missing name or a shell without a conversation gets a new one, and a new shell conversation is attached to the shell.
func (store *Store) Select(ctx context.Context, route procinfo.Route, selection Selection, makeMissing bool) (conversation Conversation, err error) {
	err = store.transaction(ctx, func(connection *sql.Conn) error {
		var operationErr error
		if selection.Ref != "" {
			conversation, operationErr = resolve(ctx, connection, selection.Ref)
			return operationErr
		}
		if selection.Name != "" {
			conversation, operationErr = scanConversation(connection.QueryRowContext(ctx, `SELECT `+conversationColumns+` FROM conversations WHERE name=? AND name_scope='' AND deleted_at_ms IS NULL`, selection.Name))
			if errors.Is(operationErr, sql.ErrNoRows) && makeMissing {
				conversation, operationErr = create(ctx, connection, "new", selection.Name)
			}
			return operationErr
		}
		if selection.New {
			conversation, operationErr = create(ctx, connection, "new", "")
			return operationErr
		}
		conversation, operationErr = current(ctx, connection, route.Key)
		if errors.Is(operationErr, sql.ErrNoRows) && makeMissing {
			origin := "shell"
			if route.Key == "" {
				origin = "new"
			}
			conversation, operationErr = create(ctx, connection, origin, "")
			if operationErr == nil && route.Key != "" {
				operationErr = attach(ctx, connection, route, conversation.ID)
			}
		}
		return operationErr
	})
	return
}

// Clear starts a new conversation and attaches the shell to it, which leaves the previous one reachable through "continue -".
func (store *Store) Clear(ctx context.Context, route procinfo.Route) (conversation Conversation, err error) {
	err = store.transaction(ctx, func(connection *sql.Conn) error {
		var operationErr error
		conversation, operationErr = create(ctx, connection, "shell", "")
		if operationErr != nil {
			return operationErr
		}
		return attach(ctx, connection, route, conversation.ID)
	})
	return
}

// attachOther attaches the shell to a conversation unless it is the shell's current one. A second row for the same conversation would make "continue -" return to it instead of to the one before.
func attachOther(ctx context.Context, connection *sql.Conn, route procinfo.Route, id string) error {
	attached, err := current(ctx, connection, route.Key)
	if err == nil && attached.ID == id {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return attach(ctx, connection, route, id)
}

// Continue attaches the shell to an existing conversation. The reference "-" means the conversation the shell was attached to before the current one.
func (store *Store) Continue(ctx context.Context, route procinfo.Route, reference string) (conversation Conversation, err error) {
	err = store.transaction(ctx, func(connection *sql.Conn) error {
		var operationErr error
		if reference == "-" {
			conversation, operationErr = scanConversation(connection.QueryRowContext(ctx, `SELECT c.id,coalesce(c.name,''),coalesce(c.work_dir,''),c.origin,c.last_active_at_ms,coalesce(c.parent_id,'')
				FROM conversations c
				WHERE c.id=(SELECT conversation_id
				FROM shell_attachments
				WHERE shell_key=?
				ORDER BY id DESC LIMIT 1 OFFSET 1) AND c.deleted_at_ms IS NULL`, route.Key))
		} else {
			conversation, operationErr = resolve(ctx, connection, reference)
		}
		if operationErr != nil {
			return operationErr
		}
		return attachOther(ctx, connection, route, conversation.ID)
	})
	return
}

// ContinueMatching attaches the shell to the most recently active live top-level conversation whose working directory satisfies match.
func (store *Store) ContinueMatching(ctx context.Context, route procinfo.Route, match func(workDir string) bool) (conversation Conversation, err error) {
	err = store.transaction(ctx, func(connection *sql.Conn) error {
		candidates, queryErr := queryAll(ctx, connection, `SELECT `+conversationColumns+` FROM conversations WHERE deleted_at_ms IS NULL AND origin<>'subagent' ORDER BY last_active_at_ms DESC, id DESC`, func(rows *sql.Rows) (Conversation, error) {
			return scanConversation(rows)
		})
		if queryErr != nil {
			return queryErr
		}
		for _, candidate := range candidates {
			if match(candidate.WorkDir) {
				conversation = candidate
				return attachOther(ctx, connection, route, conversation.ID)
			}
		}
		return ErrNotFound
	})
	return
}

// Name gives a conversation a name. A conversation held by a running process cannot be renamed, so a rename never races with a run that holds the lease. The lease of a stopped process does not matter: a rename leaves the history alone, so the unfinished run can be recovered later.
func (store *Store) Name(ctx context.Context, id, name string) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := validateName(ctx, connection, name); err != nil {
			return err
		}
		var owner procinfo.Identity
		err := connection.QueryRowContext(ctx, `SELECT owner_boot_id,owner_pid,owner_start_us FROM leases WHERE conversation_id=?`, id).Scan(&owner.Boot, &owner.PID, &owner.Start)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			// An owner that cannot be checked counts as running.
			if alive, aliveErr := store.alive(owner); aliveErr != nil || alive {
				return &BusyError{PID: owner.PID}
			}
		}
		_, err = connection.ExecContext(ctx, `UPDATE conversations SET name=? WHERE id=? AND deleted_at_ms IS NULL`, name, id)
		return err
	})
}

// List returns every live conversation, newest activity first.
func (store *Store) List(ctx context.Context) ([]Conversation, error) {
	conversations, err := queryAll(ctx, store.DB, `SELECT `+conversationColumns+` FROM conversations WHERE deleted_at_ms IS NULL ORDER BY last_active_at_ms DESC,id DESC`, func(rows *sql.Rows) (Conversation, error) {
		var conversation Conversation
		err := rows.Scan(&conversation.ID, &conversation.Name, &conversation.WorkDir, &conversation.Origin, &conversation.LastActive, &conversation.ParentID)
		return conversation, err
	})
	if conversations == nil && err == nil {
		// Listing reports an empty array, not null, when no conversation exists.
		conversations = []Conversation{}
	}
	return conversations, err
}

// WorkDirectories returns the distinct working directories of every stored conversation, deleted ones included because they can still be restored, so cleanup keeps the sandbox data that belongs to them.
func (store *Store) WorkDirectories(ctx context.Context) ([]string, error) {
	return queryAll(ctx, store.DB, `SELECT DISTINCT work_dir FROM conversations WHERE work_dir IS NOT NULL AND work_dir<>''`, func(rows *sql.Rows) (string, error) {
		var directory string
		err := rows.Scan(&directory)
		return directory, err
	})
}

// ActiveWorkDirectories returns the distinct working directories in which a conversation had a turn since the given time, or has an unfinished run.
func (store *Store) ActiveWorkDirectories(ctx context.Context, sinceMS int64) ([]string, error) {
	return queryAll(ctx, store.DB, `SELECT DISTINCT work_dir FROM conversations WHERE work_dir IS NOT NULL AND work_dir<>'' AND (last_active_at_ms>=? OR id IN (SELECT conversation_id FROM leases))`, func(rows *sql.Rows) (string, error) {
		var directory string
		err := rows.Scan(&directory)
		return directory, err
	}, sinceMS)
}

// byPrefix returns the live conversations whose ID starts with reference. A reference shorter than ShortIDLength matches nothing, so a short name never resolves to an unrelated conversation by chance.
func byPrefix(ctx context.Context, querier reader, reference string) ([]Conversation, error) {
	if len(reference) < ShortIDLength {
		return nil, nil
	}
	return queryAll(ctx, querier, `SELECT `+conversationColumns+` FROM conversations WHERE substr(id,1,length(?))=? AND deleted_at_ms IS NULL`, func(rows *sql.Rows) (Conversation, error) {
		return scanConversation(rows)
	}, reference, reference)
}
