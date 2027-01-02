package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// ChildBudget is what a primary run may still give to subagents.
type ChildBudget struct {
	ChildLimit  int   `json:"child_limit"`
	Active      int   `json:"active_children"`
	Slots       int   `json:"available_slots"`
	ChildTokens int64 `json:"child_token_limit"`
	ChildSpent  int64 `json:"child_spent_or_reserved"`
	ChildLeft   int64 `json:"child_remaining_tokens"`
}

// CurrentBudget keeps unknown billing separate from a missing limit and child reservations separate from primary spending. The child budget is nil for a subagent, which cannot delegate.
type CurrentBudget struct {
	Run        string `json:"run_id"`
	Sampled    int64  `json:"sampled_at_ms"`
	Steps      int    `json:"steps_used"`
	StepLimit  *int   `json:"step_limit"`
	StepsLeft  *int   `json:"steps_remaining"`
	Deadline   *int64 `json:"deadline_ms"`
	TimeLeft   *int64 `json:"remaining_ms"`
	TokenLimit *int64 `json:"token_limit"`
	Billed     *int64 `json:"billed_tokens"`
	TokensLeft *int64 `json:"remaining_tokens"`
	Pending    int    `json:"pending_requests"`
	*ChildBudget
}

// CurrentBudget uses the same ledger and child cap accounting as admission in one read transaction.
func (store *Store) CurrentBudget(ctx context.Context, parent Parent) (CurrentBudget, error) {
	result := CurrentBudget{Run: parent.Run}
	connection, err := store.DB.Conn(ctx)
	if err != nil {
		return result, err
	}
	defer func() { _ = connection.Close() }()
	err = readConnection(ctx, connection, func(connection *sql.Conn) error {
		result.Sampled = time.Now().UnixMilli()
		if parent.Deadline > 0 {
			left := max(0, parent.Deadline-result.Sampled)
			result.Deadline, result.TimeLeft = &parent.Deadline, &left
		}
		if err := connection.QueryRowContext(ctx, `SELECT token_limit,(SELECT count(*) FROM events WHERE conversation_id=r.conversation_id AND run_id=r.id AND kind='assistant_turn' AND id>(SELECT b.id FROM events b WHERE b.conversation_id=r.conversation_id AND b.run_id=r.id AND b.kind='run_started' AND b.kind IN ('run_started','user_message','run_finished'))),(SELECT count(*) FROM provider_requests WHERE run_id=r.id AND status='pending') FROM runs r WHERE id=? AND conversation_id=? AND finished_at_ms IS NULL`, parent.Run, parent.Conversation).Scan(&result.TokenLimit, &result.Steps, &result.Pending); err != nil {
			return err
		}
		if parent.MaxSteps > 0 {
			left := max(0, parent.MaxSteps-result.Steps)
			result.StepLimit, result.StepsLeft = &parent.MaxSteps, &left
		}
		requests, err := runLedger(ctx, connection, parent.Run)
		if err != nil {
			return err
		}
		if usage, _ := LedgerTotals(requests); usage.Known() && result.Pending == 0 {
			billed := usage.Billed()
			result.Billed = &billed
			if result.TokenLimit != nil {
				left := max(0, *result.TokenLimit-billed)
				result.TokensLeft = &left
			}
		}
		if parent.Role == core.RoleSubagent {
			return nil
		}
		children := ChildBudget{ChildLimit: parent.MaxSubagents, ChildTokens: parent.Budget}
		children.Active, children.ChildSpent, err = childSpending(ctx, connection, parent.Run)
		children.Slots = max(0, children.ChildLimit-children.Active)
		children.ChildLeft = max(0, children.ChildTokens-children.ChildSpent)
		result.ChildBudget = &children
		return err
	})
	return result, err
}

// CurrentSettings reads the exact check list and output limit admitted for this turn, including per-prompt overrides.
func (store *Store) CurrentSettings(ctx context.Context, parent Parent) (ContextSettings, error) {
	var settings ContextSettings
	var raw string
	err := store.DB.QueryRowContext(ctx, `SELECT json_extract(payload_json,'$.turn_context.settings') FROM events WHERE conversation_id=? AND run_id=? AND kind='user_message' AND kind IN ('run_started','user_message','run_finished')`, parent.Conversation, parent.Run).Scan(&raw)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &settings)
	}
	return settings, err
}

// CurrentProjection samples the committed model input, not a synthetic next turn. No provider or projection writer is involved.
func (store *Store) CurrentProjection(ctx context.Context, parent Parent) ([]core.Segment, core.ContextBase, string, error) {
	connection, err := store.DB.Conn(ctx)
	if err != nil {
		return nil, core.ContextBase{}, "", err
	}
	defer func() { _ = connection.Close() }()
	var base core.ContextBase
	var projection keptProjection
	var boundary string
	err = readConnection(ctx, connection, func(connection *sql.Conn) error {
		var epoch int64
		err := connection.QueryRowContext(ctx, `SELECT p.epoch_id,e.key,coalesce(a.input_tokens,0),p.segments
		FROM provider_requests p JOIN events e ON p.event_id=e.id JOIN provider_attempts a ON a.request_id=p.id AND a.status='completed'
		WHERE p.run_id=? AND p.conversation_id=? AND p.status='completed' AND p.intent='turn' ORDER BY p.id DESC LIMIT 1`, parent.Run, parent.Conversation).Scan(&epoch, &boundary, &base.Input, &base.Segments)
		if err != nil {
			return err
		}
		segments, err := epochSegments(ctx, connection, epoch)
		if err != nil {
			return err
		}
		projection.add(segments)
		return nil
	})
	return projection.segments, base, boundary, err
}

// RetainedAttachments reads only names from user messages still represented by segments, never the media bytes.
func (store *Store) RetainedAttachments(ctx context.Context, segments []core.Segment) ([]string, error) {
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
	return queryAll(ctx, store.DB, `SELECT DISTINCT json_extract(a.value,'$.name') FROM events e,json_each(e.payload_json,'$.attachments') a WHERE e.id IN (SELECT value FROM json_each(?)) AND e.kind='user_message' ORDER BY 1`, scanString, string(ids))
}
