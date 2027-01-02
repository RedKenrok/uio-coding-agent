package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// RetrySource is the latest prompt a conversation can see, with the facts uio retry needs to decide whether sending it again is safe and under which restrictions.
type RetrySource struct {
	RunID string
	// Conversation owns the run. A fork without prompts of its own sees the latest prompt of its parent before the fork point.
	Conversation string
	// Status and Cause are how the run ended; Status is empty while the run has not finished.
	Status, Cause string
	// Provider and Model name what the run sent the prompt to, and EndpointHost where (see baseurl.Host), or "" when the run did not record it.
	Provider, Model, EndpointHost string
	Started                       time.Time
	// Message is the stored user message with its settings snapshot read back.
	Message Message
	// Schema is the canonical --schema of the run, or nil.
	Schema json.RawMessage
	// Tools and MaxSteps are the admitted values from the run's row, which exist for every run.
	Tools    bool
	MaxSteps int
	// Commands is set when a command of the run was authorized to start, Subagents when the run started a subagent, Checks when a project check or hook ran and Recovered when a later invocation finished the run after its process stopped. Each means the run may have had effects that a retry would repeat.
	Commands, Subagents, Checks, Recovered bool
}

// RetrySource returns the latest prompt that the conversation can see, or nil when it has none. Compactions and summaries have no user message, so they are never chosen.
func (store *Store) RetrySource(ctx context.Context, conversation string) (*RetrySource, error) {
	source, err := latestPrompt(ctx, store.DB, conversation, nil, false, map[string]bool{})
	if err != nil || source == nil {
		return source, err
	}
	var status, cause sql.NullString
	var started int64
	var tools int
	var host sql.NullString
	// The run can belong to a parent of a fork. Its conversation and its first event limit the lookups below to the events of the run.
	var payload, conversationID string
	var startedEvent int64
	err = store.DB.QueryRowContext(ctx, `SELECT r.provider, r.model, r.endpoint_host, r.status, r.cause, r.tools, r.max_steps, e.created_at_ms, e.payload_json, e.id, r.conversation_id
		FROM runs r JOIN events e ON e.conversation_id=r.conversation_id AND e.run_id=r.id AND e.kind='run_started' AND e.kind IN ('run_started','user_message','run_finished') WHERE r.id=?`, source.RunID).Scan(&source.Provider, &source.Model, &host, &status, &cause, &tools, &source.MaxSteps, &started, &payload, &startedEvent, &conversationID)
	if err != nil {
		return nil, err
	}
	source.Status, source.Cause, source.Tools, source.Started, source.EndpointHost = status.String, cause.String, tools == 1, time.UnixMilli(started), host.String
	var startedPayload struct {
		Schema json.RawMessage `json:"schema"`
	}
	if err = json.Unmarshal([]byte(payload), &startedPayload); err != nil {
		return nil, err
	}
	source.Schema = startedPayload.Schema
	err = store.DB.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM tool_processes WHERE conversation_id=?1 AND run_id=?2) OR EXISTS(SELECT 1 FROM events WHERE conversation_id=?1 AND run_id=?2 AND id>?3 AND kind='tool_started'),
		EXISTS(SELECT 1 FROM runs WHERE root_run_id=?2),
		EXISTS(SELECT 1 FROM events WHERE conversation_id=?1 AND run_id=?2 AND id>?3 AND kind='notice' AND json_extract(payload_json,'$.reason')=?4)`,
		conversationID, source.RunID, startedEvent, string(core.NoticeRunRecovered)).Scan(&source.Commands, &source.Subagents, &source.Recovered)
	if err != nil {
		return nil, err
	}
	var finished sql.NullString
	err = store.DB.QueryRowContext(ctx, `SELECT payload_json FROM events WHERE conversation_id=? AND run_id=? AND kind='run_finished' AND kind IN ('run_started','user_message','run_finished')`, conversationID, source.RunID).Scan(&finished)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if finished.Valid {
		var ending struct {
			Checks []core.CheckResult `json:"check_results"`
			Hooks  []core.CheckResult `json:"hook_results"`
		}
		if err = json.Unmarshal([]byte(finished.String), &ending); err != nil {
			return nil, err
		}
		for _, check := range append(ending.Checks, ending.Hooks...) {
			source.Checks = source.Checks || check.Attempts > 0
		}
	}
	return source, nil
}

// latestPrompt finds the newest user message a conversation can see and the run that sent it. It follows a fork to its parent only up to the fork point, as lastMessage does, so later prompts of the parent are never chosen.
func latestPrompt(ctx context.Context, querier reader, id string, boundary *int64, inheritedOnly bool, seen map[string]bool) (*RetrySource, error) {
	if seen[id] {
		return nil, errors.New("conversation ancestry cycle")
	}
	seen[id] = true
	if !inheritedOnly {
		source := RetrySource{Conversation: id}
		var payload []byte
		err := querier.QueryRowContext(ctx, `SELECT run_id, payload_json FROM events
			WHERE conversation_id=? AND kind='user_message' AND (? IS NULL OR id<=?)
			ORDER BY id DESC LIMIT 1`, id, boundary, boundary).Scan(&source.RunID, &payload)
		if err == nil {
			if err = json.Unmarshal(payload, &source.Message); err != nil {
				return nil, err
			}
			if err = hydrateMessage(ctx, querier, &source.Message, 0); err != nil {
				return nil, err
			}
			return &source, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	var origin string
	var parent sql.NullString
	var forkEvent sql.NullInt64
	if err := querier.QueryRowContext(ctx, `SELECT origin,parent_id,fork_event_id FROM conversations WHERE id=?`, id).Scan(&origin, &parent, &forkEvent); err != nil {
		return nil, err
	}
	if origin != "fork" {
		return nil, nil
	}
	var parentBoundary *int64
	if forkEvent.Valid {
		parentBoundary = &forkEvent.Int64
	}
	return latestPrompt(ctx, querier, parent.String, parentBoundary, !forkEvent.Valid, seen)
}
