package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/buildinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/projection"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// rendererVersion is the projection renderer that new epochs record. Admission rebuilds an epoch recorded with any other version.
//
// It is a variable only so a test can run with another value and prove that no query or payload assumes a particular renderer.
var rendererVersion = buildinfo.Renderer

// BusyError reports that another live process holds the conversation's lease. PID is that process, or 0 when the holder is not known. Conversation and Run identify the locked conversation and its active run when one is admitted.
type BusyError struct {
	PID          int
	Conversation string
	Run          string
}

// Busy marks the error as a retryable "someone else is working" condition for callers that classify errors.
func (*BusyError) Busy() bool { return true }

// Error tells the user which conversation and run hold the lease and how to work around it.
func (busyError *BusyError) Error() string {
	switch {
	case busyError.Conversation != "" && busyError.Run != "":
		return fmt.Sprintf("conversation busy (conversation %s, run %s, owner PID %d); use a separate --name", busyError.Conversation, busyError.Run, busyError.PID)
	case busyError.Conversation != "":
		return fmt.Sprintf("conversation busy (conversation %s, owner PID %d); use a separate --name", busyError.Conversation, busyError.PID)
	default:
		return fmt.Sprintf("conversation busy (owner PID %d); use a separate --name", busyError.PID)
	}
}

// check verifies that the caller still owns the conversation. The lease token must match, a run must be the one the lease authorizes, and an epoch must belong to the conversation. Every protected write calls it first, so a process that lost its lease cannot write.
func check(ctx context.Context, connection *sql.Conn, run core.Run) error {
	var token string
	var leaseRun sql.NullString
	err := connection.QueryRowContext(ctx, `SELECT token,run_id FROM leases WHERE conversation_id=?`, run.Conversation).Scan(&token, &leaseRun)
	if err != nil || token != run.Token {
		return errors.New("lease token no longer owns conversation")
	}
	if run.ID != "" && (!leaseRun.Valid || leaseRun.String != run.ID) {
		return errors.New("lease does not authorize this run")
	}
	if run.Epoch != 0 {
		var conversation string
		if err := connection.QueryRowContext(ctx, `SELECT conversation_id FROM projection_epochs WHERE id=?`, run.Epoch).Scan(&conversation); err != nil || conversation != run.Conversation {
			return errors.New("projection epoch does not belong to conversation")
		}
	}
	return nil
}

// Acquire takes the conversation's lease for owner. When an earlier owner died, it removes that lease and returns the run the dead owner left unfinished as stale, so the caller can finalize it. A live owner makes it fail with BusyError.
func (store *Store) Acquire(ctx context.Context, id string, owner procinfo.Identity) (run core.Run, stale *core.Run, err error) {
	return store.acquire(ctx, id, owner, false)
}

// AcquireLive is Acquire for a conversation that must not be deleted. Selection happens before leasing, so admission must reject a tombstone created in that gap.
func (store *Store) AcquireLive(ctx context.Context, id string, owner procinfo.Identity) (core.Run, *core.Run, error) {
	return store.acquire(ctx, id, owner, true)
}

// acquire is the shared body of Acquire and AcquireLive. It runs in one transaction, so two processes cannot both take the lease.
func (store *Store) acquire(ctx context.Context, id string, owner procinfo.Identity, live bool) (run core.Run, stale *core.Run, err error) {
	run.Conversation = id
	run.Token, err = newID()
	if err != nil {
		return
	}
	err = store.transaction(ctx, func(connection *sql.Conn) error {
		var deleted sql.NullInt64
		if operationErr := connection.QueryRowContext(ctx, `SELECT deleted_at_ms FROM conversations WHERE id=?`, id).Scan(&deleted); operationErr != nil {
			return operationErr
		}
		if live && deleted.Valid {
			return sql.ErrNoRows
		}
		var boot, oldToken string
		var pid int
		var start int64
		var leaseRun sql.NullString
		operationErr := connection.QueryRowContext(ctx, `SELECT token,owner_boot_id,owner_pid,owner_start_us,run_id FROM leases WHERE conversation_id=?`, id).Scan(&oldToken, &boot, &pid, &start, &leaseRun)
		if operationErr == nil {
			alive, operationErr := store.alive(procinfo.Identity{Boot: boot, PID: pid, Start: start})
			if operationErr != nil {
				return fmt.Errorf("cannot verify lease owner PID %d: %w", pid, operationErr)
			}
			if alive {
				busyRun := leaseRun.String
				if !leaseRun.Valid {
					var openRun sql.NullString
					if scanErr := connection.QueryRowContext(ctx, `SELECT id FROM runs WHERE conversation_id=? AND finished_at_ms IS NULL ORDER BY rowid DESC LIMIT 1`, id).Scan(&openRun); scanErr == nil && openRun.Valid {
						busyRun = openRun.String
					}
				}
				return &BusyError{PID: pid, Conversation: id, Run: busyRun}
			}
			if leaseRun.Valid {
				staleRun := run
				staleRun.ID = leaseRun.String
				stale = &staleRun
			}
			if _, operationErr = connection.ExecContext(ctx, `DELETE FROM leases WHERE conversation_id=? AND token=?`, id, oldToken); operationErr != nil {
				return operationErr
			}
		} else if !errors.Is(operationErr, sql.ErrNoRows) {
			return operationErr
		}
		_, operationErr = connection.ExecContext(ctx, `INSERT INTO leases(conversation_id,token,run_id,owner_boot_id,owner_pid,owner_start_us,acquired_at_ms) VALUES (?,?,?,?,?,?,?)`, id, run.Token, nullableRun(stale), owner.Boot, owner.PID, owner.Start, now())
		return operationErr
	})
	return
}

// nullableRun converts an optional run to the value stored in a nullable run_id column.
func nullableRun(run *core.Run) any {
	if run == nil {
		return nil
	}
	return run.ID
}

// Release gives up the lease. It matches on the token, so a process whose lease was already taken over cannot delete the new owner's lease.
func (store *Store) Release(ctx context.Context, run core.Run) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		_, err := connection.ExecContext(ctx, `DELETE FROM leases WHERE conversation_id=? AND token=?`, run.Conversation, run.Token)
		return err
	})
}

// Lease is a conversation lease and the process that holds it.
type Lease struct {
	Conversation string
	Owner        procinfo.Identity
}

// Leases lists every lease with its owner, so recovery can find leases whose owner stopped.
func (store *Store) Leases(ctx context.Context) ([]Lease, error) {
	return queryAll(ctx, store.DB, `SELECT conversation_id,owner_boot_id,owner_pid,owner_start_us FROM leases`, func(rows *sql.Rows) (Lease, error) {
		var lease Lease
		err := rows.Scan(&lease.Conversation, &lease.Owner.Boot, &lease.Owner.PID, &lease.Owner.Start)
		return lease, err
	})
}

// eventKey returns the stable key of the event with the local number id.
func eventKey(ctx context.Context, querier reader, id int64) (string, error) {
	var key string
	err := querier.QueryRowContext(ctx, `SELECT key FROM events WHERE id=?`, id).Scan(&key)
	return key, err
}

// event appends an event to the conversation with a new random key. It leaves the conversation's age alone: recovery and cleanup write events too, and they must not extend the life of a conversation nobody uses. A user message has its heavy configuration evidence moved into the shared snapshot table first. It returns the event's local number.
func event(ctx context.Context, connection *sql.Conn, run core.Run, kind core.EventKind, call string, payload any) (int64, error) {
	var settings any
	if message, ok := payload.(Message); ok && kind == core.EventUserMessage {
		if err := saveMedia(ctx, connection, run.Conversation, messageMedia(message)); err != nil {
			return 0, err
		}
		stored, digest, err := persistMessageSettings(ctx, connection, message)
		if err != nil {
			return 0, err
		}
		payload, settings = stored, digest
	}
	// The schema does not list the kinds, so a newer uio can add one without rebuilding the table; this build writes only the kinds it knows.
	if !kind.Known() {
		return 0, &core.UnknownEventError{Kind: kind}
	}
	encoded, err := textutil.EncodeJSON(payload)
	if err != nil {
		return 0, err
	}
	var callID any
	if call != "" {
		callID = call
	}
	key, err := newID()
	if err != nil {
		return 0, err
	}
	result, err := connection.ExecContext(ctx, `INSERT INTO events(key,conversation_id,run_id,kind,call_id,created_at_ms,payload_json,settings_digest) VALUES (?,?,?,?,?,?,?,?)`, key, run.Conversation, run.ID, kind, callID, now(), textJSON(encoded), settings)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

// segment appends one rendered segment to an epoch, numbering it after the existing ones. eventID is the event the segment was rendered from, or 0 for the frozen prompt segments. A response that its event holds byte for byte is not stored again: the segment then stays empty, and ownSegments reads the event.
func segment(ctx context.Context, connection *sql.Conn, epoch, eventID int64, role core.SegmentRole, replay []byte) error {
	if !json.Valid(replay) {
		return errors.New("invalid replay JSON")
	}
	var source any
	if eventID != 0 {
		source = eventID
	}
	if eventID != 0 && role == core.SegmentAssistant {
		var payload []byte
		if err := connection.QueryRowContext(ctx, `SELECT payload_json FROM events WHERE id=?`, eventID).Scan(&payload); err != nil {
			return err
		}
		stored, err := payloadReplay(payload)
		if err != nil {
			return err
		}
		if string(stored) == textJSON(replay) {
			replay = nil
		}
	}
	_, err := connection.ExecContext(ctx, `INSERT INTO request_segments(epoch_id,ordinal,source_event_id,role,replay_json) SELECT ?,coalesce(max(ordinal)+1,0),?,?,? FROM request_segments WHERE epoch_id=?`, epoch, source, role, textJSON(replay), epoch)
	return err
}

// Message is the stored user message: the instruction as typed, the composed text sent to the model, the project context it starts with, attachments and the configuration evidence of the invocation.
type Message struct {
	LocalSettings *LocalSettings `json:"local_settings,omitempty"`
	Instruction   string         `json:"instruction"`
	Text          string         `json:"text"`
	// SharedContext is the length in bytes of the project context at the start of a first message, which conversations started in the same directory have in common. Zero for later messages.
	SharedContext int          `json:"shared_context_bytes,omitempty"`
	Attachments   []Attachment `json:"attachments,omitempty"`
	// AttachmentBoundary is the random text in the frames around this message's attachments, kept so replay renders the same bytes. Empty for a message without attachments.
	AttachmentBoundary string `json:"attachment_boundary,omitempty"`
	Cwd                string `json:"cwd"`
	// Keep discovery frozen without exposing manual-only entries in provider-visible text.
	Skills  []core.Skill `json:"skill_catalog,omitempty"`
	Context TurnContext  `json:"turn_context"`
	// Restores are the undos and redos of file changes that the model has not been told about. Admission reads them in the transaction that marks them as told, so two prompts cannot both report one, or both miss it.
	Restores []FileRestore `json:"file_restores,omitempty"`
	// RetryOf is the run whose prompt uio retry sent again, or empty for a new prompt.
	RetryOf string `json:"retry_of,omitempty"`
	// ProjectNotice, when set, is recorded as a notice event immediately before this user message so a fork moved with --here introduces its new project without rewriting the inherited prefix.
	ProjectNotice *core.Notice `json:"-"`
	// Render, when set, composes Text and SharedContext inside the admitting transaction, after the run's token limit is fixed. A subagent's cap depends on what its siblings hold at that moment, so text composed before admission could name a limit the child does not run under. It receives the message with the admitted limit in its settings.
	Render func(Message) (text string, shared int) `json:"-"`
}

// Attachment is one named file or piece of piped input added to a message: text, or an image or PDF that the model sees after the message text.
type Attachment struct {
	Name  string      `json:"name"`
	Text  string      `json:"text"`
	Media *core.Media `json:"media,omitempty"`
}

// Admit records a finished user message and starts its run. The caller composes the message text, either up front or through message.Render once the run's token limit is fixed; admission pins the working directory, freezes the prompt, records the admitted limit in the message's settings and renders the message into the current epoch, or into a new one when the replay contract changed.
func (store *Store) Admit(ctx context.Context, admission core.Admission, owner procinfo.Identity, message Message, tools bool) (run core.Run, err error) {
	if admission.Model == "" || admission.Protocol == "" {
		return admission.Run, errors.New("admission requires a resolved model and protocol")
	}
	admission.ID, err = newID()
	if err != nil {
		return admission.Run, err
	}
	admission.WorkDir = message.Cwd
	admission.Tools = tools
	if admission.Role == "" {
		admission.Role = core.RolePrimary
	}
	if message.LocalSettings != nil {
		message.LocalSettings.RunID = admission.ID
	}
	message.Context.Tools = tools
	err = store.transaction(ctx, func(connection *sql.Conn) error {
		// The lease does not name the run yet, so the check runs without its ID.
		unbound := admission.Run
		unbound.ID = ""
		if operationErr := check(ctx, connection, unbound); operationErr != nil {
			return operationErr
		}
		var prior sql.NullString
		if operationErr := connection.QueryRowContext(ctx, `SELECT run_id FROM leases WHERE conversation_id=?`, admission.Conversation).Scan(&prior); operationErr != nil {
			return operationErr
		}
		if prior.Valid {
			return errors.New("previous run must be finalized before admission")
		}
		first, operationErr := freezePrompt(ctx, connection, store.prompt, admission.Conversation)
		if operationErr != nil {
			return operationErr
		}
		workDirectory, operationErr := pinWorkingDirectory(ctx, connection, admission.Conversation, message.Cwd)
		if operationErr != nil {
			return operationErr
		}
		admission.WorkDir = workDirectory
		if admission.TokenLimit, operationErr = store.insertRun(ctx, connection, admission, owner, core.IntentTurn); operationErr != nil {
			return operationErr
		}
		message.Context.Settings.TokenBudget = admission.TokenLimit
		if message.Render != nil {
			if message.Restores, operationErr = pendingRestores(ctx, connection, admission.Conversation); operationErr != nil {
				return operationErr
			}
			message.Text, message.SharedContext = message.Render(message)
		}
		if first {
			if operationErr = recordContext(ctx, connection, admission.Conversation, message); operationErr != nil {
				return operationErr
			}
		}
		provider, model := splitModel(admission.Model)
		started := map[string]any{"cwd": message.Cwd, "provider": provider, "model": model, "effort": admission.Effort, "version": buildinfo.Version, "role": admission.Role, "root_run_id": admission.RootRunID, "max_steps": admission.MaxSteps, "allow_unknown_usage": admission.AllowUnknownUsage}
		if len(admission.Schema) > 0 {
			started["schema"] = admission.Schema
		}
		if message.RetryOf != "" {
			started["retry_of"] = message.RetryOf
		}
		if _, operationErr := event(ctx, connection, admission.Run, core.EventRunStarted, "", started); operationErr != nil {
			return operationErr
		}
		var notices []admittedNotice
		if message.ProjectNotice != nil {
			noticeID, operationErr := event(ctx, connection, admission.Run, core.EventNotice, "", *message.ProjectNotice)
			if operationErr != nil {
				return operationErr
			}
			notices = append(notices, admittedNotice{id: noticeID, notice: *message.ProjectNotice})
		}
		var queuedRefresh string
		refreshErr := connection.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=?`, instructionsRefreshKey(admission.Conversation)).Scan(&queuedRefresh)
		if refreshErr == nil {
			var refreshNotice core.Notice
			if operationErr := json.Unmarshal([]byte(queuedRefresh), &refreshNotice); operationErr != nil {
				return operationErr
			}
			refreshID, operationErr := event(ctx, connection, admission.Run, core.EventNotice, "", refreshNotice)
			if operationErr != nil {
				return operationErr
			}
			notices = append(notices, admittedNotice{id: refreshID, notice: refreshNotice})
			if _, operationErr = connection.ExecContext(ctx, `DELETE FROM meta WHERE key=?`, instructionsRefreshKey(admission.Conversation)); operationErr != nil {
				return operationErr
			}
		} else if !errors.Is(refreshErr, sql.ErrNoRows) {
			return refreshErr
		}
		userID, operationErr := event(ctx, connection, admission.Run, core.EventUserMessage, "", message)
		if operationErr != nil {
			return operationErr
		}
		if len(message.Restores) > 0 {
			if _, operationErr = connection.ExecContext(ctx, `UPDATE file_restores SET notified_event_id=? WHERE conversation_id=? AND notified_event_id IS NULL AND pending=0`, userID, admission.Conversation); operationErr != nil {
				return operationErr
			}
		}
		if admission.Epoch, admission.OmittedMedia, operationErr = admissionEpoch(ctx, connection, admission, notices, userID, message); operationErr != nil {
			return operationErr
		}
		if admission.CacheKey, operationErr = cacheKey(ctx, connection, admission.Epoch); operationErr != nil {
			return operationErr
		}
		return store.pause(ctx, "before_admission_commit")
	})
	return admission.Run, err
}

// pinWorkingDirectory returns the conversation's working directory. The first message pins it; later messages keep it.
func pinWorkingDirectory(ctx context.Context, connection *sql.Conn, conversation, currentDirectory string) (string, error) {
	var workDirectory sql.NullString
	if err := connection.QueryRowContext(ctx, `SELECT work_dir FROM conversations WHERE id=? AND deleted_at_ms IS NULL`, conversation).Scan(&workDirectory); err != nil {
		return "", err
	}
	if workDirectory.Valid {
		return workDirectory.String, nil
	}
	_, err := connection.ExecContext(ctx, `UPDATE conversations SET work_dir=? WHERE id=?`, currentDirectory, conversation)
	return currentDirectory, err
}

// recordContext stores the hash of the project context that opens a first message, from which the provider prompt cache key is derived. A project without instructions and skills has an empty context, which is hashed too, so the key stays the same when the history is rebuilt. The hash is never replaced, like the working directory it describes.
func recordContext(ctx context.Context, connection *sql.Conn, conversation string, message Message) error {
	if message.SharedContext < 0 || message.SharedContext > len(message.Text) {
		return nil
	}
	_, err := connection.ExecContext(ctx, `UPDATE conversations SET context_hash=? WHERE id=? AND context_hash IS NULL`, contextHash(message.Text[:message.SharedContext]), conversation)
	return err
}

// contextHash fingerprints project context text, so conversations that start with the same context share a prompt cache key.
func contextHash(text string) string {
	digest := sha256.Sum256([]byte(text))
	return hex.EncodeToString(digest[:])
}

// insertRun records the run, binds it to the lease and returns the token limit the run was admitted under. A subagent's token limit is replaced by the cap its root's pool grants it, decided in the same transaction that records the run, so two children admitted at once cannot both take the same tokens.
func (store *Store) insertRun(ctx context.Context, connection *sql.Conn, admission core.Admission, owner procinfo.Identity, intent core.RequestIntent) (int64, error) {
	if admission.Role == core.RoleSubagent {
		limit, err := store.childTokenLimit(ctx, connection, admission)
		if err != nil {
			return 0, err
		}
		admission.TokenLimit = limit
	}
	var deadline, budget, root, childBudget any
	if admission.DeadlineMS > 0 {
		deadline = admission.DeadlineMS
	}
	if admission.TokenLimit > 0 {
		budget = admission.TokenLimit
	}
	if admission.RootRunID != "" {
		root = admission.RootRunID
	}
	if admission.SubagentTokenLimit > 0 {
		childBudget = admission.SubagentTokenLimit
	}
	provider, model := splitModel(admission.Model)
	subagentProvider, subagentModel := splitModel(admission.SubagentModel)
	if _, err := connection.ExecContext(ctx, `INSERT INTO runs(id,conversation_id,role,owner_boot_id,owner_pid,owner_start_us,provider,model,effort,endpoint_host,
		deadline_ms,token_limit,subagent_provider,subagent_model,subagent_effort,root_run_id,subagent_token_limit,max_subagents,max_steps,tools,intent)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		admission.ID, admission.Conversation, admission.Role, owner.Boot, owner.PID, owner.Start, provider, model, admission.Effort, nullable(admission.EndpointHost),
		deadline, budget, subagentProvider, subagentModel, admission.SubagentEffort, root, childBudget,
		admission.MaxSubagents, admission.MaxSteps, admission.Tools, intent); err != nil {
		return 0, err
	}
	// Admitting a run is the only activity that extends a conversation's life, so cleanup measures age from the last time someone used it.
	if _, err := connection.ExecContext(ctx, `UPDATE conversations SET last_active_at_ms=? WHERE id=?`, now(), admission.Conversation); err != nil {
		return 0, err
	}
	_, err := connection.ExecContext(ctx, `UPDATE leases SET run_id=? WHERE conversation_id=? AND token=?`, admission.ID, admission.Conversation, admission.Token)
	return admission.TokenLimit, err
}

// admittedNotice pairs a notice event's row ID with its payload so admissionEpoch appends it right before the user message in the active epoch.
type admittedNotice struct {
	id     int64
	notice core.Notice
}

// admissionEpoch appends the user message to the latest epoch while its replay contract still holds. A changed model, endpoint or renderer version starts a new epoch rebuilt from history instead.
//
// An interrupted response does not start a new epoch. Its streamed text is already in the epoch as a notice (see Partial), and every protocol accepts the next message after it: live runs on Chat Completions, Responses (API key and subscription) and Anthropic Messages accepted the appended request at each interrupt point, with the earlier reasoning items and signed thinking blocks still in place. Appending keeps that reasoning and lets the next request read the whole interrupted request from the prompt cache, where a rebuild would read only the shared start. If a provider still refuses the replayed reasoning, the rejected_reasoning retry rebuilds once.
func admissionEpoch(ctx context.Context, connection *sql.Conn, admission core.Admission, notices []admittedNotice, userID int64, message Message) (int64, int, error) {
	run := admission.Run
	contract := admissionContract(admission)
	epoch, current, err := latestEpoch(ctx, connection, run.Conversation)
	if err != nil {
		return 0, 0, err
	}
	if epoch != 0 && current == contract {
		run.Epoch = epoch
		for _, item := range notices {
			if err = appendEvent(ctx, connection, run, item.id, core.EventNotice, item.notice); err != nil {
				return 0, 0, err
			}
		}
		return epoch, 0, appendEvent(ctx, connection, run, userID, core.EventUserMessage, message)
	}
	var reset int64
	if epoch != 0 {
		if reset, err = event(ctx, connection, run, core.EventProjectionReset, "", map[string]any{"reason": "model, endpoint or renderer replay contract changed", "cause": rebuildCause(current, contract)}); err != nil {
			return 0, 0, err
		}
	}
	prompt, err := frozenPrompt(ctx, connection, run.Conversation, contract, run.ToolsDeclared, run.ToolNamespace)
	if err != nil {
		return 0, 0, err
	}
	if epoch, err = newEpoch(ctx, connection, run.Conversation, epochSpecification{contract: contract, reset: reset, prompt: prompt}); err != nil {
		return 0, 0, err
	}
	omitted, err := rebuildFromHistory(ctx, connection, epoch, run.Conversation, contract, run.ToolsDeclared, run.OmitImages, run.OmitDocuments)
	return epoch, omitted, err
}

// AdmissionState reads what composing the next message depends on: the latest message, possibly inherited through a fork, and the pinned working directory ("" before the first message). The caller holds the conversation lease, so neither changes before admission.
func (store *Store) AdmissionState(ctx context.Context, conversation string) (*Message, string, error) {
	previous, err := lastMessage(ctx, store.DB, conversation, nil, false, map[string]bool{})
	if err != nil {
		return nil, "", err
	}
	var workDirectory sql.NullString
	err = store.DB.QueryRowContext(ctx, `SELECT work_dir FROM conversations WHERE id=?`, conversation).Scan(&workDirectory)
	return previous, workDirectory.String, err
}

// Projection returns the segments the next request of the run sends, in order. Every step of a run asks again, and a long history is megabytes, so the segments read for an epoch are kept and later calls read only the segments appended since. That is safe because an epoch's segments are only ever appended while it is the latest (a new epoch deletes the segments of the ones it supersedes, and purging removes whole conversations) and the run holds the conversation's lease, so no other process appends to the epoch meanwhile. A rebuilt history starts a new epoch and is read in full.
func (store *Store) Projection(ctx context.Context, run core.Run) ([]core.Segment, error) {
	store.projectionLock.Lock()
	defer store.projectionLock.Unlock()
	kept, ok := store.projections[run.Epoch]
	if !ok {
		inherited, err := inheritedSegments(ctx, store.DB, run.Epoch)
		if err != nil {
			return nil, err
		}
		kept = &keptProjection{conversation: run.Conversation}
		kept.add(inherited)
		// Epoch ids only grow, so an earlier epoch of the same conversation has been superseded and is never read again; keeping it would hold a second copy of the history for the rest of the process.
		for epoch, earlier := range store.projections {
			if earlier.conversation == run.Conversation && epoch < run.Epoch {
				delete(store.projections, epoch)
			}
		}
	}
	own, err := ownSegments(ctx, store.DB, run.Epoch, kept.own)
	if err != nil {
		return nil, err
	}
	kept.add(own)
	kept.own += int64(len(own))
	if store.projections == nil {
		store.projections = map[int64]*keptProjection{}
	}
	store.projections[run.Epoch] = kept
	// Callers may append to the list, so each gets its own; the segment bytes are shared and never changed.
	return slices.Clone(kept.segments), nil
}

// keptProjection is what Projection has read of one epoch.
type keptProjection struct {
	conversation string
	segments     []core.Segment
	// own counts the epoch's own segments among them, which is the ordinal of the next one to read.
	own int64
}

// add appends stored segments, numbering them by their place in the request.
func (kept *keptProjection) add(parts []storedSegment) {
	for _, part := range parts {
		kept.segments = append(kept.segments, core.Segment{Ordinal: len(kept.segments), Role: part.role, JSON: json.RawMessage(part.bytes), Event: part.source.Int64})
	}
}

// Assistant records a completed model turn: it settles the request, checks the declared calls against the replay bytes, appends the assistant_turn event and its replay segment, and registers each declared tool call. The returned turn carries the generated call IDs and the cache miss analysis.
func (store *Store) Assistant(ctx context.Context, run core.Run, turn core.Turn) (recorded core.Turn, err error) {
	if !json.Valid(turn.Raw) || !json.Valid(turn.Replay) {
		return turn, errors.New("malformed completed turn")
	}
	// The streamed record and replay blocks must agree with the declarations before any command can be authorized.
	if operationErr := projection.For(turn.Protocol).Validate(turn); operationErr != nil {
		return turn, operationErr
	}
	seen := map[string]bool{}
	for i := range turn.Calls {
		call := &turn.Calls[i]
		if call.ProviderID == "" || seen[call.ProviderID] {
			return turn, errors.New("duplicate or empty provider call ID")
		}
		seen[call.ProviderID] = true
		if !json.Valid(call.Arguments) {
			return turn, errors.New("turn declaration mismatch")
		}
		call.ID, err = newID()
		if err != nil {
			return turn, err
		}
	}
	err = store.transaction(ctx, func(connection *sql.Conn) error {
		if operationErr := check(ctx, connection, run); operationErr != nil {
			return operationErr
		}
		if operationErr := finishRequest(ctx, connection, run, turn, "completed"); operationErr != nil {
			return operationErr
		}
		var protocol core.Protocol
		if operationErr := connection.QueryRowContext(ctx, `SELECT protocol FROM projection_epochs WHERE id=?`, run.Epoch).Scan(&protocol); operationErr != nil {
			return operationErr
		}
		if protocol != turn.Protocol {
			return errors.New("turn protocol differs from epoch")
		}
		miss, cause, operationErr := cacheMiss(ctx, connection, run, turn.Usage)
		if operationErr != nil {
			return operationErr
		}
		turn.CacheMiss, turn.RebuildCause = miss, cause
		id, operationErr := event(ctx, connection, run, core.EventAssistantTurn, "", turn)
		if operationErr != nil {
			return operationErr
		}
		if run.RequestID != 0 {
			if _, operationErr = connection.ExecContext(ctx, `UPDATE provider_requests SET event_id=?,cache_miss_reason=?,rebuild_cause=? WHERE id=?`, id, nullable(miss), nullable(cause), run.RequestID); operationErr != nil {
				return operationErr
			}
		}
		for i, call := range turn.Calls {
			if _, operationErr = connection.ExecContext(ctx, `INSERT INTO tool_calls(conversation_id,run_id,call_id,assistant_event_id,ordinal) VALUES (?,?,?,?,?)`, run.Conversation, run.ID, call.ID, id, i); operationErr != nil {
				return operationErr
			}
		}
		return segment(ctx, connection, run.Epoch, id, core.SegmentAssistant, turn.Replay)
	})
	return turn, err
}

// Partial records the text of an interrupted response, so history shows what the user saw and the next request tells the model about it. The text is filtered the same way as stored command output.
func (store *Store) Partial(ctx context.Context, run core.Run, text string) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		_, err := recordEvent(ctx, connection, run, core.EventNotice, "", core.PartialNotice(textutil.Clean(text)))
		return err
	})
}

// Processes lists the tool supervisors of the run that cleanup must still stop or verify.
func (store *Store) Processes(ctx context.Context, run core.Run) ([]core.Process, error) {
	return queryAll(ctx, store.DB, `SELECT boot_id,supervisor_pid,supervisor_start_us,pgid FROM tool_processes WHERE conversation_id=? AND run_id=? AND state IN ('authorized','unverifiable')`, func(rows *sql.Rows) (core.Process, error) {
		var process core.Process
		err := rows.Scan(&process.Boot, &process.PID, &process.Start, &process.Group)
		return process, err
	}, run.Conversation, run.ID)
}

// CleanProcess records that a tool supervisor and its process group are gone.
func (store *Store) CleanProcess(ctx context.Context, run core.Run, process core.Process) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		_, err := connection.ExecContext(ctx, `UPDATE tool_processes SET state='cleaned',updated_at_ms=? WHERE conversation_id=? AND run_id=? AND supervisor_pid=? AND supervisor_start_us=?`, now(), run.Conversation, run.ID, process.PID, process.Start)
		return err
	})
}

// Finish ends the run in one transaction. Tools must be cleaned up first. Every declared call without a result gets one from what its commands recorded, commands the model has not seen are delivered in a late note, open requests are marked interrupted, and the run_finished event records how the run ended. Its usage stays in the request journal. The lease is released or kept for the next run, as the outcome says.
func (store *Store) Finish(ctx context.Context, run core.Run, outcome core.Outcome) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		var finished sql.NullInt64
		if err := connection.QueryRowContext(ctx, `SELECT finished_at_ms FROM runs WHERE id=? AND conversation_id=?`, run.ID, run.Conversation).Scan(&finished); err != nil {
			return err
		}
		if finished.Valid {
			return nil
		}
		var active int
		if err := connection.QueryRowContext(ctx, `SELECT count(*) FROM tool_processes WHERE conversation_id=? AND run_id=? AND state IN ('authorized','unverifiable')`, run.Conversation, run.ID).Scan(&active); err != nil {
			return err
		}
		if active > 0 {
			return errors.New("tracked tools still require cleanup")
		}
		// Only the command statuses of each result are read, not its output, so finishing stays cheap for runs with many large results.
		type declared struct {
			id        string
			hasResult bool
			listed    sql.NullString
			started   bool
		}
		calls, err := queryAll(ctx, connection, `SELECT t.call_id,e.id IS NOT NULL,json_extract(e.payload_json,'$.commands'),EXISTS(SELECT 1
			FROM tool_processes p
			WHERE p.conversation_id=t.conversation_id AND p.run_id=t.run_id AND p.call_id=t.call_id)
			FROM tool_calls t
			LEFT JOIN events e ON e.conversation_id=t.conversation_id AND e.run_id=t.run_id AND e.call_id=t.call_id AND e.kind='tool_result'
			WHERE t.conversation_id=? AND t.run_id=?
			ORDER BY t.assistant_event_id,t.ordinal`, func(rows *sql.Rows) (declared, error) {
			var entry declared
			err := rows.Scan(&entry.id, &entry.hasResult, &entry.listed, &entry.started)
			return entry, err
		}, run.Conversation, run.ID)
		if err != nil {
			return err
		}
		if run.Epoch == 0 {
			err = connection.QueryRowContext(ctx, `SELECT id,protocol FROM projection_epochs WHERE conversation_id=? ORDER BY id DESC LIMIT 1`, run.Conversation).Scan(&run.Epoch, &run.Protocol)
			if err != nil {
				return err
			}
		}
		// A call without a result gets one now, from what its commands recorded. Commands of delivered calls that the model has not seen follow in one note, after the results, as they would have before the next request.
		var late []core.Delivery
		for _, entry := range calls {
			if entry.hasResult && !strings.Contains(entry.listed.String, `"running":true`) {
				continue
			}
			if outcome.Interrupted == nil {
				return errors.New("unrecorded tool calls require an interruption policy")
			}
			delivery, missing, err := undelivered(ctx, connection, run, entry.id, entry.hasResult, entry.listed, outcome.Interrupted)
			if err != nil {
				return err
			}
			switch {
			case entry.hasResult && missing:
				late = append(late, delivery)
			case !entry.hasResult && missing:
				if err = deliverResult(ctx, connection, run, delivery); err != nil {
					return err
				}
			case !entry.hasResult:
				// Arguments without a command list cannot be labeled; the call still needs a result before the run may finish.
				if err = recordResult(ctx, connection, run, core.ToolResultEvent{CallID: entry.id, ProviderID: delivery.Call.ProviderID, Result: outcome.Interrupted(entry.started)}); err != nil {
					return err
				}
			}
		}
		if len(late) > 0 {
			if err = deliverLate(ctx, connection, run, late); err != nil {
				return err
			}
		}
		if outcome.Recovered {
			if _, err = recordEvent(ctx, connection, run, core.EventNotice, "", core.RecoveredNotice()); err != nil {
				return err
			}
		}
		if err = recoverRequests(ctx, connection, run); err != nil {
			return err
		}
		payload := map[string]any{"status": outcome.Status, "cause": outcome.Cause, "message": outcome.Message}
		if outcome.CheckResults != nil {
			payload["check_results"] = outcome.CheckResults
		}
		if len(outcome.HookResults) > 0 {
			payload["hook_results"] = outcome.HookResults
		}
		if outcome.Check != nil {
			payload["check"] = outcome.Check
		}
		if _, err = event(ctx, connection, run, core.EventRunFinished, "", payload); err != nil {
			return err
		}
		if _, err = connection.ExecContext(ctx, `UPDATE runs SET finished_at_ms=?,status=?,cause=? WHERE id=?`, now(), outcome.Status, nullable(string(outcome.Cause)), run.ID); err != nil {
			return err
		}
		// A request the run never took must not outlive it.
		if _, err = connection.ExecContext(ctx, `DELETE FROM compaction_requests WHERE run_id=?`, run.ID); err != nil {
			return err
		}
		if outcome.Release {
			_, err = connection.ExecContext(ctx, `DELETE FROM leases WHERE conversation_id=? AND token=?`, run.Conversation, run.Token)
		} else {
			_, err = connection.ExecContext(ctx, `UPDATE leases SET run_id=NULL WHERE conversation_id=? AND token=?`, run.Conversation, run.Token)
		}
		return err
	})
}

// Unverifiable records that a tool supervisor could not be proven gone. It still counts as tracked, so the run cannot finish until the process is resolved.
func (store *Store) Unverifiable(ctx context.Context, run core.Run, process core.Process) error {
	return store.transaction(ctx, func(connection *sql.Conn) error {
		if err := check(ctx, connection, run); err != nil {
			return err
		}
		_, err := connection.ExecContext(ctx, `UPDATE tool_processes SET state='unverifiable',updated_at_ms=? WHERE conversation_id=? AND run_id=? AND supervisor_pid=? AND supervisor_start_us=?`, now(), run.Conversation, run.ID, process.PID, process.Start)
		return err
	})
}

// declaredCall reads one declared tool call of the run back from the assistant turn that declared it.
func declaredCall(ctx context.Context, connection *sql.Conn, run core.Run, id string) (core.Call, error) {
	var payload string
	err := connection.QueryRowContext(ctx, `SELECT e.payload_json FROM tool_calls t JOIN events e ON e.id=t.assistant_event_id WHERE t.conversation_id=? AND t.run_id=? AND t.call_id=?`, run.Conversation, run.ID, id).Scan(&payload)
	if err != nil {
		return core.Call{}, err
	}
	var turn core.Turn
	if err = json.Unmarshal([]byte(payload), &turn); err != nil {
		return core.Call{}, err
	}
	for _, call := range turn.Calls {
		if call.ID == id {
			return call, nil
		}
	}
	return core.Call{}, errors.New("call declaration payload is inconsistent")
}
