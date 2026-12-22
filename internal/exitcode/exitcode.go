// Package exitcode attaches the exit code a shell sees to an error. Use cases choose the code where they know the cause, such as a refused or untrusted request, and the process boundary in internal/app reads it back when the command ends.
package exitcode

import (
	"context"
	"errors"
	"fmt"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// Error is an error together with the exit code the process ends with. Err is nil when the command already reported its outcome and only the code is left to return.
type Error struct {
	Code int
	Err  error
}

// Error returns the message of the wrapped error, or the bare code when there is none.
func (exitError *Error) Error() string {
	if exitError.Err == nil {
		return fmt.Sprintf("exit code %d", exitError.Code)
	}
	return exitError.Err.Error()
}

// ExitCode returns the code, so a package that cannot import this one, such as the delegation server, can still read it through an interface.
func (exitError *Error) ExitCode() int { return exitError.Code }

// Unwrap exposes the wrapped error, so callers can still match its cause with errors.Is.
func (exitError *Error) Unwrap() error { return exitError.Err }

// Caused is an error with a stable cause code, such as conversation.project_mismatch. Scripts read the code from the error record of --json-stream, or from the end of the message on stderr, instead of matching the wording, which can change.
type Caused struct {
	Cause string
	Err   error
}

// Error returns the message with the cause code at its end, so the code also reaches a script that reads only stderr.
func (caused *Caused) Error() string { return caused.Err.Error() + " (" + caused.Cause + ")" }

// Unwrap exposes the wrapped error.
func (caused *Caused) Unwrap() error { return caused.Err }

// With attaches code to err. An error that already carries a code keeps it, so a helper's specific code survives the generic handling of its caller.
func With(code int, err error) error {
	if code == core.ExitSuccess && err == nil {
		return nil
	}
	var exit *Error
	if errors.As(err, &exit) {
		return err
	}
	return &Error{code, err}
}

// For maps an operation's error to the exit code shells see: a busy conversation or database, an interruption, a reached limit or a provider failure. Anything else exits with fallback.
func For(ctx context.Context, err error, fallback int) int {
	var exit *Error
	var busy core.BusyError
	var limit *core.LimitError
	var provider *core.ProviderError
	switch {
	case errors.As(err, &exit):
		return exit.Code
	case errors.As(err, &busy) && busy.Busy() || store.IsDatabaseBusy(err):
		return core.ExitBusy
	case ctx.Err() != nil:
		return core.InterruptExit()
	case errors.As(err, &limit):
		return core.ExitLimit
	case errors.As(err, &provider):
		return provider.ExitCode()
	}
	return fallback
}
