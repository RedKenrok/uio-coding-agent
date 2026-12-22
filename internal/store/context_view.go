package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// ContextSegment is one stored request segment with what a context report needs to place it in the breakdown.
type ContextSegment struct {
	core.Segment
	// Kind is the event the segment was rendered from, or empty for the frozen prompt.
	Kind core.EventKind
	// Shared is the length in bytes of the project context that opens a first user message.
	Shared int
	// Instruction and Attachments come from a user message; Attachments keep their text but never media bytes. Inventory comes from a context_compacted event.
	Instruction string
	Attachments []Attachment
	Inventory   []CompactedAttachment
}

// ContextView is the committed model input of a conversation: the segments the next request starts with and what they were measured against. It is read in one transaction, so a run that commits meanwhile cannot mix two states.
type ContextView struct {
	// Epoch is the latest projection epoch, or zero when the conversation has none yet.
	Epoch int64
	// Model is the conversation's current model as provider/model, or empty before its first run.
	Model    string
	Segments []ContextSegment
	// Base is what the last completed request of the epoch reported.
	Base core.ContextBase
	// Settings are the turn settings recorded with the latest user message.
	Settings ContextSettings
	// Boundary is the key of the newest event the segments hold, and Run is the run of that event.
	Boundary, Run string
	// Active is set while a run of the conversation holds its lease, so the view can be older than what that run is doing.
	Active bool
}

// ContextView reads the committed model input of a conversation without changing anything.
func (store *Store) ContextView(ctx context.Context, conversation string) (ContextView, error) {
	connection, err := store.DB.Conn(ctx)
	if err != nil {
		return ContextView{}, err
	}
	defer func() { _ = connection.Close() }()
	var view ContextView
	err = readConnection(ctx, connection, func(connection *sql.Conn) error {
		model, _, err := choice(ctx, connection, conversation, nil, false, map[string]bool{})
		if err != nil {
			return err
		}
		view.Model = model
		message, err := lastMessage(ctx, connection, conversation, nil, false, map[string]bool{})
		if err != nil {
			return err
		}
		if message != nil {
			view.Settings = message.Context.Settings
		}
		var lease sql.NullString
		err = connection.QueryRowContext(ctx, `SELECT run_id FROM leases WHERE conversation_id=?`, conversation).Scan(&lease)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		view.Active = lease.Valid
		err = connection.QueryRowContext(ctx, `SELECT id FROM projection_epochs WHERE conversation_id=? ORDER BY id DESC LIMIT 1`, conversation).Scan(&view.Epoch)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var input sql.NullInt64
		err = connection.QueryRowContext(ctx, `SELECT a.input_tokens,p.segments
			FROM provider_requests p
			JOIN provider_attempts a ON a.request_id=p.id AND a.status='completed'
			WHERE p.epoch_id=? AND p.status='completed' AND p.intent='turn' AND p.segments IS NOT NULL
			ORDER BY p.id DESC LIMIT 1`, view.Epoch).Scan(&input, &view.Base.Segments)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		view.Base.Input = input.Int64
		stored, err := epochSegments(ctx, connection, view.Epoch)
		if err != nil {
			return err
		}
		var kept keptProjection
		kept.add(stored)
		if view.Segments, err = contextSources(ctx, connection, kept.segments); err != nil {
			return err
		}
		var newest int64
		for _, segment := range view.Segments {
			newest = max(newest, segment.Event)
		}
		if newest > 0 {
			return connection.QueryRowContext(ctx, `SELECT key, run_id FROM events WHERE id=?`, newest).Scan(&view.Boundary, &view.Run)
		}
		return nil
	})
	return view, err
}

// ContextSources places segments that were read elsewhere, such as the projection of an active run. Events never change, so reading their sources separately still describes the same segments.
func (store *Store) ContextSources(ctx context.Context, segments []core.Segment) ([]ContextSegment, error) {
	connection, err := store.DB.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = connection.Close() }()
	return contextSources(ctx, connection, segments)
}

// contextSources adds the event kind of each segment and, for user messages, the parts the breakdown separates. It reads the payload of user messages only, because command results can be large and the report needs only their size, which the segment already has.
func contextSources(ctx context.Context, querier reader, segments []core.Segment) ([]ContextSegment, error) {
	var sources []int64
	for _, segment := range segments {
		if segment.Event != 0 {
			sources = append(sources, segment.Event)
		}
	}
	ids, err := json.Marshal(sources)
	if err != nil {
		return nil, err
	}
	type source struct {
		kind      core.EventKind
		message   Message
		compacted Compacted
	}
	found := map[int64]source{}
	rows, err := querier.QueryContext(ctx, `SELECT id, kind, CASE WHEN kind IN ('user_message','context_compacted') THEN payload_json END FROM events WHERE id IN (SELECT value FROM json_each(?))`, string(ids))
	if err != nil {
		return nil, err
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var item source
		var payload sql.NullString
		if err = rows.Scan(&id, &item.kind, &payload); err != nil {
			return nil, err
		}
		if payload.Valid {
			switch item.kind {
			case core.EventUserMessage:
				if err = json.Unmarshal([]byte(payload.String), &item.message); err != nil {
					return nil, err
				}
			case core.EventContextCompacted:
				if err = json.Unmarshal([]byte(payload.String), &item.compacted); err != nil {
					return nil, err
				}
			}
		}
		found[id] = item
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	placed := make([]ContextSegment, len(segments))
	for index, segment := range segments {
		item := found[segment.Event]
		shared := item.message.SharedContext
		if item.kind == core.EventContextCompacted {
			shared = item.compacted.SharedContext
		}
		placed[index] = ContextSegment{Segment: segment, Kind: item.kind, Shared: shared, Instruction: item.message.Instruction, Attachments: item.message.Attachments, Inventory: item.compacted.Inventory}
	}
	return placed, nil
}
