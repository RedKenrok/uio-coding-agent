package store

import (
	"context"
	"os"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// deniedInspection models a system that hides other processes from the caller.
type deniedInspection struct{ procinfo.System }

// Alive distinguishes an inaccessible process from a known dead one.
func (deniedInspection) Alive(procinfo.Identity) (bool, error) { return false, os.ErrPermission }

// TestActiveRunOwners checks stale identities before recovery and a replacement lease during recovery.
func TestActiveRunOwners(t *testing.T) {
	store, _, _ := setup(t)
	store.processes = deniedInspection{}
	runs, err := store.ActiveRuns(context.Background(), "")
	if err != nil || len(runs) != 1 || runs[0].Owner != "unknown" || runs[0].Phase != "unknown" {
		t.Fatal(runs, err)
	}
	for _, change := range []string{
		`UPDATE runs SET owner_start_us=owner_start_us+1; UPDATE leases SET owner_start_us=owner_start_us+1`,
		`UPDATE runs SET owner_boot_id='previous'; UPDATE leases SET owner_boot_id='previous'`,
		`UPDATE runs SET owner_start_us=owner_start_us+1`,
		`UPDATE leases SET run_id=NULL`,
	} {
		t.Run(change, func(t *testing.T) {
			candidate, _, _ := setup(t)
			if _, err := candidate.DB.Exec(change); err != nil {
				t.Fatal(err)
			}
			if runs, err := candidate.ActiveRuns(context.Background(), ""); err != nil || len(runs) != 0 {
				t.Fatal(runs, err)
			}
		})
	}
}

// TestActiveRunScope checks that a root sees its children but neither itself nor another root's children.
func TestActiveRunScope(t *testing.T) {
	store, root, parent := budgetRoot(t, 1000, 2)
	child := budgetChild(t, store, parent, "worker")
	ctx := context.Background()
	if runs, err := store.ActiveRuns(ctx, root.ID); err != nil || len(runs) != 1 || runs[0].RunID != child.ID {
		t.Fatal(runs, err)
	}
	if runs, err := store.ActiveRuns(ctx, "another-root"); err != nil || len(runs) != 0 {
		t.Fatal(runs, err)
	}
	if runs, err := store.ActiveRuns(ctx, ""); err != nil || len(runs) != 2 {
		t.Fatal(runs, err)
	}
}
