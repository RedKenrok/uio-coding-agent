package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// epochContract is the part of a request that replayed bytes depend on. Admission starts a new epoch whenever any field differs from the latest one. Tool access is not part of it: the tools stay declared while access is revoked, so switching access only appends a notice to the next message. Whether a model profile declares tools at all is part of the replay fingerprint, so a change there starts a new epoch as an endpoint change.
//
// renderer is the projection renderer version that rendered the epoch's segments. Every later epoch copies it from the one it continues (a reset, a compaction or a fork), so all epochs whose segments one request combines share one version. Admission compares it like any other field: an epoch rendered by another version is rebuilt from history, because appending this build's bytes to it would mix two renderings in one request.
type epochContract struct {
	protocol    core.Protocol
	provider    string
	model       string
	fingerprint string
	renderer    int
}

// admissionContract is the replay contract a run asks for when it is admitted.
func admissionContract(admission core.Admission) epochContract {
	provider, model, _ := strings.Cut(admission.Model, "/")
	return epochContract{protocol: admission.Protocol, provider: provider, model: model, fingerprint: admission.ReplayFingerprint, renderer: rendererVersion}
}

// epochContractOf reads the replay contract an epoch was created under. Admission leaves a run on an epoch whose contract matches its own, so a reset or compaction later in the run keeps that contract by reading it here instead of carrying it in every run value. A fork reads its parent's contract here too, so its renderer version is the one that rendered the segments it inherits.
func epochContractOf(ctx context.Context, querier reader, epoch int64) (epochContract, error) {
	var contract epochContract
	err := querier.QueryRowContext(ctx, `SELECT protocol,provider,model,replay_fingerprint,renderer_version FROM projection_epochs WHERE id=?`, epoch).Scan(&contract.protocol, &contract.provider, &contract.model, &contract.fingerprint, &contract.renderer)
	return contract, err
}

// epochSpecification describes one new epoch. A reset epoch names the event that discarded its predecessor. An inherited epoch (a fork) stores no prefix of its own and instead reads its parent's segments through a segment ordinal, so it has no prompt segments either.
type epochSpecification struct {
	contract epochContract
	reset    int64
	inherit  int64
	through  int
	prompt   []storedSegment
}

// newEpoch records an epoch after the conversation's latest one, deletes the segments of the epochs it supersedes and stores its frozen prompt segments, if it has any of its own.
func newEpoch(ctx context.Context, connection *sql.Conn, conversation string, specification epochSpecification) (int64, error) {
	var reset, inherit, through any
	if specification.reset != 0 {
		reset = specification.reset
	}
	if specification.inherit != 0 {
		inherit, through = specification.inherit, specification.through
	}
	result, err := connection.ExecContext(ctx, `INSERT INTO projection_epochs(conversation_id,protocol,provider,model,renderer_version,reset_event_id,inherit_epoch_id,inherit_through,replay_fingerprint)
		VALUES (?,?,?,?,?,?,?,?,?)`, conversation, specification.contract.protocol, specification.contract.provider, specification.contract.model, specification.contract.renderer, reset, inherit, through, specification.contract.fingerprint)
	if err != nil {
		return 0, err
	}
	epoch, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	// Requests only ever send the latest epoch, so the segments of earlier ones would only take space: a conversation that switches models would otherwise grow by its whole history on every switch. An epoch that a fork inherits keeps its segments, because the fork's requests start with them. The epoch rows stay, because the request journal and cache miss analysis refer to them by id and segment count, not by bytes.
	if _, err = connection.ExecContext(ctx, `DELETE FROM request_segments WHERE epoch_id IN (SELECT e.id FROM projection_epochs e WHERE e.conversation_id=? AND e.id<? AND NOT EXISTS (SELECT 1 FROM projection_epochs f WHERE f.inherit_epoch_id=e.id))`, conversation, epoch); err != nil {
		return 0, err
	}
	for _, stored := range specification.prompt {
		if err = segment(ctx, connection, epoch, 0, stored.role, []byte(stored.bytes)); err != nil {
			return 0, err
		}
	}
	return epoch, nil
}

// frozenPrompt renders the conversation's frozen system text and tool schema for a new epoch. The tool segment is left out only for a model profile without tool support; the schema stays frozen, so a later model that supports tools declares the same contract. namespace puts the tools in the namespace that the endpoint of the ChatGPT sign-in expects.
func frozenPrompt(ctx context.Context, connection *sql.Conn, conversation string, contract epochContract, declared, namespace bool) ([]storedSegment, error) {
	var system, schemas string
	if err := connection.QueryRowContext(ctx, `SELECT p.system_text,p.tools_json FROM prompts p JOIN conversations c ON c.prompt_hash=p.hash WHERE c.id=?`, conversation).Scan(&system, &schemas); err != nil {
		return nil, err
	}
	encoded, err := textutil.EncodeJSON(system)
	if err != nil {
		return nil, err
	}
	prompt := []storedSegment{{role: core.SegmentSystem, bytes: string(encoded)}}
	if !declared {
		return prompt, nil
	}
	tools, err := projection.For(contract.protocol).Tools([]byte(schemas), namespace)
	if err != nil {
		return nil, err
	}
	return append(prompt, storedSegment{role: core.SegmentTools, bytes: string(tools)}), nil
}

// rebuildFromHistory renders every replayable event into a fresh epoch. It reads durable messages, never files that may have changed since the first turn. Without declared tools, earlier tool activity is rendered as text. When omitImages or omitDocuments is set, earlier stored media of that kind are replaced by short text notes and the omitted count is returned. The provider's compaction stored with the latest compaction marker is replayed when the epoch's contract matches the one that produced it, unless a projection_reset recorded that the provider rejected it; otherwise the marker's text start is rendered, and a marker without one returns a SummaryNeededError. A rejected marker without a text start never gets here, because history replays the history it replaced instead.
func rebuildFromHistory(ctx context.Context, connection *sql.Conn, epoch int64, conversation string, contract epochContract, declared, omitImages, omitDocuments bool) (int, error) {
	items, rejected, err := replayHistory(ctx, connection, conversation)
	if err != nil {
		return 0, err
	}
	renderer := projection.For(contract.protocol).WithoutMedia(omitImages, omitDocuments)
	// The role of the segment rendered last, which decides whether a note folds into the tool results before it, exactly as it did when the note was appended live.
	var previous core.SegmentRole
	omittedTotal := 0
	for _, stored := range items {
		// Skipping a kind a newer uio wrote would silently drop text the model read, so the rebuild refuses instead.
		if !stored.Kind.Known() {
			return 0, &core.UnknownEventError{Kind: stored.Kind}
		}
		if !stored.Kind.Replayed() {
			continue
		}
		// A compaction marker reaches the model as the user message that starts the compacted history; its payload carries that message's text.
		kind := stored.Kind
		if kind == core.EventContextCompacted {
			kind = core.EventUserMessage
		}
		payload := stored.Payload
		var compacted Compacted
		if stored.Kind == core.EventContextCompacted {
			if err = json.Unmarshal(payload, &compacted); err != nil {
				return 0, err
			}
			if rejected[stored.ID] || !compacted.replays(contract) {
				if compacted.Text == "" {
					return 0, &SummaryNeededError{Model: compacted.checkpointName()}
				}
				compacted.Checkpoint = nil
			} else if payload, err = textutil.EncodeJSON(map[string]any{"text": compacted.CheckpointText, "shared_context_bytes": compacted.SharedContext, "media": compacted.Media}); err != nil {
				return 0, err
			}
		}
		role, segmentBytes, omitted, err := renderer.Following(previous).HistoryWithMedia(kind, payload, declared)
		if err != nil {
			return 0, err
		}
		omittedTotal += omitted
		if len(compacted.Checkpoint) > 0 {
			if segmentBytes, err = renderer.Checkpoint(segmentBytes, compacted.Checkpoint); err != nil {
				return 0, err
			}
		}
		if err = segment(ctx, connection, epoch, stored.ID, role, segmentBytes); err != nil {
			return 0, err
		}
		previous = role
	}
	return omittedTotal, nil
}

// appendEvent renders one new event into the run's current epoch.
func appendEvent(ctx context.Context, connection *sql.Conn, run core.Run, id int64, kind core.EventKind, payload any) error {
	encoded, err := textutil.EncodeJSON(payload)
	if err != nil {
		return err
	}
	renderer := projection.For(run.Protocol)
	if kind == core.EventNotice {
		// Only a notice depends on what it follows: a late_results or response_loop notice right after tool results becomes a tool note.
		var previous core.SegmentRole
		err = connection.QueryRowContext(ctx, `SELECT role FROM request_segments WHERE epoch_id=? ORDER BY ordinal DESC LIMIT 1`, run.Epoch).Scan(&previous)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		renderer = renderer.Following(previous)
	}
	role, encoded, err := renderer.Event(kind, encoded)
	if err != nil {
		return err
	}
	return segment(ctx, connection, run.Epoch, id, role, encoded)
}

// latestEpoch returns the conversation's latest epoch with its contract, or 0 when the conversation has no epoch yet. Epoch ids only grow, so the highest id in a conversation is its latest epoch.
func latestEpoch(ctx context.Context, querier reader, conversation string) (int64, epochContract, error) {
	var id int64
	var contract epochContract
	err := querier.QueryRowContext(ctx, `SELECT id,protocol,provider,model,renderer_version,replay_fingerprint
		FROM projection_epochs
		WHERE conversation_id=?
		ORDER BY id DESC LIMIT 1`, conversation).Scan(&id, &contract.protocol, &contract.provider, &contract.model, &contract.renderer, &contract.fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, contract, nil
	}
	if err != nil {
		return 0, contract, err
	}
	return id, contract, nil
}

// cacheKey names the provider prompt cache for requests rendered from epoch. On the Responses API the key also chooses which cache machine serves a request, so requests that start with the same bytes should send the same key.
//
// The key is derived from the bytes every conversation in one project starts with: the endpoint and model, the rendered system text and tool schema, and the project context that opens the first message. New conversations started in the same directory with the same settings and files therefore share the key, and their first request can read that context from the cache another conversation wrote. A fork replays its parent's history and keeps its key, as does an epoch rebuilt for the same model after a rejected reasoning replay, a compaction or a renderer change that leaves the system and tool bytes unchanged, whose requests repeat the same start.
//
// A conversation recorded without a context hash falls back to a key for the epoch that owns its replayed prefix.
func cacheKey(ctx context.Context, querier reader, epoch int64) (string, error) {
	owner, err := prefixOwner(ctx, querier, epoch)
	if err != nil {
		return "", err
	}
	var conversation, protocol, provider, model string
	var shared sql.NullString
	if err := querier.QueryRowContext(ctx, `SELECT e.conversation_id,e.protocol,e.provider,e.model,c.context_hash FROM projection_epochs e JOIN conversations c ON c.id=e.conversation_id WHERE e.id=?`, owner).Scan(&conversation, &protocol, &provider, &model, &shared); err != nil {
		return "", err
	}
	if !shared.Valid {
		return fmt.Sprintf("uio:%s:%d", conversation, owner), nil
	}
	hasher := sha256.New()
	for _, part := range []string{protocol, provider, model, shared.String} {
		hasher.Write([]byte(part))
		hasher.Write([]byte{0})
	}
	rows, err := querier.QueryContext(ctx, `SELECT replay_json FROM request_segments WHERE epoch_id=? AND role IN ('system','tools') ORDER BY ordinal`, owner)
	if err != nil {
		return "", err
	}
	// The rows are read to the end below; a close error cannot change the key.
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var replay string
		if err := rows.Scan(&replay); err != nil {
			return "", err
		}
		hasher.Write([]byte(replay))
		hasher.Write([]byte{0})
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return "uio:" + hex.EncodeToString(hasher.Sum(nil))[:32], nil
}

// prefixOwner returns the epoch whose segments a request rendered from epoch starts with. A fork's epoch stores no prefix of its own and replays its parent's segments, so it is owned by the parent's epoch. Any epoch that renders its own prefix, after a reset or a contract change, owns itself. An epoch can only inherit from an epoch recorded before it, so the walk always ends.
func prefixOwner(ctx context.Context, querier reader, epoch int64) (int64, error) {
	for {
		var parent sql.NullInt64
		if err := querier.QueryRowContext(ctx, `SELECT inherit_epoch_id FROM projection_epochs WHERE id=?`, epoch).Scan(&parent); err != nil {
			return 0, err
		}
		if !parent.Valid {
			return epoch, nil
		}
		epoch = parent.Int64
	}
}

// rebuildCause names the change that made admission start a new epoch, so a prompt cache miss after it can say what to avoid. When several fields changed, the broadest one is named: another provider also means another model and endpoint. A renderer change comes last, because it follows an upgrade of uio rather than a choice the user can avoid, so a model or endpoint switch made at the same time is the more useful explanation.
func rebuildCause(previous, next epochContract) string {
	switch {
	case previous.provider != next.provider:
		return core.RebuildProvider
	case previous.model != next.model:
		return core.RebuildModel
	case previous.protocol != next.protocol || previous.fingerprint != next.fingerprint:
		return core.RebuildEndpoint
	case previous.renderer != next.renderer:
		return core.RebuildRenderer
	}
	return ""
}
