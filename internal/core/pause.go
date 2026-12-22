package core

import "context"

// PauseFunc waits at the named crash boundary when a test selected it. At every other boundary it only reports cancellation, so production code can call it unconditionally. Only a build with the uio_test tag ever selects a boundary.
type PauseFunc func(ctx context.Context, name string) error

// NoPause never waits. Components constructed without a pause hook use it.
func NoPause(ctx context.Context, _ string) error { return ctx.Err() }

// PauseOr returns hook, or NoPause when hook is nil, so struct fields can stay optional.
func PauseOr(hook PauseFunc) PauseFunc {
	if hook == nil {
		return NoPause
	}
	return hook
}
