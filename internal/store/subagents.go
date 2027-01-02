package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// Parent is the verified identity and budget of the run that launches a subagent: where it runs, who owns it and the limits its children share. The store rebuilds it from durable rows, never from what the launching process claims.
type Parent struct {
	Conversation string
	Run          string
	Call         string
	Role         core.RunRole
	// Model and Effort are the root run's starting choice for new subagents. Model is empty when the root recorded none, which refuses delegation.
	Model  string
	Effort string
	Scope  string
	Owner  procinfo.Identity
	// Deadline and MaxSteps are zero when the root run has no such limit.
	Deadline     int64
	Budget       int64
	MaxSubagents int
	MaxSteps     int
	// Tools is the root run's tool access, as its admission recorded it in the run row.
	Tools bool
}

// These queries run on every invocation or inside the write transaction of every subagent request and tool launch, so a test checks that their plans use an index and never scan events or tool_processes.
const (
	toolOwnersQuery = `SELECT conversation_id,run_id,call_id,supervisor_pid,supervisor_start_us FROM tool_processes WHERE boot_id=? AND state='authorized'`
	rootPolicyQuery = `SELECT r.conversation_id,r.id,r.role,r.owner_boot_id,r.owner_pid,r.owner_start_us,r.deadline_ms,r.subagent_token_limit,r.max_subagents,` + runSubagentModel + `,coalesce(r.subagent_effort,''),r.finished_at_ms,r.tools,r.max_steps
		FROM runs r
		JOIN leases l ON l.run_id=r.id AND l.conversation_id=r.conversation_id
		WHERE r.id=?`
	openRunQuery = `SELECT id,role,owner_start_us FROM runs WHERE owner_boot_id=? AND owner_pid=? AND finished_at_ms IS NULL ORDER BY rowid DESC LIMIT 1`
)

// rootPolicy reads a root run's delegation limits and verifies that the root is still active: its owner process runs, it has not finished and its deadline has not passed. Subagent admission and tool authorization rely on this check, so a dead root cannot keep spawning children.
func (store *Store) rootPolicy(ctx context.Context, querier reader, id string) (parent Parent, err error) {
	var finished, deadline, budget sql.NullInt64
	err = querier.QueryRowContext(ctx, rootPolicyQuery, id).Scan(&parent.Conversation, &parent.Run, &parent.Role, &parent.Owner.Boot, &parent.Owner.PID, &parent.Owner.Start, &deadline, &budget, &parent.MaxSubagents, &parent.Model, &parent.Effort, &finished, &parent.Tools, &parent.MaxSteps)
	if err != nil {
		return parent, err
	}
	if parent.Model == "" {
		return parent, errors.New("the root run recorded no model for new subagents")
	}
	parent.Deadline, parent.Budget = deadline.Int64, budget.Int64
	alive, operationErr := store.alive(parent.Owner)
	if operationErr != nil {
		return parent, operationErr
	}
	// The root process enforces its own deadline monotonically and releases its lease on completion; comparing a stored wall-clock deadline here would end a live root's children early when the wall clock jumps forward.
	if !alive || finished.Valid {
		return parent, errors.New("root run is no longer active")
	}
	if parent.Role != core.RolePrimary || parent.Budget <= 0 || parent.MaxSubagents <= 0 {
		return parent, errors.New("root budget metadata is missing or invalid")
	}
	return parent, nil
}

// OwnedRun is an unfinished run as its owner process recorded it.
type OwnedRun struct {
	ID    string
	Role  core.RunRole
	Start int64
}

// OpenRun returns the newest unfinished run owned by pid on this boot. Only durable runs count as agents; a supervisor has no run row and cannot add a delegation level.
func (store *Store) OpenRun(ctx context.Context, boot string, pid int) (OwnedRun, bool, error) {
	var run OwnedRun
	err := store.DB.QueryRowContext(ctx, openRunQuery, boot, pid).Scan(&run.ID, &run.Role, &run.Start)
	if errors.Is(err, sql.ErrNoRows) {
		return run, false, nil
	}
	return run, err == nil, err
}

// RunScope returns the conversation of a run and the scope its subagent names live in.
func (store *Store) RunScope(ctx context.Context, run string) (conversation, scope string, err error) {
	err = store.DB.QueryRowContext(ctx, `SELECT r.conversation_id,c.name_scope FROM runs r JOIN conversations c ON c.id=r.conversation_id WHERE r.id=?`, run).Scan(&conversation, &scope)
	return
}

// ToolOwner is an authorized tool supervisor process and the call it runs.
type ToolOwner struct {
	Conversation string
	Run          string
	Call         string
	PID          int
	Start        int64
}

// ToolOwners lists the authorized tool supervisors on this boot. A surviving tool can outlive its root process; it still identifies the run that launched it.
func (store *Store) ToolOwners(ctx context.Context, boot string) ([]ToolOwner, error) {
	return queryAll(ctx, store.DB, toolOwnersQuery, func(rows *sql.Rows) (ToolOwner, error) {
		var owner ToolOwner
		err := rows.Scan(&owner.Conversation, &owner.Run, &owner.Call, &owner.PID, &owner.Start)
		return owner, err
	}, boot)
}

// RootPolicy reads a live root run's delegation limits. It fails once the root finished, passed its deadline or lost its owner process.
func (store *Store) RootPolicy(ctx context.Context, run string) (Parent, error) {
	return store.rootPolicy(ctx, store.DB, run)
}

// RootAlive returns an error unless the root run is still active, using the same checks as RootPolicy.
func (store *Store) RootAlive(ctx context.Context, id string) error {
	_, err := store.rootPolicy(ctx, store.DB, id)
	return err
}

// scoped resolves a reference among the live conversations a parent scope owns: an exact ID, a unique ID prefix, or a name inside that scope.
func scoped(ctx context.Context, connection reader, reference, scope string) (Conversation, error) {
	if reference == "" {
		reference = scope
	}
	choices, err := queryAll(ctx, connection, `SELECT `+conversationColumns+` FROM conversations WHERE `+familyScope+` AND (id=?2 OR (length(?2)>=?3 AND substr(id,1,length(?2))=?2) OR name=?2) ORDER BY id=?2 DESC,substr(id,1,length(?2))=?2 DESC,id=?1 LIMIT 3`, func(rows *sql.Rows) (Conversation, error) { return scanConversation(rows) }, scope, reference, ShortIDLength)
	if err != nil {
		return Conversation{}, err
	}
	if len(choices) == 0 {
		return Conversation{}, sql.ErrNoRows
	}
	if len(choices) > 1 && choices[0].ID != reference && len(reference) >= ShortIDLength && strings.HasPrefix(choices[1].ID, reference) {
		return Conversation{}, errors.New("ambiguous conversation prefix")
	}
	return choices[0], nil
}

// SelectNested resolves or creates the conversation a subagent works in. The conversation must belong to the verified parent, and a missing name creates a nested conversation, so a subagent can never select or touch unrelated history.
func (store *Store) SelectNested(ctx context.Context, parent Parent, selection Selection) (conversation Conversation, err error) {
	err = store.transaction(ctx, func(connection *sql.Conn) error {
		policy, operationErr := store.rootPolicy(ctx, connection, parent.Run)
		if operationErr != nil {
			return operationErr
		}
		if policy.Role != core.RolePrimary || policy.Budget <= 0 || policy.MaxSubagents <= 0 {
			return errors.New("parent has no subagent budget")
		}
		if selection.Ref != "" {
			conversation, operationErr = scoped(ctx, connection, selection.Ref, parent.Conversation)
		} else if selection.Name != "" {
			conversation, operationErr = scanConversation(connection.QueryRowContext(ctx, `SELECT `+conversationColumns+` FROM conversations WHERE name_scope=? AND name=? AND deleted_at_ms IS NULL`, parent.Conversation, selection.Name))
		} else {
			operationErr = sql.ErrNoRows
		}
		if operationErr == nil {
			var parentID string
			if operationErr = connection.QueryRowContext(ctx, `SELECT coalesce(parent_id,'') FROM conversations WHERE id=?`, conversation.ID).Scan(&parentID); operationErr != nil {
				return operationErr
			}
			if conversation.Origin != "subagent" || parentID != parent.Conversation {
				return errors.New("subagent must select a conversation of its verified parent")
			}
			return nil
		}
		if !errors.Is(operationErr, sql.ErrNoRows) || selection.Ref != "" {
			return operationErr
		}
		if selection.Name != "" {
			if operationErr = validateName(ctx, connection, selection.Name); operationErr != nil {
				return operationErr
			}
		}
		id, operationErr := newID()
		if operationErr != nil {
			return operationErr
		}
		var name any
		if selection.Name != "" {
			name = selection.Name
		}
		_, operationErr = connection.ExecContext(ctx, `INSERT INTO conversations(id,name,name_scope,origin,parent_id,parent_run_id,parent_tool_call_id,created_at_ms,last_active_at_ms)
			VALUES (?,?,?,'subagent',?,?,?,?,?)`, id, name, parent.Conversation, parent.Conversation, parent.Run, parent.Call, now(), now())
		conversation = Conversation{ID: id, Name: selection.Name, Origin: "subagent", LastActive: now()}
		return operationErr
	})
	return
}

// Scoped resolves a reference inside a parent scope. Read-only commands can resolve scoped names this way without consulting shell attachments.
func (store *Store) Scoped(ctx context.Context, reference, scope string) (conversation Conversation, err error) {
	conversation, err = scoped(ctx, store.DB, reference, scope)
	return conversation, public(err)
}

// childTokenLimit checks a subagent being admitted against its root's verified policy and returns the fixed token cap the child runs under. The cap is the lower of the limit the child asked for and an equal share of what the pool has left over the free child places. What the pool has left subtracts the billed usage of finished children and the caps of unfinished ones, so the caps of running children can never add up to more than the pool. Concurrency is the number of unfinished children, so a child that died holds its place until recovery finishes its run.
func (store *Store) childTokenLimit(ctx context.Context, connection *sql.Conn, admission core.Admission) (int64, error) {
	policy, err := store.rootPolicy(ctx, connection, admission.RootRunID)
	if err != nil {
		return 0, &core.LimitError{Kind: core.LimitParent, Message: err.Error()}
	}
	if policy.Role != core.RolePrimary || admission.Tools && !policy.Tools ||
		policy.Deadline > 0 && (admission.DeadlineMS <= 0 || admission.DeadlineMS > policy.Deadline) ||
		admission.TokenLimit <= 0 || admission.TokenLimit > policy.Budget ||
		policy.MaxSteps > 0 && (admission.MaxSteps <= 0 || admission.MaxSteps > policy.MaxSteps) {
		return 0, errors.New("subagent settings exceed the verified root policy")
	}
	var origin, parent string
	if err = connection.QueryRowContext(ctx, `SELECT origin,coalesce(parent_id,'') FROM conversations WHERE id=?`, admission.Conversation).Scan(&origin, &parent); err != nil {
		return 0, err
	}
	if origin != "subagent" || parent != policy.Conversation {
		return 0, errors.New("child is outside verified root scope")
	}
	unfinished, spent, err := childSpending(ctx, connection, admission.RootRunID)
	if err != nil {
		return 0, err
	}
	if unfinished >= policy.MaxSubagents {
		return 0, &core.LimitError{Kind: "concurrency_limit", Message: fmt.Sprintf("subagent concurrency pool is full: at most %d at once; wait for one to finish", policy.MaxSubagents)}
	}
	share := (policy.Budget - spent) / int64(policy.MaxSubagents-unfinished)
	if share <= 0 {
		return 0, &core.LimitError{Kind: core.LimitTokens, Message: "shared subagent token budget is exhausted"}
	}
	return min(admission.TokenLimit, share), nil
}

// childSpending counts a root's unfinished children and what all its children take from the pool: the cap of an unfinished child, because it may still spend up to it, and the billed usage of a finished one. A finished child whose usage is unknown, such as one recovered after its process died mid-request, counts its whole cap, because what it billed cannot be known and its cap is the most it was allowed to spend.
func childSpending(ctx context.Context, connection *sql.Conn, root string) (unfinished int, spent int64, err error) {
	// childRun is the part of a child's run row that spending needs.
	type childRun struct {
		id       string
		limit    int64
		finished bool
	}
	children, err := queryAll(ctx, connection, `SELECT id,token_limit,finished_at_ms IS NOT NULL FROM runs WHERE root_run_id=?`, func(rows *sql.Rows) (childRun, error) {
		var child childRun
		err := rows.Scan(&child.id, &child.limit, &child.finished)
		return child, err
	}, root)
	if err != nil {
		return 0, 0, err
	}
	for _, child := range children {
		if !child.finished {
			unfinished++
			spent += child.limit
			continue
		}
		requests, err := runLedger(ctx, connection, child.id)
		if err != nil {
			return 0, 0, err
		}
		if usage, _ := LedgerTotals(requests); usage.Known() {
			spent += usage.Billed()
		} else {
			spent += child.limit
		}
	}
	return unfinished, spent, nil
}

// TokenLimit returns the billed-token cap stored on a run, or zero when it has none. A subagent learns its cap here, because admission fixes it inside the admitting transaction.
func (store *Store) TokenLimit(ctx context.Context, run string) (int64, error) {
	var limit sql.NullInt64
	err := store.DB.QueryRowContext(ctx, `SELECT token_limit FROM runs WHERE id=?`, run).Scan(&limit)
	return limit.Int64, err
}

// Children lists the unfinished child runs of a root run. Root finalization waits for child cleanup; parent tool cleanup has already stopped supported child owners.
func (store *Store) Children(ctx context.Context, run core.Run) ([]core.Run, error) {
	return queryAll(ctx, store.DB, `SELECT id,conversation_id FROM runs WHERE root_run_id=? AND finished_at_ms IS NULL`, func(rows *sql.Rows) (core.Run, error) {
		var child core.Run
		err := rows.Scan(&child.ID, &child.Conversation)
		return child, err
	}, run.ID)
}

// RecoverChild takes over the lease of a child whose owner process died and returns the unfinished run it found, so the caller can finalize it. It returns an empty run, after releasing the lease it took, when the child had no unfinished run.
func (store *Store) RecoverChild(ctx context.Context, child core.Run) (core.Run, error) {
	owner, err := store.self()
	if err != nil {
		return child, err
	}
	acquired, stale, err := store.Acquire(ctx, child.Conversation, owner)
	if err != nil {
		return child, err
	}
	if stale == nil {
		// Recovery can reclaim this lease if cleanup fails after the original error.
		_ = store.Release(ctx, acquired)
		return core.Run{}, nil
	}
	return *stale, nil
}

// TreeEvents returns the events of a conversation followed by those of every nested subagent conversation below it, with the set of nested conversation IDs, keeping each user message's settings_digest rather than expanding the shared settings snapshot.
func (store *Store) TreeEvents(ctx context.Context, id string) ([]core.Event, map[string]bool, error) {
	return store.TreeEventsWithSettings(ctx, id, false)
}

// TreeEventsWithSettings is TreeEvents with control over whether each user message expands its shared settings snapshot.
func (store *Store) TreeEventsWithSettings(ctx context.Context, id string, includeSettings bool) ([]core.Event, map[string]bool, error) {
	nested := map[string]bool{}
	var treeEvents []core.Event
	var err error
	if includeSettings {
		treeEvents, err = store.events(ctx, id)
	} else {
		treeEvents, err = store.rawEvents(ctx, id)
	}
	if err != nil {
		return nil, nil, err
	}
	children, err := queryAll(ctx, store.DB, `SELECT id FROM conversations WHERE origin='subagent' AND parent_id=? AND deleted_at_ms IS NULL ORDER BY created_at_ms,id`, scanString, id)
	if err != nil {
		return nil, nil, err
	}
	for _, child := range children {
		events, descendants, err := store.TreeEventsWithSettings(ctx, child, includeSettings)
		if err != nil {
			return nil, nil, err
		}
		nested[child] = true
		for id := range descendants {
			nested[id] = true
		}
		treeEvents = append(treeEvents, events...)
	}
	return treeEvents, nested, nil
}

// A fork inherits bounded events but its source and sibling forks are never selectable children.
const familyScope = `deleted_at_ms IS NULL AND (id=?1 OR (origin='subagent' AND parent_id=?1))`

// Family limits listings before resolving names or abbreviating identifiers.
func (store *Store) Family(ctx context.Context, scope string) ([]Conversation, error) {
	return queryAll(ctx, store.DB, `SELECT `+conversationColumns+` FROM conversations WHERE `+familyScope+` ORDER BY last_active_at_ms DESC,id DESC`, func(rows *sql.Rows) (Conversation, error) { return scanConversation(rows) }, scope)
}
