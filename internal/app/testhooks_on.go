//go:build uio_test

package app

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/fake"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	faketool "github.com/RedKenrok/uio-coding-agent/internal/tools/fake"
	"github.com/RedKenrok/uio-coding-agent/internal/usecase"
)

// Only builds with the uio_test build tag contain this file. The end-to-end tests drive the real binary through these hooks: they stop a run at a crash boundary, capture the requests the fake provider renders and start a tool child that needs no shell. A release build leaves the tag out, so it reads no UIO_TEST_ variable and cannot start the fake tool. See testhooks_off.go.

// testPause waits at the crash boundary that UIO_TEST_PAUSE names and signals readiness through the file UIO_TEST_READY names. The process resolves the selection once at startup and passes the result down, so no component reads the environment per boundary.
//
// Reaching the boundary writes its name to the ready file, then waits until a file with the same name plus ".release" exists or the context ends, which lets a test kill or signal the process at that exact point.
func testPause() core.PauseFunc {
	selected, ready := os.Getenv("UIO_TEST_PAUSE"), os.Getenv("UIO_TEST_READY")
	if selected == "" {
		return core.NoPause
	}
	return func(ctx context.Context, name string) error {
		if name != selected {
			return ctx.Err()
		}
		if ready == "" {
			return errors.New("a pause needs a ready file")
		}
		if err := os.WriteFile(ready, []byte(name), 0600); err != nil {
			return err
		}
		for {
			if _, err := os.Stat(ready + ".release"); err == nil {
				return ctx.Err()
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
}

// testHelper selects the child process of the fake tool, which the tool starts by running this binary again with "__fake_tool".
func testHelper(arguments []string) func() int {
	if len(arguments) == 1 && arguments[0] == "__fake_tool" {
		return faketool.Internal
	}
	return nil
}

// withTestHooks pairs the fake provider with the fake tool, and lets UIO_TEST_REQUEST name a file that receives each request the fake provider would send.
func withTestHooks(dependencies *usecase.Dependencies) {
	requestPath := os.Getenv("UIO_TEST_REQUEST")
	dependencies.FakeProvider = func(options transport.Options, instruction string) core.Provider {
		return &fake.Provider{Options: options, Instruction: instruction, RequestPath: requestPath}
	}
	dependencies.FakeTool = faketool.Tool{}
}
