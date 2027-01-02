package usecase

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// fakeRuns holds the durable rows the ancestry walk reads, keyed by owner PID.
type fakeRuns struct {
	runs   map[int]store.OwnedRun
	scopes map[string][2]string
	tools  []store.ToolOwner
	roots  map[string]store.Parent
}

// OpenRun returns the run owned by pid, as long as the boot matches the fake boot identity.
func (fake fakeRuns) OpenRun(_ context.Context, boot string, pid int) (store.OwnedRun, bool, error) {
	run, ok := fake.runs[pid]
	return run, ok && boot == "boot", nil
}

// RunScope returns the conversation and scope of a run, or an error for an unknown run.
func (fake fakeRuns) RunScope(_ context.Context, run string) (string, string, error) {
	scope, ok := fake.scopes[run]
	if !ok {
		return "", "", errors.New("no run")
	}
	return scope[0], scope[1], nil
}

// ToolOwners returns every tool supervisor in the fixture.
func (fake fakeRuns) ToolOwners(context.Context, string) ([]store.ToolOwner, error) {
	return fake.tools, nil
}

// RootPolicy returns the budget metadata of a root run, or an error once that run has finished.
func (fake fakeRuns) RootPolicy(_ context.Context, run string) (store.Parent, error) {
	policy, ok := fake.roots[run]
	if !ok {
		return policy, errors.New("root run is no longer active")
	}
	return policy, nil
}

// fakeTree is a process tree: self (100) runs under a tool supervisor (50), which runs under the root agent (10).
type fakeTree map[int]procinfo.Process

// BootID returns a fixed boot identity so the fixtures can match it.
func (fakeTree) BootID() (string, error) { return "boot", nil }

// Inspect returns the process with the given PID, or an error when the tree has none.
func (processes fakeTree) Inspect(pid int) (procinfo.Process, error) {
	process, ok := processes[pid]
	if !ok {
		return process, errors.New("no process")
	}
	return process, nil
}

// hidingTree is a process tree whose missing processes fail with hidden, the way /proc reports processes of other users under hidepid.
type hidingTree struct {
	fakeTree
	hidden error
}

// Inspect returns the process with the given PID, or the hidden error when the tree has none.
func (processes hidingTree) Inspect(pid int) (procinfo.Process, error) {
	process, ok := processes.fakeTree[pid]
	if !ok {
		return process, fmt.Errorf("inspect %d: %w", pid, processes.hidden)
	}
	return process, nil
}

// tree builds the process tree the ancestry tests walk.
func tree() fakeTree {
	return fakeTree{
		100: {PID: 100, Parent: 50, Start: 3},
		50:  {PID: 50, Parent: 10, Start: 2},
		10:  {PID: 10, Parent: 1, Start: 1},
	}
}

// root builds the budget metadata of a complete root agent run.
func root() store.Parent {
	return store.Parent{Conversation: "c", Run: "root", Role: core.RolePrimary, Model: "fake/echo", Budget: 100, MaxSubagents: 2, Deadline: 1, MaxSteps: 5}
}

// TestAgentContextVerifiesToolAncestry protects the rule that a process only counts as agent-launched when a tool supervisor in its ancestry matches by PID and start time, and that a parent hint must agree with it.
func TestAgentContextVerifiesToolAncestry(t *testing.T) {
	ctx := context.Background()
	runs := fakeRuns{
		runs:  map[int]store.OwnedRun{10: {ID: "root", Role: core.RolePrimary, Start: 1}},
		tools: []store.ToolOwner{{Conversation: "c", Run: "root", Call: "call", PID: 50, Start: 2}},
		roots: map[string]store.Parent{"root": root()},
	}
	parent, err := AgentContext(ctx, runs, tree(), 100, "c:root:call")
	if err != nil || parent == nil || parent.Call != "call" || parent.Scope != "c" {
		t.Fatal(parent, err)
	}
	// Under hidepid an ancestor of another user, such as sshd above the root agent, cannot be inspected; the walk ends there instead of failing.
	for _, hidden := range []error{unix.EACCES, os.ErrNotExist, unix.ESRCH} {
		hiding := hidingTree{fakeTree: tree(), hidden: hidden}
		hiding.fakeTree[10] = procinfo.Process{PID: 10, Parent: 5, Start: 1}
		if parent, err := AgentContext(ctx, runs, hiding, 100, "c:root:call"); err != nil || parent == nil || parent.Call != "call" {
			t.Fatal(hidden, parent, err)
		}
	}
	if _, err = AgentContext(ctx, runs, tree(), 100, "c:root:other"); err == nil {
		t.Fatal("mismatched parent hint accepted")
	}
	// A reused PID has a different start time and must not count as the supervisor.
	runs.tools[0].Start = 9
	if _, err = AgentContext(ctx, runs, tree(), 100, ""); err == nil {
		t.Fatal("root run without a verified tool accepted")
	}
	runs.runs = nil
	if parent, err = AgentContext(ctx, runs, tree(), 100, ""); err != nil || parent != nil {
		t.Fatal("ordinary process treated as an agent", parent, err)
	}
	if _, err = AgentContext(ctx, runs, tree(), 100, "c:root:call"); err == nil {
		t.Fatal("unverifiable parent hint accepted")
	}
}

// TestAgentContextFindsSubagentAndRejectsDeadRoot protects subagent detection from the run table and the refusal of a tool whose root run has already finished.
func TestAgentContextFindsSubagentAndRejectsDeadRoot(t *testing.T) {
	ctx := context.Background()
	runs := fakeRuns{
		runs:   map[int]store.OwnedRun{50: {ID: "child", Role: core.RoleSubagent, Start: 2}},
		scopes: map[string][2]string{"child": {"child-conversation", "parent-conversation"}},
		// The primary's own supervisor and another running call of the subagent are not the call that this process belongs to.
		tools: []store.ToolOwner{{Run: "root", Call: "delegate", PID: 10, Start: 1}, {Run: "child", Call: "other", PID: 60, Start: 6}, {Run: "child", Call: "own", PID: 50, Start: 2}},
	}
	parent, err := AgentContext(ctx, runs, tree(), 100, "")
	if err != nil || parent == nil || parent.Role != core.RoleSubagent || parent.Conversation != "child-conversation" || parent.Scope != "parent-conversation" || parent.Call != "own" {
		t.Fatal(parent, err)
	}
	runs = fakeRuns{tools: []store.ToolOwner{{Conversation: "c", Run: "gone", Call: "call", PID: 50, Start: 2}}}
	if _, err = AgentContext(ctx, runs, tree(), 100, ""); err == nil {
		t.Fatal("tool of a finished root accepted")
	}
}

// fakeLeases is a fixed list of leases the store would return.
type fakeLeases []store.Lease

// Leases returns every lease in the fixture.
func (leases fakeLeases) Leases(context.Context) ([]store.Lease, error) { return leases, nil }

// TestStaleLeasesKeepUninspectableOwners protects live conversations: a lease is only stale when its owner is known to be dead, never when the owner could not be inspected.
func TestStaleLeasesKeepUninspectableOwners(t *testing.T) {
	dead := procinfo.Identity{Boot: "boot", PID: 1}
	live := procinfo.Identity{Boot: "boot", PID: 2}
	unknown := procinfo.Identity{Boot: "boot", PID: 3}
	alive := func(id procinfo.Identity) (bool, error) {
		switch id {
		case live:
			return true, nil
		case unknown:
			return false, errors.New("permission denied")
		}
		return false, nil
	}
	conversationIDs, err := staleLeases(context.Background(), fakeLeases{{Conversation: "dead", Owner: dead}, {Conversation: "live", Owner: live}, {Conversation: "unknown", Owner: unknown}}, alive)
	if err != nil || len(conversationIDs) != 1 || conversationIDs[0] != "dead" {
		t.Fatal(conversationIDs, err)
	}
}

// TestInterruptedDistinguishesStartedCalls protects the difference between a tool that never ran and one that may have changed files before it stopped.
func TestInterruptedDistinguishesStartedCalls(t *testing.T) {
	if result := interrupted(false); result.Status != core.ToolNotRun || result.Output == "" {
		t.Fatal(result)
	}
	if result := interrupted(true); result.Status != core.ToolUnknown {
		t.Fatal(result)
	}
}

// TestRunDeadlineWithoutLimits protects what ends a run: nothing without a timeout, its own timeout, and the deadline of its root run whenever that comes first or is the only one.
func TestRunDeadlineWithoutLimits(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	root := &store.Parent{Deadline: base.Add(time.Minute).UnixMilli()}
	for _, testCase := range []struct {
		name      string
		timeout   int
		parent    *store.Parent
		remaining time.Duration
	}{
		{"primary without a timeout", 0, nil, 0},
		{"primary with a timeout", 30, nil, 30 * time.Second},
		{"subagent and root without a timeout", 0, &store.Parent{}, 0},
		{"subagent with a timeout under a root without one", 30, &store.Parent{}, 30 * time.Second},
		{"subagent without a timeout", 0, root, time.Minute},
		{"subagent with a longer timeout", 90, root, time.Minute},
		{"subagent with a shorter timeout", 30, root, 30 * time.Second},
	} {
		deadline, remaining := runDeadline(testCase.timeout, testCase.parent, base)
		if testCase.remaining == 0 {
			if deadline != 0 || remaining != nil {
				t.Errorf("%s: deadline %d, remaining %v", testCase.name, deadline, remaining)
			}
			continue
		}
		if remaining == nil || timeoutSeconds(testCase.timeout, testCase.parent, base) != int(testCase.remaining/time.Second) || *remaining != testCase.remaining || deadline != base.Add(testCase.remaining).UnixMilli() {
			t.Errorf("%s: deadline %d, remaining %v", testCase.name, deadline, remaining)
		}
	}
}

// TestRemainingUntilClampsClockJumps protects subagent timeout derivation against wall-clock jumps: a past deadline clamps to zero and a clock jump backward clamps to the configured limit.
func TestRemainingUntilClampsClockJumps(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	limit := 10 * time.Minute
	if got := remainingUntil(base.Add(-time.Hour).UnixMilli(), base, limit); got != 0 {
		t.Fatalf("past deadline returned %v, want 0", got)
	}
	if got := remainingUntil(base.Add(time.Hour).UnixMilli(), base, limit); got != limit {
		t.Fatalf("future deadline past limit returned %v, want %v", got, limit)
	}
	if got := remainingUntil(base.Add(3*time.Minute).UnixMilli(), base, limit); got != 3*time.Minute {
		t.Fatalf("normal deadline returned %v, want 3m", got)
	}
}
