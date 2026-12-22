//go:build !uio_profile

package measure

import "context"

// Release builds carry no profiler: these stubs keep runtime/pprof and runtime/trace out of the binary and ignore UIO_PROFILE, so only a build with the uio_profile tag can write profiles. See profile_on.go.

// StartProfile does nothing without the uio_profile build tag.
func StartProfile() func() { return func() {} }

// profilePhase is the release stub of the span labeller in profile_on.go.
func profilePhase(context.Context, string) func() { return func() {} }

// profileMark is the release stub of the trace marker in profile_on.go.
func profileMark(context.Context, string) {}
