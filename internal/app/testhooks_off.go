//go:build !uio_test

package app

import (
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/usecase"
)

// Release builds carry no test hooks: these stubs keep the fake tool and every UIO_TEST_ variable out of the binary. See testhooks_on.go.

// testPause never waits without the uio_test build tag.
func testPause() core.PauseFunc { return nil }

// testHelper selects no test helper without the uio_test build tag.
func testHelper([]string) func() int { return nil }

// withTestHooks leaves the dependencies unchanged without the uio_test build tag.
func withTestHooks(*usecase.Dependencies) {}
