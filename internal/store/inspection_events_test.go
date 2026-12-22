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
