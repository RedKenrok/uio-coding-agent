// Package recovery decides what happens to work whose owner process is gone: which leases are stale, which agent run launched this process, and what an interrupted tool call records. The store supplies the rows; this package supplies the judgment.
package usecase

import (
	"context"
	"errors"
	"fmt"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// interrupted is the result recorded for a declared tool call that has none when its run is finalized. A call whose process never started did not run; one that started may have changed files before it stopped, so its outcome is unknown.
func interrupted(started bool) core.Result {
	status := core.ToolNotRun
	if started {
		status = core.ToolUnknown
	}
	return core.Result{Status: status, Output: "Interrupted; check the filesystem before deciding what to do next."}
}

// Leases lists every conversation lease with its owner.
type Leases interface {
	Leases(context.Context) ([]store.Lease, error)
}

// staleLeases returns the conversations whose lease owner has stopped. An owner that cannot be inspected counts as running, because reclaiming a live lease would let two processes write one conversation.
func staleLeases(ctx context.Context, leases Leases, alive func(procinfo.Identity) (bool, error)) ([]string, error) {
	allLeases, err := leases.Leases(ctx)
	if err != nil {
		return nil, err
	}
	var conversationIDs []string
	for _, lease := range allLeases {
		running, err := alive(lease.Owner)
		if err == nil && !running {
			conversationIDs = append(conversationIDs, lease.Conversation)
		}
	}
	return conversationIDs, nil
}

// Runs reads the durable records the agent ancestry walk compares against live processes.
type Runs interface {
	OpenRun(ctx context.Context, boot string, pid int) (store.OwnedRun, bool, error)
	RunScope(ctx context.Context, run string) (conversation, scope string, err error)
	ToolOwners(ctx context.Context, boot string) ([]store.ToolOwner, error)
	RootPolicy(ctx context.Context, run string) (store.Parent, error)
}

// Processes reads the live process tree.
type Processes interface {
	BootID() (string, error)
	Inspect(pid int) (procinfo.Process, error)
}

// ancestorOwner returns the tool supervisor among the ancestors, or nil when there is none. A run that is not empty limits it to that run's supervisors.
func ancestorOwner(owners []store.ToolOwner, ancestors map[int]procinfo.Process, run string) *store.ToolOwner {
	for index, owner := range owners {
		ancestor, ok := ancestors[owner.PID]
		if ok && ancestor.Start == owner.Start && !ancestor.Zombie && (run == "" || run == owner.Run) {
			return &owners[index]
		}
	}
	return nil
}

// AgentContext finds the agent run, if any, that launched process self. It walks the process ancestry and matches each ancestor against unfinished runs and authorized tool supervisors by PID and start time, so a reused PID never counts. hint is the parent identity the launching tool exported; it must agree with the verified ancestry.
func AgentContext(ctx context.Context, runs Runs, processes Processes, self int, hint string) (*store.Parent, error) {
	boot, err := processes.BootID()
	if err != nil {
		return nil, err
	}
	invocation, err := processes.Inspect(self)
	if err != nil {
		return nil, err
	}
	ancestors := map[int]procinfo.Process{}
	var order []int
	for pid := invocation.Parent; pid > 1; {
		if _, seen := ancestors[pid]; seen {
			return nil, errors.New("ancestry cycle")
		}
		ancestor, err := processes.Inspect(pid)
		if procinfo.Hidden(err) {
			// Under hidepid the processes of other users cannot be inspected. Every uio run and tool supervisor is the user's own process, so the walk has already passed them.
			break
		}
		if err != nil {
			return nil, fmt.Errorf("cannot verify nested ancestry: %w", err)
		}
		ancestors[pid] = ancestor
		order = append(order, pid)
		pid = ancestor.Parent
	}
	var root string
	for _, pid := range order {
		run, found, err := runs.OpenRun(ctx, boot, pid)
		if err != nil {
			return nil, err
		}
		if !found || ancestors[pid].Start != run.Start || ancestors[pid].Zombie {
			continue
		}
		if run.Role == core.RoleSubagent {
			conversation, scope, err := runs.RunScope(ctx, run.ID)
			if err != nil {
				return nil, err
			}
			owners, err := runs.ToolOwners(ctx, boot)
			if err != nil {
				return nil, err
			}
			parent := &store.Parent{Run: run.ID, Role: run.Role, Conversation: conversation, Scope: scope}
			// The call is only a detail of the inspection, so a missing one does not refuse the subagent's own run.
			if owner := ancestorOwner(owners, ancestors, run.ID); owner != nil {
				parent.Call = owner.Call
			}
			return parent, nil
		}
		root = run.ID
		break
	}
	// A surviving tool can outlive its root process; it still cannot launch an unbudgeted primary.
	owners, err := runs.ToolOwners(ctx, boot)
	if err != nil {
		return nil, err
	}
	found := ancestorOwner(owners, ancestors, root)
	if found == nil {
		if root != "" || hint != "" {
			return nil, errors.New("parent tool ancestry could not be verified")
		}
		return nil, nil
	}
	parent, err := runs.RootPolicy(ctx, found.Run)
	if err != nil {
		return nil, fmt.Errorf("parent run cannot be verified: %w", err)
	}
	parent.Call = found.Call
	parent.Scope = parent.Conversation
	if parent.Role != core.RolePrimary || parent.Budget <= 0 || parent.MaxSubagents <= 0 || parent.Model == "" || parent.Deadline <= 0 || parent.MaxSteps <= 0 {
		return nil, errors.New("parent budget metadata is missing")
	}
	if hint != "" && hint != parent.Conversation+":"+parent.Run+":"+parent.Call {
		return nil, errors.New("parent metadata does not match verified tool")
	}
	return &parent, nil
}
