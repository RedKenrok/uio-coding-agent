package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/RedKenrok/uio-coding-agent/internal/buildinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// errPendingCalls refuses a compaction while a declared call has no result, because the model would otherwise read a summary of a call whose result never arrives.
var errPendingCalls = errors.New("compaction requires a result for every declared tool call")

// CompactionHistory is what a compaction reads under the run's lease: the replayed history the summary covers and every user message of the conversation, from which the new start takes its project context and the latest message. The store hands over events as they are stored; what a summary reads from them is decided by the summary package.
type CompactionHistory struct {
	// Events is the replayed history: after an earlier compaction it starts with that marker, which stands for everything before it.
	Events []core.Event
	// Boundary is the local number of the latest event; the summary covers everything through it.
	Boundary int64
	// Users holds every user message of the conversation, including inherited ones and those an earlier compaction summarized: the first carries the project context the new start repeats, the last is the message the run continues from.
	Users []core.Event
	// System is the system prompt that the conversation froze with its first message.
	System string
}

// CompactionHistory reads the run's history for a compaction. users adds the user messages and the frozen system prompt, which only building the new start needs.
func (store *Store) CompactionHistory(ctx context.Context, run core.Run, users bool) (CompactionHistory, error) {
	var compaction CompactionHistory
	var err error
	if compaction.Events, err = history(ctx, store.DB, run.Conversation, true); err != nil {
		return compaction, err
	}
	if err = store.DB.QueryRowContext(ctx, `SELECT coalesce(max(id),0) FROM events WHERE conversation_id=?`, run.Conversation).Scan(&compaction.Boundary); err != nil {
		return compaction, err
	}
	if !users {
		return compaction, nil
	}
	if compaction.Users, err = userMessages(ctx, store.DB, run.Conversation); err != nil {
		return compaction, err
	}
	err = store.DB.QueryRowContext(ctx, `SELECT coalesce(p.system_text,'') FROM conversations c LEFT JOIN prompts p ON p.hash=c.prompt_hash WHERE c.id=?`, run.Conversation).Scan(&compaction.System)
	return compaction, err
}

// CompactedAttachment records one attachment covered by a compaction: its source event, name, kind ("text", "image" or "pdf"), state ("whole", "summarized" or "absent"), byte length for text and media metadata for images or PDFs.
type CompactedAttachment struct {
	Event string      `json:"event_id"`
	Name  string      `json:"name"`
	Kind  string      `json:"kind"`
	State string      `json:"state"`
	Bytes int         `json:"bytes,omitempty"`
	Media *core.Media `json:"media,omitempty"`
}

// Compacted is the payload of a context_compacted event. Text is the user message that starts the compacted history, with SharedContext bytes of project context at its start like a first message, so a rebuilt epoch renders the marker the way it renders any message. Media holds references to the latest user message's images and PDFs when quoted in the start, and Inventory records the state of attachments through this compaction. The summary request's usage, cost and cache miss are in the request journal like those of a turn. Document is the validated summary as the compactor encoded it. The store saves those bytes and never reads inside them, but the compactor reads document.objective back from stored payloads, so that field must keep its name.
type Compacted struct {
	Text          string                `json:"text"`
	SharedContext int                   `json:"shared_context_bytes,omitempty"`
	Media         []core.Media          `json:"media,omitempty"`
	Inventory     []CompactedAttachment `json:"inventory,omitempty"`
	Document      json.RawMessage       `json:"document"`
	// Through is the key of the latest event the summary covers; TailFrom is the key of the first event of the steps kept verbatim after the marker, or empty when none were kept.
	Through        string `json:"through"`
	TailFrom       string `json:"tail_from,omitempty"`
	KeptSteps      int    `json:"kept_steps"`
	Cause          string `json:"cause"`
	EstimateBefore int64  `json:"estimate_before"`
	EstimateAfter  int64  `json:"estimate_after"`
	Window         int64  `json:"context_window"`
	// Checkpoint is the provider's own compaction of the summarized history, byte for byte as a request replays it, and CheckpointText is the start that follows it in place of Text, without a summary. Every epoch with the same protocol, model and replay fingerprint as the request that produced it (CheckpointProtocol, CheckpointProvider, CheckpointModel and CheckpointFingerprint) replays it; any other epoch, and one rebuilt after the provider rejected it, starts with Text. An encrypted checkpoint has no readable summary, so Text is empty, and another model needs a summary written first (SummaryNeededError). CheckpointReason says why a model that enables native compaction compacted without one.
	Checkpoint            json.RawMessage `json:"checkpoint,omitempty"`
	CheckpointText        string          `json:"checkpoint_text,omitempty"`
	CheckpointProtocol    core.Protocol   `json:"checkpoint_protocol,omitempty"`
	CheckpointProvider    string          `json:"checkpoint_provider,omitempty"`
	CheckpointModel       string          `json:"checkpoint_model,omitempty"`
	CheckpointFingerprint string          `json:"checkpoint_fingerprint,omitempty"`
	CheckpointReason      string          `json:"checkpoint_reason,omitempty"`
}

// checkpointName is the provider/model that produced the checkpoint, the form --model accepts.
func (compacted Compacted) checkpointName() string {
	return compacted.CheckpointProvider + "/" + compacted.CheckpointModel
}

// replays reports whether an epoch under contract can replay the marker's checkpoint: the provider verifies it against the model and endpoint that produced it.
func (compacted Compacted) replays(contract epochContract) bool {
	return len(compacted.Checkpoint) > 0 && compacted.CheckpointProtocol == contract.protocol && compacted.CheckpointProvider == contract.provider && compacted.CheckpointModel == contract.model && compacted.CheckpointFingerprint == contract.fingerprint
}

// SummaryNeededError refuses to rebuild a history whose latest compaction is an encrypted checkpoint for an epoch that cannot replay it, because the marker holds no readable summary to start from. Model is the provider/model that produced the checkpoint and can still read it, so the caller can have it write a summary first and then retry.
type SummaryNeededError struct{ Model string }

// Error names the model whose compaction must be summarized.
func (needed *SummaryNeededError) Error() string {
	return "the conversation's latest compaction can only be read by " + needed.Model + "; it must write a summary before another model continues"
}

// SummaryNeeded returns the model that must summarize the conversation before admission under contract can rebuild it, or "" when none must: the latest epoch already has that contract, or the latest compaction can be replayed or has a readable summary.
func (store *Store) SummaryNeeded(ctx context.Context, admission core.Admission) (string, error) {
	contract := admissionContract(admission)
	epoch, current, err := latestEpoch(ctx, store.DB, admission.Conversation)
	if err != nil || epoch == 0 || current == contract {
		return "", err
	}
	events, err := history(ctx, store.DB, admission.Conversation, true)
	if err != nil || len(events) == 0 || events[0].Kind != core.EventContextCompacted {
		return "", err
	}
	var compacted Compacted
	if err = json.Unmarshal(events[0].Payload, &compacted); err != nil {
		return "", err
	}
	if compacted.Text != "" || compacted.replays(contract) {
		return "", nil
	}
	return compacted.checkpointName(), nil
}

// CompactEpoch records a compaction and starts its epoch in one transaction: it settles the summary request with the turn's usage, unless the run names no request because the agent wrote the summary itself, appends the context_compacted marker and creates an epoch that starts with the marker and the steps it kept, under the frozen system and tool segments of the current epoch. A kill before the commit leaves the old epoch, after it the new one; nothing in between is visible. boundary is the local number of the latest event the summary request saw; a later one would be missing from the compacted history. It returns the marker's key.
func (store *Store) CompactEpoch(ctx context.Context, run core.Run, compacted Compacted, boundary int64, turn core.Turn) (core.Run, string, error) {
	var marker int64
	var markerKey string
	err := store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		if err := pendingCalls(ctx, connection, run); err != nil {
			return err
		}
		var latest int64
		if err := connection.QueryRowContext(ctx, `SELECT coalesce(max(id),0) FROM events WHERE conversation_id=?`, run.Conversation).Scan(&latest); err != nil {
			return err
		}
		if latest != boundary {
			return errors.New("the history changed while it was summarized")
		}
		miss, _, err := cacheMiss(ctx, connection, run, turn.Usage)
		if err != nil {
			return err
		}
		if err = finishRequest(ctx, connection, run, turn, "completed"); err != nil {
			return err
		}
		// The checkpoint is bound to the model and endpoint of the request that produced it, which is this epoch's.
		contract, err := epochContractOf(ctx, connection, run.Epoch)
		if err != nil {
			return err
		}
		if len(compacted.Checkpoint) > 0 {
			compacted.CheckpointProtocol, compacted.CheckpointProvider, compacted.CheckpointModel, compacted.CheckpointFingerprint = contract.protocol, contract.provider, contract.model, contract.fingerprint
		}
		if len(compacted.Media) > 0 {
			if err = saveMedia(ctx, connection, run.Conversation, compacted.Media); err != nil {
				return err
			}
		}
		if marker, err = event(ctx, connection, run, core.EventContextCompacted, "", compacted); err != nil {
			return err
		}
		if markerKey, err = eventKey(ctx, connection, marker); err != nil {
			return err
		}
		if run.RequestID != 0 {
			if _, err = connection.ExecContext(ctx, `UPDATE provider_requests SET event_id=?,cache_miss_reason=? WHERE id=?`, marker, nullable(miss), run.RequestID); err != nil {
				return err
			}
		}
		parts, err := epochSegments(ctx, connection, run.Epoch)
		if err != nil {
			return err
		}
		// The frozen prompt is copied rather than rendered again, as for any reset.
		var prompt []storedSegment
		for _, part := range parts {
			if part.role == core.SegmentSystem || part.role == core.SegmentTools {
				prompt = append(prompt, part)
			}
		}
		next, err := newEpoch(ctx, connection, run.Conversation, epochSpecification{contract: contract, reset: marker, prompt: prompt})
		if err != nil {
			return err
		}
		if _, err = rebuildFromHistory(ctx, connection, next, run.Conversation, contract, run.ToolsDeclared, run.OmitImages, run.OmitDocuments); err != nil {
			return err
		}
		run.Epoch, run.RequestID, run.Intent = next, 0, ""
		if run.CacheKey, err = cacheKey(ctx, connection, next); err != nil {
			return err
		}
		return store.pause(ctx, "before_compaction_commit")
	})
	if err != nil {
		return run, "", fmt.Errorf("recording compaction: %w", err)
	}
	return run, markerKey, nil
}

// pendingCalls refuses while a call the run declared has no result.
func pendingCalls(ctx context.Context, connection *sql.Conn, run core.Run) error {
	var pending int
	if err := connection.QueryRowContext(ctx, `SELECT count(*)
		FROM tool_calls t
		WHERE t.conversation_id=? AND t.run_id=? AND NOT EXISTS(SELECT 1
		FROM events e
		WHERE e.conversation_id=t.conversation_id AND e.run_id=t.run_id AND e.call_id=t.call_id AND e.kind='tool_result')`, run.Conversation, run.ID).Scan(&pending); err != nil {
		return err
	}
	if pending != 0 {
		return errPendingCalls
	}
	return nil
}

// AdmitCompaction starts a run that only compacts the conversation, for "uio compact". It records no user message: the run extends the latest epoch when its replay contract still holds, so the summary request repeats the previous request and reads it from the provider's prompt cache, and otherwise rebuilds the epoch from history.
func (store *Store) AdmitCompaction(ctx context.Context, admission core.Admission, owner procinfo.Identity) (core.Run, error) {
	if admission.Model == "" || admission.Protocol == "" {
		return admission.Run, errors.New("admission requires a resolved model and protocol")
	}
	id, err := newID()
	if err != nil {
		return admission.Run, err
	}
	admission.ID = id
	if admission.Role == "" {
		admission.Role = core.RolePrimary
	}
	err = store.transaction(ctx, func(connection *sql.Conn) error {
		// The lease does not name the run yet, so the check runs without its ID.
		unbound := admission.Run
		unbound.ID = ""
		if err := check(ctx, connection, unbound); err != nil {
			return err
		}
		var prior sql.NullString
		var workDirectory sql.NullString
		if err := connection.QueryRowContext(ctx, `SELECT l.run_id,c.work_dir FROM leases l JOIN conversations c ON c.id=l.conversation_id WHERE l.conversation_id=?`, admission.Conversation).Scan(&prior, &workDirectory); err != nil {
			return err
		}
		if prior.Valid {
			return errors.New("previous run must be finalized before admission")
		}
		epoch, current, err := latestEpoch(ctx, connection, admission.Conversation)
		if err != nil {
			return err
		}
		if epoch == 0 || !workDirectory.Valid {
			return ErrNothingToCompact
		}
		admission.WorkDir = workDirectory.String
		if _, err = store.insertRun(ctx, connection, admission, owner, core.IntentCompaction); err != nil {
			return err
		}
		provider, model := splitModel(admission.Model)
		if _, err = event(ctx, connection, admission.Run, core.EventRunStarted, "", map[string]any{
			"cwd":                 admission.WorkDir,
			"provider":            provider,
			"model":               model,
			"effort":              admission.Effort,
			"version":             buildinfo.Version,
			"role":                admission.Role,
			"max_steps":           0,
			"allow_unknown_usage": admission.AllowUnknownUsage,
			"intent":              core.IntentCompaction,
		}); err != nil {
			return err
		}
		contract := admissionContract(admission)
		if current != contract {
			reset, err := event(ctx, connection, admission.Run, core.EventProjectionReset, "", map[string]any{"reason": "model, endpoint or renderer replay contract changed", "cause": rebuildCause(current, contract)})
			if err != nil {
				return err
			}
			prompt, err := frozenPrompt(ctx, connection, admission.Conversation, contract, admission.ToolsDeclared, admission.ToolNamespace)
			if err != nil {
				return err
			}
			if epoch, err = newEpoch(ctx, connection, admission.Conversation, epochSpecification{contract: contract, reset: reset, prompt: prompt}); err != nil {
				return err
			}
			var omitted int
			if omitted, err = rebuildFromHistory(ctx, connection, epoch, admission.Conversation, contract, admission.ToolsDeclared, admission.OmitImages, admission.OmitDocuments); err != nil {
				return err
			}
			admission.OmittedMedia = omitted
		}
		admission.Epoch = epoch
		admission.CacheKey, err = cacheKey(ctx, connection, epoch)
		return err
	})
	return admission.Run, err
}

// ErrNothingToCompact refuses "uio compact" on a conversation without history.
var ErrNothingToCompact = errors.New("compact requires an attached conversation with history")
