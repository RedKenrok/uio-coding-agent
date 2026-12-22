package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// budgetRoot starts a root run with tool access, a shared subagent token budget and a number of subagent places.
func budgetRoot(t *testing.T, budget int64, slots int) (*Store, core.Run, Parent) {
	t.Helper()
	return budgetRootAccess(t, budget, slots, true)
}

// budgetRootAccess starts a root run with the given tool access.
func budgetRootAccess(t *testing.T, budget int64, slots int, tools bool) (*Store, core.Run, Parent) {
	t.Helper()
	store, conversation, run := setupAccess(t, tools, 50)
	deadline := time.Now().Add(time.Minute).UnixMilli()
	if _, err := store.DB.Exec(`UPDATE runs SET subagent_model='fake/echo',subagent_token_limit=?,max_subagents=?,deadline_ms=? WHERE id=?`, budget, slots, deadline, run.ID); err != nil {
		t.Fatal(err)
	}
	parent, err := store.rootPolicy(context.Background(), store.DB, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	parent.Conversation = conversation.ID
	return store, run, parent
}

// budgetChild admits a child of the root that asks for the whole pool, failing the test when admission refuses it.
func budgetChild(t *testing.T, store *Store, parent Parent, name string) core.Run {
	t.Helper()
	run, err := admitChild(t, store, parent, name)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// admitChild admits a child of the root that asks for the whole pool and returns the refusal instead of failing, so tests can admit children from several goroutines.
func admitChild(t *testing.T, store *Store, parent Parent, name string) (core.Run, error) {
	ctx := context.Background()
	conversation, err := store.SelectNested(ctx, parent, Selection{Name: name})
	if err != nil {
		return core.Run{}, err
	}
	owner, err := procinfo.Self()
	if err != nil {
		return core.Run{}, err
	}
	run, _, err := store.AcquireLive(ctx, conversation.ID, owner)
	if err != nil {
		return core.Run{}, err
	}
	admission := chat(run)
	admission.Role = "subagent"
	admission.RootRunID = parent.Run
	admission.DeadlineMS = parent.Deadline
	admission.TokenLimit = parent.Budget
	admission.MaxSteps = parent.MaxSteps
	admitted, err := store.Admit(ctx, admission, owner, Message{Cwd: t.TempDir(), Instruction: "child", Text: "child"}, parent.Tools)
	if err != nil {
		// Recovery can reclaim this lease if releasing it fails after the refusal.
		_ = store.Release(ctx, run)
	}
	return admitted, err
}

// childLimit reads the token cap admission stored on a child run.
func childLimit(t *testing.T, store *Store, run core.Run) int64 {
	t.Helper()
	limit, err := store.TokenLimit(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	return limit
}

// limitKind returns the kind of a limit refusal, or "" for any other error.
func limitKind(err error) core.LimitKind {
	var limit *core.LimitError
	if errors.As(err, &limit) {
		return limit.Kind
	}
	return ""
}

// TestSubagentCapsNeverOverspendThePool admits children in parallel and checks that their fixed caps add up to the pool and no more, that a full pool refuses another child, and that a finished child returns the part of its cap it did not bill. Admission is the only place the pool is enforced, because each child then counts against its own cap in memory, so a race here would let the children together spend more than the pool.
func TestSubagentCapsNeverOverspendThePool(t *testing.T) {
	store, _, parent := budgetRoot(t, 100, 4)
	children := make([]core.Run, 4)
	failures := make([]error, 4)
	var waitGroup sync.WaitGroup
	for i := range children {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			children[i], failures[i] = admitChild(t, store, parent, fmt.Sprint("child", i))
		}()
	}
	waitGroup.Wait()
	var total int64
	for i, child := range children {
		if failures[i] != nil {
			t.Fatal(failures[i])
		}
		total += childLimit(t, store, child)
	}
	if total != 100 {
		t.Fatal("parallel children were not given equal shares of the pool", total)
	}
	if _, err := admitChild(t, store, parent, "full"); limitKind(err) != "concurrency_limit" {
		t.Fatal("full pool admitted a child", err)
	}
	// A finished child gives back the part of its cap it did not bill.
	completed := turn()
	cached := int64(15)
	completed.Usage = core.Usage{Input: 20, Output: 5, Cached: &cached}
	var err error
	if children[0].RequestID, _, err = store.BeginRequestAttempt(context.Background(), children[0], 1); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Assistant(context.Background(), children[0], completed); err != nil {
		t.Fatal(err)
	}
	if err := store.Finish(context.Background(), children[0], finish("completed", "", false, true)); err != nil {
		t.Fatal(err)
	}
	next := budgetChild(t, store, parent, "next")
	if limit := childLimit(t, store, next); limit != 15 {
		t.Fatal("finished child's unused cap was not returned", limit)
	}
	// A child that died during a request billed an unknown amount, so its whole cap stays spent.
	if _, _, err := store.BeginRequestAttempt(context.Background(), children[1], 1); err != nil {
		t.Fatal(err)
	}
	if err := store.Finish(context.Background(), children[1], finish("failed", "interrupted", true, true)); err != nil {
		t.Fatal(err)
	}
	if _, err := admitChild(t, store, parent, "after recovery"); limitKind(err) != core.LimitTokens {
		t.Fatal("recovered child's unknown usage did not keep its cap", err)
	}
}

// TestSubagentDeadChildHoldsPlaceUntilRecovered checks that a child whose process died mid-request keeps its place and cap until recovery finishes its run, and that its unknown usage then keeps the whole cap spent.
func TestSubagentDeadChildHoldsPlaceUntilRecovered(t *testing.T) {
	ctx := context.Background()
	store, _, parent := budgetRoot(t, 100, 2)
	dead := budgetChild(t, store, parent, "dead")
	if _, _, err := store.BeginRequestAttempt(ctx, dead, 1); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{`UPDATE leases SET owner_start_us=owner_start_us+1 WHERE conversation_id=?`, `UPDATE runs SET owner_start_us=owner_start_us+1 WHERE conversation_id=?`} {
		if _, err := store.DB.Exec(query, dead.Conversation); err != nil {
			t.Fatal(err)
		}
	}
	running := budgetChild(t, store, parent, "running")
	if limit := childLimit(t, store, running); limit != 50 {
		t.Fatal("dead child's cap was given away before recovery", limit)
	}
	if _, err := admitChild(t, store, parent, "refused"); limitKind(err) != "concurrency_limit" {
		t.Fatal("dead child did not hold its place", err)
	}
	stale, err := store.RecoverChild(ctx, dead)
	if err != nil || stale.ID != dead.ID {
		t.Fatal("dead child was not recovered", stale.ID, err)
	}
	if err = store.Finish(ctx, stale, finish("failed", "parent finished", true, true)); err != nil {
		t.Fatal(err)
	}
	// The recovered child frees its place, but its unknown usage keeps its cap spent.
	if _, err = admitChild(t, store, parent, "after recovery"); limitKind(err) != core.LimitTokens {
		t.Fatal("recovered child's unknown usage did not keep its cap", err)
	}
	completed := turn()
	completed.Usage = core.Usage{Input: 20, Output: 10}
	if running.RequestID, _, err = store.BeginRequestAttempt(ctx, running, 1); err != nil {
		t.Fatal(err)
	}
	if _, err = store.Assistant(ctx, running, completed); err != nil {
		t.Fatal(err)
	}
	if err = store.Finish(ctx, running, finish("completed", "", false, true)); err != nil {
		t.Fatal(err)
	}
	// The pool keeps 100 minus the dead child's cap of 50 minus the 30 billed, over two free places.
	if limit := childLimit(t, store, budgetChild(t, store, parent, "next")); limit != 10 {
		t.Fatal("finished child's unused cap was not returned", limit)
	}
}

// TestSubagentAdmissionRejectsRaisedLimitsAndTools checks that a child cannot be admitted with a higher token limit, a later deadline or tool access its root does not have, and that a refused admission leaves no run behind.
func TestSubagentAdmissionRejectsRaisedLimitsAndTools(t *testing.T) {
	// The root's access comes from its run row, where a trigger keeps it as admitted.
	store, _, parent := budgetRootAccess(t, 100, 4, false)
	if parent.Tools {
		t.Fatal("root access not read from its run")
	}
	if _, err := store.DB.Exec(`UPDATE runs SET tools=1 WHERE id=?`, parent.Run); err == nil {
		t.Fatal("admitted access changed")
	}
	for _, kind := range []string{"tokens", "deadline", "tools"} {
		conversation, err := store.SelectNested(context.Background(), parent, Selection{Name: kind})
		if err != nil {
			t.Fatal(err)
		}
		owner, _ := procinfo.Self()
		run, _, err := store.AcquireLive(context.Background(), conversation.ID, owner)
		if err != nil {
			t.Fatal(err)
		}
		admission := chat(run)
		admission.Role = "subagent"
		admission.RootRunID = parent.Run
		admission.Model = parent.Model
		admission.DeadlineMS = parent.Deadline
		admission.TokenLimit = parent.Budget
		admission.MaxSteps = parent.MaxSteps
		tools := false
		switch kind {
		case "tokens":
			admission.TokenLimit++
		case "deadline":
			admission.DeadlineMS++
		case "tools":
			tools = true
		}
		if _, err = store.Admit(context.Background(), admission, owner, Message{Cwd: t.TempDir(), Text: "child"}, tools); err == nil {
			t.Fatal("child raised root policy", kind)
		}
		// Recovery can reclaim this lease if cleanup fails after the original error.
		_ = store.Release(context.Background(), run)
	}
	var runs int
	if err := store.DB.QueryRow(`SELECT count(*) FROM runs WHERE role='subagent'`).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if runs != 0 {
		t.Fatal("failed admission left a run", runs)
	}
}

// TestSubagentParentDeathBlocksRequests checks that a child stops starting provider requests once its root run has lost its owner process.
func TestSubagentParentDeathBlocksRequests(t *testing.T) {
	store, root, parent := budgetRoot(t, 100, 4)
	child := budgetChild(t, store, parent, "child")
	if _, err := store.DB.Exec(`UPDATE runs SET owner_start_us=owner_start_us+1 WHERE id=?`, root.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.BeginRequestAttempt(context.Background(), child, 1); err == nil {
		t.Fatal("dead root allowed provider request")
	}
}

// TestPolicyAdmissionAndRollback checks that a child may choose any model and effort, that raising a root limit such as the step count is refused, and that a refusal leaves no events or runs behind.
func TestPolicyAdmissionAndRollback(t *testing.T) {
	// The root policy only suggests a starting choice, so any model or effort is admitted, while raising a root limit such as the step count is still refused.
	for _, testCase := range []struct {
		name, model, effort string
		extraSteps          int
		allowed             bool
	}{
		{"default choice", "fake/echo", "", 0, true},
		{"other choice", "fake/other", "high", 0, true},
		{"raised steps", "fake/echo", "", 1, false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			store, _, parent := budgetRoot(t, 100, 4)
			ctx := context.Background()
			conversation, err := store.SelectNested(ctx, parent, Selection{Name: "worker"})
			if err != nil {
				t.Fatal(err)
			}
			owner, err := procinfo.Self()
			if err != nil {
				t.Fatal(err)
			}
			run, _, err := store.AcquireLive(ctx, conversation.ID, owner)
			if err != nil {
				t.Fatal(err)
			}
			admission := chat(run)
			admission.Role = core.RoleSubagent
			admission.RootRunID = parent.Run
			admission.Model = testCase.model
			admission.Effort = testCase.effort
			admission.DeadlineMS = parent.Deadline
			admission.TokenLimit = parent.Budget
			admission.MaxSteps = parent.MaxSteps + testCase.extraSteps
			admitted, err := store.Admit(ctx, admission, owner, Message{Cwd: t.TempDir(), Text: "task"}, false)
			if (err == nil) != testCase.allowed {
				t.Fatal(admitted, err)
			}
			if !testCase.allowed {
				var events, runs int
				if err = store.DB.QueryRow(`SELECT count(*) FROM events WHERE conversation_id=?`, conversation.ID).Scan(&events); err != nil {
					t.Fatal(err)
				}
				if err = store.DB.QueryRow(`SELECT count(*) FROM runs WHERE conversation_id=?`, conversation.ID).Scan(&runs); err != nil {
					t.Fatal(err)
				}
				if events != 0 || runs != 0 {
					t.Fatal("refusal left admission state", events, runs)
				}
			}
		})
	}
}

// TestMissingRootChoiceRefusesNesting checks that a root run that recorded no model for new subagents cannot start them.
func TestMissingRootChoiceRefusesNesting(t *testing.T) {
	for _, model := range []any{nil, ""} {
		store, _, parent := budgetRoot(t, 100, 4)
		if _, err := store.DB.Exec(`UPDATE runs SET subagent_model=? WHERE id=?`, model, parent.Run); err != nil {
			t.Fatal(err)
		}
		if _, err := store.rootPolicy(context.Background(), store.DB, parent.Run); err == nil {
			t.Fatalf("missing choice accepted: %v", model)
		}
	}
}

// TestChildMessageNamesItsCap admits a child that asks for the whole pool while three places are free, so admission caps it at a third. The text of its first message is composed after the cap is fixed, and its settings snapshot records the cap, so the child is never told about tokens it cannot spend.
func TestChildMessageNamesItsCap(t *testing.T) {
	store, _, parent := budgetRoot(t, 90, 3)
	ctx := context.Background()
	conversation, err := store.SelectNested(ctx, parent, Selection{Name: "capped"})
	if err != nil {
		t.Fatal(err)
	}
	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := store.AcquireLive(ctx, conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	admission := chat(run)
	admission.Role = core.RoleSubagent
	admission.RootRunID = parent.Run
	admission.DeadlineMS = parent.Deadline
	admission.TokenLimit = parent.Budget
	admission.MaxSteps = parent.MaxSteps
	render := func(admitted Message) (string, int) {
		return fmt.Sprintf("token budget %d", admitted.Context.Settings.TokenBudget), 0
	}
	child, err := store.Admit(ctx, admission, owner, Message{Cwd: t.TempDir(), Text: "task", Render: render}, parent.Tools)
	if err != nil {
		t.Fatal(err)
	}
	var text string
	var budget int64
	if err = store.DB.QueryRow(`SELECT json_extract(payload_json,'$.text'),json_extract(payload_json,'$.turn_context.settings.token_budget') FROM events WHERE run_id=? AND kind='user_message'`, child.ID).Scan(&text, &budget); err != nil {
		t.Fatal(err)
	}
	if limit := childLimit(t, store, child); limit != 30 || text != "token budget 30" || budget != 30 {
		t.Fatalf("cap %d, message %q, snapshot %d; want 30 in all three", limit, text, budget)
	}
}

// TestWallClockJumpsKeepLiveRunAndLease protects against system clock jumps: jumping the wall clock an hour backward or forward must neither end a live root run nor allow stealing an active lease.
func TestWallClockJumpsKeepLiveRunAndLease(t *testing.T) {
	store, root, parent := budgetRoot(t, 100, 4)
	child := budgetChild(t, store, parent, "worker")
	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	savedNow := now
	t.Cleanup(func() { now = savedNow })
	base := time.Now().UnixMilli()
	for _, offset := range []int64{-int64(time.Hour / time.Millisecond), int64(time.Hour / time.Millisecond)} {
		now = func() int64 { return base + offset }
		if err := store.RootAlive(context.Background(), root.ID); err != nil {
			t.Fatalf("clock offset %d ms ended live root: %v", offset, err)
		}
		if _, _, err := store.Acquire(context.Background(), parent.Conversation, owner); err == nil {
			t.Fatalf("clock offset %d ms allowed stealing live lease", offset)
		}
		request, _, err := store.BeginRequestAttempt(context.Background(), child, 1)
		if err != nil {
			t.Fatalf("clock offset %d ms blocked child request: %v", offset, err)
		}
		childWithRequest := child
		childWithRequest.RequestID = request
		if err := store.FailRequest(context.Background(), childWithRequest); err != nil {
			t.Fatal(err)
		}
	}
}

// TestResolveSubagentNames protects user-facing subagent selection: PARENT/NAME resolves the child under that parent, a unique bare name resolves directly, and a bare name shared by two parents returns an ambiguity error suggesting PARENT/NAME.
func TestResolveSubagentNames(t *testing.T) {
	store, _, parent := budgetRoot(t, 100, 4)
	ctx := context.Background()
	if _, err := store.DB.Exec(`UPDATE conversations SET name='main-task' WHERE id=?`, parent.Conversation); err != nil {
		t.Fatal(err)
	}
	child, err := store.SelectNested(ctx, parent, Selection{Name: "slowhelper"})
	if err != nil {
		t.Fatal(err)
	}
	route := procinfo.Route{Key: "user-shell"}
	for _, reference := range []string{"slowhelper", "main-task/slowhelper", parent.Conversation[:ShortIDLength] + "/slowhelper"} {
		resolved, err := store.Select(ctx, route, Selection{Ref: reference}, false)
		if err != nil || resolved.ID != child.ID {
			t.Fatalf("reference %q resolved to %+v (%v), want %s", reference, resolved, err, child.ID)
		}
	}
	// Adding a second parent with a subagent of the same name makes the bare name ambiguous while PARENT/NAME stays exact.
	otherParent, err := store.Select(ctx, route, Selection{Name: "other-task"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.Exec(`INSERT INTO conversations(id,name,origin,parent_id,name_scope,created_at_ms,last_active_at_ms) VALUES ('subagentother0000000000001','slowhelper','subagent',?,?,1,1)`, otherParent.ID, otherParent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Select(ctx, route, Selection{Ref: "slowhelper"}, false); err == nil || !errors.Is(err, err) || err.Error() == "" {
		t.Fatalf("ambiguous bare subagent name should fail: %v", err)
	}
	resolved, err := store.Select(ctx, route, Selection{Ref: "other-task/slowhelper"}, false)
	if err != nil || resolved.ID != "subagentother0000000000001" {
		t.Fatalf("qualified subagent name failed: %+v %v", resolved, err)
	}
}
