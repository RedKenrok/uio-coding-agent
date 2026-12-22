package procinfo

import (
	"context"
	"time"
)

// watchExitFallback polls Alive when the platform event watcher is unavailable, closing exited as soon as owner is no longer running.
func watchExitFallback(ctx context.Context, owner Identity, exited chan struct{}) {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if alive, err := Alive(owner); err == nil && !alive {
			close(exited)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
