package usecase

import (
	"context"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// rootStorePoll is how often a subagent rechecks SQLite for store-level cancellation of its root run. Process exit is detected immediately by procinfo.WatchExit, so the store poll stays slow to avoid idle queries and CPU use.
const rootStorePoll = 500 * time.Millisecond

// watchRoot cancels a child's work when its root run exits or ends in storage. A child has its own tool process groups, so it cannot rely on the root's Bash tool to stop its I/O: that tool may already be gone.
func watchRoot(ctx context.Context, cancel context.CancelFunc, conversationStore *store.Store, root string, owner procinfo.Identity) {
	exited := procinfo.WatchExit(ctx, owner)
	ticker := time.NewTicker(rootStorePoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-exited:
			cancel()
			return
		case <-ticker.C:
			if conversationStore.RootAlive(ctx, root) != nil {
				cancel()
				return
			}
		}
	}
}
