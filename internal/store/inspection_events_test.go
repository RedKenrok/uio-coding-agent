package store

import (
	"context"
	"errors"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestInspectionScope keeps private prefix collisions, deleted children and siblings out of every reference branch.
func TestInspectionScope(t *testing.T) {
	store, conversation, _ := setup(t)
	ctx := context.Background()
	_, err := store.DB.Exec(`INSERT INTO conversations(id,origin,parent_id,name_scope,name,created_at_ms,last_active_at_ms,deleted_at_ms) VALUES
	('shared-child','subagent',?1,?1,'worker',1,1,NULL),('shared-other','new',NULL,'','other',1,1,NULL),
	('shared-deleted','subagent',?1,?1,'removed',1,1,1),('shared-fork','fork',?1,'','branch',1,1,NULL),
	('shared-sibling','subagent','shared-other','shared-other','worker',1,1,NULL)`, conversation.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"shared", "shared-child", "worker"} {
		if got, err := store.Scoped(ctx, ref, conversation.ID); err != nil || got.ID != "shared-child" {
			t.Fatal(ref, got, err)
		}
	}
	for _, ref := range []string{"shared-other", "shared-deleted", "shared-fork", "shared-sibling", "other", "removed", "branch", "missing"} {
		if _, err := store.Scoped(ctx, ref, conversation.ID); !errors.Is(err, ErrNotFound) {
			t.Fatal(ref, err)
		}
	}
	if family, err := store.Family(ctx, conversation.ID); err != nil || len(family) != 2 {
		t.Fatal(family, err)
	}
}

// TestSubagentInspectionParent protects the scope of a subagent's inspection: its own run and conversation with its own limits, without a child budget, and nothing once the run finished.
func TestSubagentInspectionParent(t *testing.T) {
	store, _, parent := budgetRoot(t, 100, 2)
	ctx := context.Background()
	child := budgetChild(t, store, parent, "one")
	var steps int
	var tokens int64
	if err := store.DB.QueryRow(`SELECT max_steps,token_limit FROM runs WHERE id=?`, child.ID).Scan(&steps, &tokens); err != nil {
		t.Fatal(err)
	}
	own, err := store.InspectionParent(ctx, &Parent{Run: child.ID, Role: core.RoleSubagent, Conversation: child.Conversation, Scope: parent.Conversation})
	if err != nil || own.Run != child.ID || own.Scope != child.Conversation || own.MaxSteps != steps || own.Budget != 0 || own.MaxSubagents != 0 {
		t.Fatal(own, err)
	}
	budget, err := store.CurrentBudget(ctx, *own)
	if err != nil || budget.StepsLeft == nil || *budget.StepsLeft != steps || budget.TokenLimit == nil || *budget.TokenLimit != tokens || budget.ChildBudget != nil {
		t.Fatal(budget, err)
	}
	if _, err = store.Scoped(ctx, parent.Conversation, own.Scope); !errors.Is(err, ErrNotFound) {
		t.Fatal("a subagent reached its parent's conversation", err)
	}
}

// TestRequestCompaction protects the hand-off of an agent's own summary: only a call of an active run can ask, a second request replaces the first, the run takes it once with the turn that asked, and a request it never took goes when the run finishes.
func TestRequestCompaction(t *testing.T) {
	store, root, parent := budgetRoot(t, 100, 2)
	ctx := context.Background()
	if err := store.RequestCompaction(ctx, parent, "early"); err == nil {
		t.Fatal("a request without a running call was accepted")
	}
	answer := turn("wire")
	answer.Usage = core.Usage{Input: 20, Output: 5}
	var err error
	if root.RequestID, _, err = store.BeginRequestAttempt(ctx, root, 1); err != nil {
		t.Fatal(err)
	}
	recorded, err := store.Assistant(ctx, root, answer)
	if err != nil {
		t.Fatal(err)
	}
	parent.Call = recorded.Calls[0].ID
	if _, found, err := store.TakeCompaction(ctx, root); err != nil || found {
		t.Fatal(found, err)
	}
	for _, summary := range []string{"first", "second"} {
		if err := store.RequestCompaction(ctx, parent, summary); err != nil {
			t.Fatal(err)
		}
	}
	var asked int64
	if err = store.DB.QueryRow(`SELECT max(id) FROM events WHERE run_id=? AND kind='assistant_turn'`, root.ID).Scan(&asked); err != nil {
		t.Fatal(err)
	}
	request, found, err := store.TakeCompaction(ctx, root)
	if err != nil || !found || request.Summary != "second" || request.Turn != asked {
		t.Fatal(request, found, err)
	}
	if _, found, err = store.TakeCompaction(ctx, root); err != nil || found {
		t.Fatal("the request was taken twice", err)
	}
	if err = store.RequestCompaction(ctx, parent, "never taken"); err != nil {
		t.Fatal(err)
	}
	if err = store.Finish(ctx, root, core.Outcome{Status: core.StatusCompleted, Interrupted: func(bool) core.Result { return core.Result{Status: "interrupted"} }}); err != nil {
		t.Fatal(err)
	}
	var left int
	if err = store.DB.QueryRow(`SELECT count(*) FROM compaction_requests`).Scan(&left); err != nil || left != 0 {
		t.Fatal(left, err)
	}
	if err = store.RequestCompaction(ctx, parent, "late"); err == nil {
		t.Fatal("a finished run accepted a request")
	}
}

// TestCurrentBudget distinguishes unsettled billing from a free request and counts child reservations only against the child pool.
func TestCurrentBudget(t *testing.T) {
	store, root, parent := budgetRoot(t, 100, 2)
	ctx := context.Background()
	budgetChild(t, store, parent, "one")
	if _, err := store.DB.Exec(`UPDATE runs SET token_limit=90 WHERE id=?`, root.ID); err != nil {
		t.Fatal(err)
	}
	var err error
	root.RequestID, _, err = store.BeginRequestAttempt(ctx, root, 1)
	if err != nil {
		t.Fatal(err)
	}
	budget, err := store.CurrentBudget(ctx, parent)
	if err != nil || budget.Pending != 1 || budget.Billed != nil || budget.TokensLeft != nil || budget.Slots != 1 || budget.ChildLeft != 50 {
		t.Fatal(budget, err)
	}
	answer := turn()
	cached := int64(10)
	answer.Usage = core.Usage{Input: 20, Output: 5, Cached: &cached}
	if _, err = store.Assistant(ctx, root, answer); err != nil {
		t.Fatal(err)
	}
	budget, err = store.CurrentBudget(ctx, parent)
	if err != nil || budget.Pending != 0 || budget.Billed == nil || *budget.Billed != 15 || budget.TokensLeft == nil || *budget.TokensLeft != 75 || budget.ChildLeft != 50 || budget.Steps != 1 {
		t.Fatal(budget, err)
	}
}
