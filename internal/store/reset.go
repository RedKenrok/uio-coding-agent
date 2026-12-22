package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// ResetProjection drops the provider-specific replay the provider rejected: reasoning always, and the compaction checkpoint when cause is core.RebuildRejectedCheckpoint, which returns core.ErrNoCheckpoint and changes nothing when the epoch replays none. It rebuilds the projection under the existing lease before another request can leave the process, so the retry never repeats the rejected history. The reset event names the marker whose checkpoint the epoch replayed as checkpoint_event, so every later rebuild leaves that checkpoint out too: one with a readable summary starts from the summary, and an encrypted one is replaced by the full history it compacted.
func (store *Store) ResetProjection(ctx context.Context, run core.Run, cause string) (core.Run, error) {
	reason, dropped := "provider rejected replayed reasoning", "provider-specific reasoning"
	if cause == core.RebuildRejectedCheckpoint {
		reason, dropped = "provider rejected its replayed compaction", "provider-specific reasoning and compaction"
	}
	err := store.transaction(ctx, func(connection *sql.Conn) error {
		if operationErr := check(ctx, connection, run); operationErr != nil {
			return operationErr
		}
		contract, operationErr := epochContractOf(ctx, connection, run.Epoch)
		if operationErr != nil {
			return operationErr
		}
		payload := map[string]any{"reason": reason, "cause": cause, "dropped": dropped}
		if cause == core.RebuildRejectedCheckpoint {
			marker, operationErr := replayedCheckpoint(ctx, connection, run.Conversation, contract)
			if operationErr != nil {
				return operationErr
			}
			if marker == "" {
				return core.ErrNoCheckpoint
			}
			payload["checkpoint_event"] = marker
		}
		reset, operationErr := event(ctx, connection, run, core.EventProjectionReset, "", payload)
		if operationErr != nil {
			return operationErr
		}
		// Copy the frozen prompt and tools byte for byte, so the rebuilt prefix starts as the replaced one did and keeps reading the same prompt cache entry.
		parts, operationErr := epochSegments(ctx, connection, run.Epoch)
		if operationErr != nil {
			return operationErr
		}
		var prompt []storedSegment
		for _, part := range parts {
			if part.role == core.SegmentSystem || part.role == core.SegmentTools {
				prompt = append(prompt, part)
			}
		}
		next, operationErr := newEpoch(ctx, connection, run.Conversation, epochSpecification{contract: contract, reset: reset, prompt: prompt})
		if operationErr != nil {
			return operationErr
		}
		if _, operationErr = rebuildFromHistory(ctx, connection, next, run.Conversation, contract, run.ToolsDeclared, run.OmitImages, run.OmitDocuments); operationErr != nil {
			return operationErr
		}
		run.Epoch = next
		run.CacheKey, operationErr = cacheKey(ctx, connection, next)
		return operationErr
	})
	if err != nil {
		return run, fmt.Errorf("resetting rejected replay: %w", err)
	}
	return run, nil
}

// replayedCheckpoint returns the key of the compaction marker whose checkpoint an epoch under contract replays, or "" when it replays none.
func replayedCheckpoint(ctx context.Context, connection *sql.Conn, conversation string, contract epochContract) (string, error) {
	events, err := history(ctx, connection, conversation, true)
	if err != nil || len(events) == 0 || events[0].Kind != core.EventContextCompacted {
		return "", err
	}
	var compacted Compacted
	if err = json.Unmarshal(events[0].Payload, &compacted); err != nil || !compacted.replays(contract) {
		return "", err
	}
	return events[0].Key, nil
}
