package store

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// TestCredentialClaimSerializesAndRecovers checks that concurrent claims never overlap and that a claim left by a process from an earlier boot does not block a new one.
func TestCredentialClaimSerializesAndRecovers(t *testing.T) {
	store, _, _ := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var active atomic.Int32
	var finished atomic.Int32
	var waitGroup sync.WaitGroup
	for range 8 {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			if err := store.WithClaim(ctx, "test_credential_claim", func() error {
				if active.Add(1) != 1 {
					t.Error("credential rotations overlapped")
				}
				time.Sleep(5 * time.Millisecond)
				active.Add(-1)
				finished.Add(1)
				return nil
			}); err != nil {
				t.Error(err)
			}
		}()
	}
	waitGroup.Wait()
	if finished.Load() != 8 {
		t.Fatal("rotation did not finish", finished.Load())
	}
	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	// A prior boot's process identity cannot own a refresh on this boot.
	owner.Boot = "previous-boot"
	encoded, err := json.Marshal(owner)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.SetMeta(ctx, "test_credential_claim", string(encoded)); err != nil {
		t.Fatal(err)
	}
	if err = store.WithClaim(ctx, "test_credential_claim", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	value, err := store.Meta(ctx, "test_credential_claim")
	if err != nil || value != "" {
		t.Fatal("completed rotation retained its claim", value, err)
	}
}
