package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// StoredAnswer describes a completed prompt, not a model response that was superseded by a check or correction.
type StoredAnswer struct {
	RunID       string
	Text        string
	Structured  bool
	NewerPrompt bool
}

// ErrAmbiguousRun distinguishes a prefix shared by several visible runs from a missing answer.
var ErrAmbiguousRun = errors.New("ambiguous run ID; give more of its ID")

// LastAnswer reads only the selected turn so long histories do not require loading attachments and tool output. Each fork limits its immediate parent's events, even when the parent later continued.
func (store *Store) LastAnswer(ctx context.Context, conversation, prefix string) (StoredAnswer, error) {
	return store.AnswerBefore(ctx, conversation, prefix, "")
}

// AnswerBefore ignores the inspecting prompt, not any other unfinished or failed run.
func (store *Store) AnswerBefore(ctx context.Context, conversation, prefix, inspecting string) (StoredAnswer, error) {
	const query = `WITH RECURSIVE lineage(id, boundary) AS (
		SELECT ?1, (SELECT max(id) FROM events)
		UNION
		SELECT parent_id, coalesce(fork_event_id, 0) FROM conversations JOIN lineage ON conversations.id=lineage.id
		WHERE origin='fork' AND parent_id IS NOT NULL
	), prompts AS (
		SELECT events.id, events.run_id, events.conversation_id, runs.status
		FROM lineage JOIN events ON events.conversation_id=lineage.id AND events.id<=lineage.boundary
		JOIN runs ON runs.id=events.run_id WHERE events.kind='run_started' AND runs.intent='turn' AND runs.id<>?4
	), selected AS (
		SELECT id, run_id, conversation_id, status, count(*) OVER () AS matches FROM prompts
		WHERE CASE WHEN ?2='' THEN status='completed'
			ELSE run_id=?2 OR (length(?2)>=?3 AND substr(run_id,1,length(?2))=?2) END
		ORDER BY id DESC LIMIT 1
	)
	SELECT selected.run_id, matches, coalesce(status,''), selected.id < (SELECT max(id) FROM prompts),
		json_type(started.payload_json,'$.schema') IS NOT NULL,
		(SELECT payload_json FROM events WHERE conversation_id=selected.conversation_id AND run_id=selected.run_id
			AND kind='assistant_turn' AND id>selected.id ORDER BY id DESC LIMIT 1)
	FROM selected JOIN events started ON started.id=selected.id`
	var answer StoredAnswer
	var matches int
	var status core.RunStatus
	var payload sql.NullString
	err := store.DB.QueryRowContext(ctx, query, conversation, prefix, ShortIDLength, inspecting).Scan(&answer.RunID, &matches, &status, &answer.NewerPrompt, &answer.Structured, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return StoredAnswer{}, ErrNotFound
	}
	if err != nil {
		return StoredAnswer{}, err
	}
	if prefix != "" && matches > 1 {
		return StoredAnswer{}, ErrAmbiguousRun
	}
	if status != core.StatusCompleted || !payload.Valid {
		return StoredAnswer{}, ErrNotFound
	}
	turn, err := (core.Event{Payload: []byte(payload.String)}).Turn()
	if err != nil {
		return StoredAnswer{}, err
	}
	if len(turn.Calls) != 0 {
		return StoredAnswer{}, ErrNotFound
	}
	answer.Text = turn.Text
	return answer, nil
}
