package procinfo

import (
	"errors"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"
)

// ExitStatus returns the exit code of a finished child from the error its Wait returned, and the name of the signal that killed it, or "" when it exited by itself. A killed child has no exit code of its own, and Go reports -1 for it, so it gets 128 plus the signal number, the code a shell reports for the same child. ok is false when err is not an exit status at all, such as a child that could not be started.
func ExitStatus(err error) (code int, signal string, ok bool) {
	if err == nil {
		return 0, "", true
	}
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) {
		return 0, "", false
	}
	if status, isWait := exitError.Sys().(syscall.WaitStatus); isWait && status.Signaled() {
		return 128 + int(status.Signal()), unix.SignalName(status.Signal()), true
	}
	return exitError.ExitCode(), "", true
}
