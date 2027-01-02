package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// reader is the read-only part of a database handle, a connection or a transaction, so history queries run the same way against either.
type reader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// storedSegment is one stored part of a rendered request. source is the event it was rendered from, when it has one, and bytes is the exact provider replay, which is kept byte for byte so cached prefixes keep matching.
type storedSegment struct {
	source sql.NullInt64
	role   core.SegmentRole
	bytes  string
}

// epochSegments returns the segments a request rendered from epoch sends, in order. A fork's epoch starts with its parent's immutable segments up to a frozen ordinal, so later parent turns cannot extend the fork's prefix, and continues with its own segments. Only a fork's epoch inherits, and it never stores a system segment of its own.
func epochSegments(ctx context.Context, querier reader, epoch int64) ([]storedSegment, error) {
	inherited, err := inheritedSegments(ctx, querier, epoch)
	if err != nil {
		return nil, err
	}
	local, err := ownSegments(ctx, querier, epoch, 0)
	if err != nil {
		return nil, err
	}
	return append(inherited, local...), nil
}

// inheritedSegments returns the parent segments a fork's epoch starts with, and nothing for an epoch that is not a fork's.
func inheritedSegments(ctx context.Context, querier reader, epoch int64) ([]storedSegment, error) {
	var parent, through sql.NullInt64
	if err := querier.QueryRowContext(ctx, `SELECT inherit_epoch_id,inherit_through FROM projection_epochs WHERE id=?`, epoch).Scan(&parent, &through); err != nil {
		return nil, err
	}
	if !parent.Valid {
		return nil, nil
	}
	inherited, err := epochSegments(ctx, querier, parent.Int64)
	if err != nil {
		return nil, err
	}
	if through.Int64 < 0 || through.Int64 >= int64(len(inherited)) {
		return nil, errors.New("invalid inherited projection boundary")
	}
	return inherited[: through.Int64+1 : through.Int64+1], nil
}

// ownSegments returns the segments epoch stored itself, from ordinal from on. Ordinals count up from 0 without gaps, because each segment is appended with the next one.
func ownSegments(ctx context.Context, querier reader, epoch, from int64) ([]storedSegment, error) {
	return queryAll(ctx, querier, `SELECT s.source_event_id,s.role,s.replay_json,CASE s.replay_json WHEN '' THEN e.payload_json END FROM request_segments s LEFT JOIN events e ON e.id=s.source_event_id WHERE s.epoch_id=? AND s.ordinal>=? ORDER BY s.ordinal`, func(rows *sql.Rows) (storedSegment, error) {
		var segment storedSegment
		var payload sql.NullString
		if err := rows.Scan(&segment.source, &segment.role, &segment.bytes, &payload); err != nil || segment.bytes != "" {
			return segment, err
		}
		replay, err := payloadReplay([]byte(payload.String))
		if err == nil && len(replay) == 0 {
			err = errors.New("a request segment refers to an event without a replay")
		}
		segment.bytes = string(replay)
		return segment, err
	}, epoch, from)
}

// payloadReplay returns the provider replay in the payload of an assistant turn, or nothing for a payload without one. It decodes in Go, because json_extract may write the JSON in another form, and one changed byte loses the prompt cache of the provider.
func payloadReplay(payload []byte) (json.RawMessage, error) {
	var turn struct {
		Replay json.RawMessage `json:"replay"`
	}
	err := json.Unmarshal(payload, &turn)
	return turn.Replay, err
}

// history returns a conversation's events in order, including those it inherits through a fork, with each user message's shared settings expanded. With replay, it returns what a rebuilt epoch renders instead: after a compaction, the latest context_compacted marker stands for every event before it, so the history starts with the marker, followed by the steps it kept verbatim and the events after it. A fork inherits its parent's history through its boundary, so a fork at a run before the marker inherits the uncompacted history and a fork after it inherits the compacted one.
func history(ctx context.Context, querier reader, id string, replay bool) ([]core.Event, error) {
	if replay {
		events, _, err := replayHistory(ctx, querier, id)
		return events, err
	}
	return historyThrough(ctx, querier, id, math.MaxInt64, false, "", nil, map[string]bool{}, true)
}

// replayHistory is history in replay form, with the markers whose checkpoint a provider refused, so a rebuild that needs both reads the refusals once.
func replayHistory(ctx context.Context, querier reader, id string) ([]core.Event, map[int64]bool, error) {
	rejected, err := rejectedCheckpoints(ctx, querier, id)
	if err != nil {
		return nil, nil, err
	}
	events, err := historyThrough(ctx, querier, id, math.MaxInt64, true, "", rejected, map[string]bool{}, true)
	return events, rejected, err
}

// rejectedCheckpoints returns the local numbers of the compaction markers whose checkpoint a provider refused, as the projection_reset events of the conversation and of the conversations it forks from name them by key. A refusal is a property of the checkpoint's bytes, so a parent's refusal also holds for the history a fork inherits.
func rejectedCheckpoints(ctx context.Context, querier reader, id string) (map[int64]bool, error) {
	rejected := map[int64]bool{}
	for seen := map[string]bool{}; id != "" && !seen[id]; {
		seen[id] = true
		markers, err := queryAll(ctx, querier, `SELECT m.id FROM events r JOIN events m ON m.key=json_extract(r.payload_json,'$.checkpoint_event') WHERE r.conversation_id=? AND r.kind='projection_reset'`, func(rows *sql.Rows) (int64, error) {
			var marker int64
			err := rows.Scan(&marker)
			return marker, err
		}, id)
		if err != nil {
			return nil, err
		}
		for _, marker := range markers {
			rejected[marker] = true
		}
		var parent sql.NullString
		if err = querier.QueryRowContext(ctx, `SELECT CASE WHEN origin='fork' THEN parent_id END FROM conversations WHERE id=?`, id).Scan(&parent); err != nil {
			return nil, err
		}
		id = parent.String
	}
	return rejected, nil
}

// userMessages returns every user message of a conversation, including inherited ones, whatever compaction replaced in its replayed history.
func userMessages(ctx context.Context, querier reader, id string) ([]core.Event, error) {
	return historyThrough(ctx, querier, id, math.MaxInt64, false, core.EventUserMessage, nil, map[string]bool{}, true)
}

// historyThrough reads the history of id up to its own event through, only the events of kind only when it is not empty. A NULL fork boundary hides all of the parent's own events, while what the parent inherited stays visible. rejected names the markers whose checkpoint a provider refused (see latestMarker). When hydrate is false, user messages keep only their settings_digest instead of expanding the shared snapshot.
func historyThrough(ctx context.Context, querier reader, id string, through int64, replay bool, only core.EventKind, rejected map[int64]bool, seen map[string]bool, hydrate bool) ([]core.Event, error) {
	if seen[id] {
		return nil, errors.New("conversation ancestry cycle")
	}
	seen[id] = true
	defer delete(seen, id)
	var events []core.Event
	from := int64(0)
	marker, tail, err := latestMarker(ctx, querier, id, through, rejected)
	if err != nil {
		return nil, err
	}
	if replay && marker != nil {
		inherited, err := inheritedTail(ctx, querier, id, tail)
		if err != nil {
			return nil, err
		}
		events, from = append(append(events, *marker), inherited...), tail
	} else {
		var parent sql.NullString
		var boundary sql.NullInt64
		var origin string
		if err := querier.QueryRowContext(ctx, `SELECT origin,parent_id,fork_event_id FROM conversations WHERE id=?`, id).Scan(&origin, &parent, &boundary); err != nil {
			return nil, err
		}
		if origin == "fork" && parent.Valid {
			inherited, err := historyThrough(ctx, querier, parent.String, boundary.Int64, replay, only, rejected, seen, hydrate)
			if err != nil {
				return nil, err
			}
			events = append(events, inherited...)
		}
	}
	query, arguments := `SELECT `+eventColumns+` FROM events WHERE conversation_id=? AND id>=? AND id<=?`, []any{id, from, through}
	if only != "" {
		query, arguments = query+` AND kind=?`, append(arguments, only)
	}
	local, err := queryAll(ctx, querier, query+` ORDER BY id`, func(rows *sql.Rows) (core.Event, error) { return scanEvent(rows) }, arguments...)
	if err != nil {
		return nil, err
	}
	for _, event := range local {
		// The verbatim tail of a marker can reach back before an earlier marker, which the new one replaces. Without a marker, every marker here is one latestMarker skipped, and the full history stands in for it.
		if replay && event.Kind == core.EventContextCompacted {
			continue
		}
		events = append(events, event)
	}
	if !hydrate {
		return events, nil
	}
	for i := range events {
		if events[i].Kind != core.EventUserMessage {
			continue
		}
		var message Message
		if err := json.Unmarshal(events[i].Payload, &message); err != nil {
			return nil, err
		}
		if err := hydrateMessage(ctx, querier, &message, 0); err != nil {
			return nil, err
		}
		encoded, err := textutil.EncodeJSON(message)
		if err != nil {
			return nil, err
		}
		events[i].Payload = encoded
	}
	return events, nil
}

// inheritedTail returns the steps that a marker of the fork id kept verbatim but that belong to an ancestor: every inherited event from tail up to the fork boundary, without the markers that the new one replaces. It is empty when the first kept event is the fork's own.
func inheritedTail(ctx context.Context, querier reader, id string, tail int64) ([]core.Event, error) {
	var parent, owner sql.NullString
	var boundary sql.NullInt64
	if err := querier.QueryRowContext(ctx, `SELECT CASE WHEN origin='fork' THEN parent_id END,fork_event_id,(SELECT conversation_id FROM events WHERE id=?) FROM conversations WHERE id=?`, tail, id).Scan(&parent, &boundary, &owner); err != nil {
		return nil, err
	}
	if !parent.Valid || !owner.Valid || owner.String == id {
		return nil, nil
	}
	inherited, err := historyThrough(ctx, querier, parent.String, boundary.Int64, false, "", nil, map[string]bool{id: true}, false)
	if err != nil {
		return nil, err
	}
	start := slices.IndexFunc(inherited, func(event core.Event) bool { return event.ID == tail })
	if start < 0 {
		return nil, nil
	}
	return slices.DeleteFunc(inherited[start:], func(event core.Event) bool { return event.Kind == core.EventContextCompacted }), nil
}

// eventColumns lists the columns scanEvent reads, in order.
const eventColumns = `id,key,conversation_id,run_id,kind,coalesce(call_id,''),payload_json`

// scanEvent reads the event columns every history query selects.
func scanEvent(rows interface{ Scan(...any) error }) (core.Event, error) {
	var event core.Event
	var payload string
	err := rows.Scan(&event.ID, &event.Key, &event.Conversation, &event.Run, &event.Kind, &event.Call, &payload)
	event.Payload = json.RawMessage(payload)
	return event, err
}

// latestMarker returns the conversation's latest context_compacted event up to through, with the first event of the steps it kept verbatim, or nil when there is none. A marker in rejected without a readable text start is skipped: the provider refused the encrypted compaction it holds, and nothing else can stand in for the history it replaced, so that history is replayed in full from the marker before it.
func latestMarker(ctx context.Context, querier reader, id string, through int64, rejected map[int64]bool) (*core.Event, int64, error) {
	type candidate struct {
		id, tail int64
		readable bool
	}
	// Only the small fields are read for each marker, because a payload can hold a checkpoint of megabytes. Without a rejection the latest marker is the answer, so only that one is read; SQLite reads LIMIT -1 as no limit. tail_from holds the key of the first kept event, which can belong to the parent of a fork, so its number is looked up without the conversation.
	limit := 1
	if len(rejected) > 0 {
		limit = -1
	}
	candidates, err := queryAll(ctx, querier, `SELECT m.id,coalesce((SELECT t.id
		FROM events t
		WHERE t.key=json_extract(m.payload_json,'$.tail_from')),0),coalesce(json_extract(m.payload_json,'$.text'),'')<>''
		FROM events m
		WHERE m.conversation_id=? AND m.kind='context_compacted' AND m.id<=?
		ORDER BY m.id DESC LIMIT ?`, func(rows *sql.Rows) (candidate, error) {
		var found candidate
		err := rows.Scan(&found.id, &found.tail, &found.readable)
		return found, err
	}, id, through, limit)
	if err != nil {
		return nil, 0, err
	}
	for _, found := range candidates {
		if rejected[found.id] && !found.readable {
			continue
		}
		marker, err := scanEvent(querier.QueryRowContext(ctx, `SELECT `+eventColumns+` FROM events WHERE id=?`, found.id))
		if err != nil {
			return nil, 0, err
		}
		if found.tail == 0 {
			// Without verbatim steps the history after the marker starts with it.
			found.tail = marker.ID
		}
		return &marker, found.tail, nil
	}
	return nil, 0, nil
}

// events returns the whole history of a conversation for display, ignoring compaction, with shared settings expanded.
func (store *Store) events(ctx context.Context, id string) ([]core.Event, error) {
	return history(ctx, store.DB, id, false)
}

// rawEvents returns the whole history of a conversation for display without expanding shared settings snapshots, so each user message keeps only its settings_digest.
func (store *Store) rawEvents(ctx context.Context, id string) ([]core.Event, error) {
	return historyThrough(ctx, store.DB, id, math.MaxInt64, false, "", nil, map[string]bool{}, false)
}

// SkillCatalog returns the skill catalog frozen by the conversation's first message. Forks use inherited events, so a later invocation resolves the same discovery snapshot as its parent.
func (store *Store) SkillCatalog(ctx context.Context, id string) ([]core.Skill, error) {
	packed, found, err := firstSkillCatalog(ctx, store.DB, id, math.MaxInt64, map[string]bool{})
	if err != nil || !found || !packed.Valid {
		return nil, err
	}
	var catalog []core.Skill
	err = json.Unmarshal([]byte(packed.String), &catalog)
	return catalog, err
}

// firstSkillCatalog finds the catalog of the first user message, searching the parent first for a fork. Only the frozen first catalog is needed; later diagnostics and settings snapshots can be much larger than it, so the query extracts that one field.
func firstSkillCatalog(ctx context.Context, querier reader, id string, through int64, seen map[string]bool) (sql.NullString, bool, error) {
	if seen[id] {
		return sql.NullString{}, false, errors.New("conversation ancestry cycle")
	}
	seen[id] = true
	var parent, workDirectory, parentWorkDirectory sql.NullString
	var boundary sql.NullInt64
	var origin string
	if err := querier.QueryRowContext(ctx, `SELECT c.origin,c.parent_id,c.fork_event_id,c.work_dir,p.work_dir FROM conversations c LEFT JOIN conversations p ON p.id=c.parent_id WHERE c.id=?`, id).Scan(&origin, &parent, &boundary, &workDirectory, &parentWorkDirectory); err != nil {
		return sql.NullString{}, false, err
	}
	var packed sql.NullString
	// A fork that moved to another folder with --here uses the new folder's skills rather than inheriting the parent's.
	if origin == "fork" && parent.Valid && !movedDirectory(workDirectory.String, parentWorkDirectory.String) {
		// A NULL boundary hides the parent's later local turns, while its already inherited prefix stays visible.
		inheritedThrough := boundary.Int64
		if through > 0 {
			inheritedThrough = min(through, inheritedThrough)
		}
		inherited, found, err := firstSkillCatalog(ctx, querier, parent.String, inheritedThrough, seen)
		if err != nil || found {
			return inherited, found, err
		}
	}
	err := querier.QueryRowContext(ctx, `SELECT json_extract(payload_json,'$.skill_catalog') FROM events WHERE conversation_id=? AND kind='user_message' AND id<=? AND coalesce(json_extract(payload_json,'$.turn_context.tools'),1)!=0 ORDER BY id LIMIT 1`, id, through).Scan(&packed)
	if errors.Is(err, sql.ErrNoRows) {
		return sql.NullString{}, false, nil
	}
	return packed, err == nil, err
}

// HadTools reports whether any admitted user message in the conversation (including inherited fork history) had tool access enabled.
func (store *Store) HadTools(ctx context.Context, id string) (bool, error) {
	return hadTools(ctx, store.DB, id, math.MaxInt64, map[string]bool{})
}

// hadTools walks a conversation and its inherited parent history to check whether any prior user message ran with tools enabled.
func hadTools(ctx context.Context, querier reader, id string, through int64, seen map[string]bool) (bool, error) {
	if seen[id] {
		return false, errors.New("conversation ancestry cycle")
	}
	seen[id] = true
	var parent, workDirectory, parentWorkDirectory sql.NullString
	var boundary sql.NullInt64
	var origin string
	if err := querier.QueryRowContext(ctx, `SELECT c.origin,c.parent_id,c.fork_event_id,c.work_dir,p.work_dir FROM conversations c LEFT JOIN conversations p ON p.id=c.parent_id WHERE c.id=?`, id).Scan(&origin, &parent, &boundary, &workDirectory, &parentWorkDirectory); err != nil {
		return false, err
	}
	if origin == "fork" && parent.Valid && !movedDirectory(workDirectory.String, parentWorkDirectory.String) {
		inheritedThrough := boundary.Int64
		if through > 0 {
			inheritedThrough = min(through, inheritedThrough)
		}
		inherited, err := hadTools(ctx, querier, parent.String, inheritedThrough, seen)
		if err != nil || inherited {
			return inherited, err
		}
	}
	var count int
	if err := querier.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE conversation_id=? AND kind='user_message' AND id<=? AND coalesce(json_extract(payload_json,'$.turn_context.tools'),0)!=0`, id, through).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// instructionsRefreshKey returns the meta table key holding a queued instructions_refreshed notice for a conversation.
func instructionsRefreshKey(conversationID string) string {
	return "instructions_refresh:" + conversationID
}

// LatestRefreshedInstructions returns the captured instruction files JSON from either a queued "uio status --refresh" notice or the latest committed instructions_refreshed notice in the conversation's history (including inherited fork history). ok is false when instructions have never been refreshed.
func (store *Store) LatestRefreshedInstructions(ctx context.Context, id string) (json.RawMessage, bool, error) {
	var queued string
	err := store.DB.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=?`, instructionsRefreshKey(id)).Scan(&queued)
	if err == nil {
		var notice core.Notice
		if unmarshalErr := json.Unmarshal([]byte(queued), &notice); unmarshalErr != nil {
			return nil, false, unmarshalErr
		}
		return notice.Files, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	return latestRefreshedEvent(ctx, store.DB, id, math.MaxInt64, map[string]bool{})
}

// latestRefreshedEvent finds the newest instructions_refreshed notice in id's history (or its fork ancestor when none exists locally).
func latestRefreshedEvent(ctx context.Context, querier reader, id string, through int64, seen map[string]bool) (json.RawMessage, bool, error) {
	if seen[id] {
		return nil, false, errors.New("conversation ancestry cycle")
	}
	seen[id] = true
	var payload string
	err := querier.QueryRowContext(ctx, `SELECT payload_json FROM events WHERE conversation_id=? AND kind='notice' AND id<=? AND json_extract(payload_json,'$.reason')=? ORDER BY id DESC LIMIT 1`, id, through, core.NoticeInstructionsRefreshed).Scan(&payload)
	if err == nil {
		var notice core.Notice
		if unmarshalErr := json.Unmarshal([]byte(payload), &notice); unmarshalErr != nil {
			return nil, false, unmarshalErr
		}
		return notice.Files, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	var parent, workDirectory, parentWorkDirectory sql.NullString
	var boundary sql.NullInt64
	var origin string
	if err := querier.QueryRowContext(ctx, `SELECT c.origin,c.parent_id,c.fork_event_id,c.work_dir,p.work_dir FROM conversations c LEFT JOIN conversations p ON p.id=c.parent_id WHERE c.id=?`, id).Scan(&origin, &parent, &boundary, &workDirectory, &parentWorkDirectory); err != nil {
		return nil, false, err
	}
	if origin == "fork" && parent.Valid && !movedDirectory(workDirectory.String, parentWorkDirectory.String) {
		inheritedThrough := boundary.Int64
		if through > 0 {
			inheritedThrough = min(through, inheritedThrough)
		}
		return latestRefreshedEvent(ctx, querier, parent.String, inheritedThrough, seen)
	}
	return nil, false, nil
}
