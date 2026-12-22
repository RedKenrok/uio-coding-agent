package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash/bashcall"
)

// SearchMatch is the earliest message of one conversation that a search matched. Start and End are the byte range of the match in Text.
type SearchMatch struct {
	Conversation Conversation
	// Event is the local number of the matched event, which orders matches; Key is its public ID.
	Event int64
	Key   string
	Kind  core.EventKind
	// Command is set when Text is a command of the assistant turn rather than its text.
	Command bool
	// NameMatch is set when the conversation's name matched rather than a stored message event.
	NameMatch  bool
	Text       string
	Start, End int
	// Forks are the live forks that inherit the matched message. Their own history does not hold it, so they get no row of their own for it.
	Forks []Conversation
}

// searchedConversation is one conversation as Search needs it: whether it is live, and for a fork the parent and the parent event its history inherits through.
type searchedConversation struct {
	Conversation
	live     bool
	fork     bool
	boundary sql.NullInt64
}

// Search finds, in every live conversation, the earliest user message or assistant text for which find reports a match, and returns them most recently active first. find returns the byte range of the match in the text it is given. With commands set it searches the Bash commands of the assistant turns instead.
//
// By default only what the user typed and what the model wrote is read, because commands would crowd out those matches with common words. Command output and apply_patch edits are never read: they are large, and they hold file contents, which is where secrets from files end up. A match is reported for the conversation that stores the message; a fork that inherits the message is named in its Forks instead, so one message never shows up as several rows. Reading does not change the conversations, so searching does not keep them from retention.
func (store *Store) Search(ctx context.Context, find func(text string) (start, end int, found bool), commands bool) ([]SearchMatch, error) {
	connection, err := store.DB.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = connection.Close() }()
	var matches []SearchMatch
	err = readConnection(ctx, connection, func(connection *sql.Conn) error {
		conversations, err := queryAll(ctx, connection, `SELECT `+conversationColumns+`,deleted_at_ms IS NULL,origin='fork',fork_event_id FROM conversations`, func(rows *sql.Rows) (searchedConversation, error) {
			var conversation searchedConversation
			err := rows.Scan(&conversation.ID, &conversation.Name, &conversation.WorkDir, &conversation.Origin, &conversation.LastActive, &conversation.ParentID, &conversation.live, &conversation.fork, &conversation.boundary)
			return conversation, err
		})
		if err != nil {
			return err
		}
		byID := make(map[string]searchedConversation, len(conversations))
		for _, conversation := range conversations {
			byID[conversation.ID] = conversation
		}
		first, err := firstMatches(ctx, connection, byID, find, commands)
		if err != nil {
			return err
		}
		forks := map[string][]searchedConversation{}
		for _, conversation := range conversations {
			if conversation.fork {
				forks[conversation.ParentID] = append(forks[conversation.ParentID], conversation)
			}
		}
		for _, match := range first {
			match.Forks = sharingForks(forks, match.Conversation.ID, match.Event)
			matches = append(matches, match)
		}
		// Conversations whose name matches the query are included too when no message matched.
		if !commands {
			for _, conversation := range conversations {
				if !conversation.live || conversation.Name == "" {
					continue
				}
				if _, alreadyMatched := first[conversation.ID]; alreadyMatched {
					continue
				}
				if start, end, ok := find(conversation.Name); ok {
					matches = append(matches, SearchMatch{
						Conversation: conversation.Conversation,
						NameMatch:    true,
						Text:         conversation.Name,
						Start:        start,
						End:          end,
					})
				}
			}
		}
		return nil
	})
	slices.SortFunc(matches, func(left, right SearchMatch) int {
		return cmp.Or(cmp.Compare(right.Conversation.LastActive, left.Conversation.LastActive), cmp.Compare(right.Conversation.ID, left.Conversation.ID))
	})
	return matches, err
}

// ancestrySegment is one conversation slice along a fork chain in chronological order, up to and including event ID UpTo.
type ancestrySegment struct {
	Conversation string
	UpTo         int64
}

// forkSegments returns the fork chain ending at id in chronological order, matching historyThrough's fork boundary semantics.
func forkSegments(ctx context.Context, querier reader, id string, through int64, seen map[string]bool) ([]ancestrySegment, error) {
	if seen[id] {
		return nil, errors.New("conversation ancestry cycle")
	}
	seen[id] = true
	defer delete(seen, id)
	var origin string
	var parent sql.NullString
	var boundary sql.NullInt64
	if err := querier.QueryRowContext(ctx, `SELECT origin,parent_id,fork_event_id FROM conversations WHERE id=?`, id).Scan(&origin, &parent, &boundary); err != nil {
		return nil, err
	}
	var chain []ancestrySegment
	if origin == "fork" && parent.Valid {
		inherited, err := forkSegments(ctx, querier, parent.String, boundary.Int64, seen)
		if err != nil {
			return nil, err
		}
		chain = append(chain, inherited...)
	}
	return append(chain, ancestrySegment{Conversation: id, UpTo: through}), nil
}

// SearchConversation returns every matching message (or Bash command when commands is true) inside one conversation, including inherited fork history, in chronological event order.
func (store *Store) SearchConversation(ctx context.Context, conversation Conversation, find func(text string) (start, end int, found bool), commands bool) ([]SearchMatch, error) {
	connection, err := store.DB.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = connection.Close() }()
	var matches []SearchMatch
	err = readConnection(ctx, connection, func(connection *sql.Conn) error {
		chain, err := forkSegments(ctx, connection, conversation.ID, math.MaxInt64, map[string]bool{})
		if err != nil {
			return err
		}
		for _, segment := range chain {
			query := `SELECT id,key,kind,CASE kind WHEN 'user_message' THEN json_extract(payload_json,'$.instruction') ELSE json_extract(payload_json,'$.text') END FROM events WHERE conversation_id=? AND id<=? AND kind IN ('user_message','assistant_turn') ORDER BY id`
			if commands {
				query = `SELECT id,key,kind,json_extract(payload_json,'$.calls') FROM events WHERE conversation_id=? AND id<=? AND kind='assistant_turn' ORDER BY id`
			}
			rows, queryErr := connection.QueryContext(ctx, query, segment.Conversation, segment.UpTo)
			if queryErr != nil {
				return queryErr
			}
			for rows.Next() {
				var match SearchMatch
				var text sql.NullString
				if scanErr := rows.Scan(&match.Event, &match.Key, &match.Kind, &text); scanErr != nil {
					_ = rows.Close()
					return scanErr
				}
				if !text.Valid || text.String == "" {
					continue
				}
				texts := []string{text.String}
				if commands {
					if texts, err = callCommands(text.String); err != nil {
						_ = rows.Close()
						return err
					}
				}
				for _, candidate := range texts {
					if start, end, ok := find(candidate); ok {
						match.Conversation = conversation
						match.Command = commands
						match.Text = candidate
						match.Start = start
						match.End = end
						matches = append(matches, match)
						break
					}
				}
			}
			if closeErr := rows.Close(); closeErr != nil {
				return closeErr
			}
			if rowsErr := rows.Err(); rowsErr != nil {
				return rowsErr
			}
		}
		return nil
	})
	return matches, err
}

// firstMatches scans the user messages and assistant texts, or with commands set the commands of the assistant turns, of the live conversations in byID and keeps, per conversation, the match with the lowest event ID.
func firstMatches(ctx context.Context, connection *sql.Conn, byID map[string]searchedConversation, find func(string) (int, int, bool), commands bool) (map[string]SearchMatch, error) {
	// json_extract reads only the text or calls field, so the large replay part of an assistant turn never reaches Go. The kind filter needs no index: kind is near the start of each row, so SQLite skips the large tool results without reading their overflow pages.
	query := `SELECT id,key,conversation_id,kind,CASE kind WHEN 'user_message' THEN json_extract(payload_json,'$.instruction') ELSE json_extract(payload_json,'$.text') END FROM events WHERE kind IN ('user_message','assistant_turn')`
	if commands {
		query = `SELECT id,key,conversation_id,kind,json_extract(payload_json,'$.calls') FROM events WHERE kind='assistant_turn'`
	}
	rows, err := connection.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	// The result is determined by the rows read; closing the handle is cleanup only.
	defer func() { _ = rows.Close() }()
	first := map[string]SearchMatch{}
	for rows.Next() {
		var match SearchMatch
		var text sql.NullString
		if err := rows.Scan(&match.Event, &match.Key, &match.Conversation.ID, &match.Kind, &text); err != nil {
			return nil, err
		}
		conversation, known := byID[match.Conversation.ID]
		if !known || !conversation.live || !text.Valid || text.String == "" {
			continue
		}
		if earlier, matched := first[conversation.ID]; matched && earlier.Event < match.Event {
			continue
		}
		texts := []string{text.String}
		if commands {
			if texts, err = callCommands(text.String); err != nil {
				return nil, err
			}
		}
		for _, candidate := range texts {
			start, end, found := find(candidate)
			if !found {
				continue
			}
			match.Conversation, match.Command, match.Text, match.Start, match.End = conversation.Conversation, commands, candidate, start, end
			first[conversation.ID] = match
			break
		}
	}
	return first, rows.Err()
}

// callCommands returns the Bash commands of an assistant turn's calls, given as JSON. An apply_patch call is left out, because its command is the patch with the file contents it writes.
func callCommands(calls string) ([]string, error) {
	var decoded []core.Call
	if err := json.Unmarshal([]byte(calls), &decoded); err != nil {
		return nil, err
	}
	var commands []string
	for _, call := range decoded {
		if _, patch := bashcall.Patch(call); !patch {
			commands = append(commands, bashcall.Commands(call)...)
		}
	}
	return commands, nil
}

// sharingForks lists the live forks whose history includes event of holder. A fork inherits its parent's events up to its boundary, and a NULL boundary inherits none of the parent's own events. A fork of such a fork inherits everything its parent inherited, whatever its own boundary, so the whole subtree below a sharing fork shares the event too. A deleted fork is walked through but not listed.
func sharingForks(forks map[string][]searchedConversation, holder string, event int64) []Conversation {
	var sharing []Conversation
	var descend func(string)
	descend = func(parent string) {
		for _, fork := range forks[parent] {
			if fork.live {
				sharing = append(sharing, fork.Conversation)
			}
			descend(fork.ID)
		}
	}
	for _, fork := range forks[holder] {
		if !fork.boundary.Valid || fork.boundary.Int64 < event {
			continue
		}
		if fork.live {
			sharing = append(sharing, fork.Conversation)
		}
		descend(fork.ID)
	}
	return sharing
}
