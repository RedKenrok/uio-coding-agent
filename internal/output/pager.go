package output

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// StartPager pipes stdout through command (such as $PAGER) when stdout is a terminal and command is non-empty. It returns a finish function that closes the pipe, waits for the pager to exit and restores stdout; when the user quits the pager early (EPIPE), finish clears the broken-pipe output error so the command still exits 0.
func (presentation *Presentation) StartPager(command string) (func() error, bool) {
	command = strings.TrimSpace(command)
	if command == "" || !presentation.Terminal() {
		return func() error { return nil }, false
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return func() error { return nil }, false
	}
	process := exec.Command("sh", "-c", command)
	process.Stdin = reader
	process.Stdout = presentation.stdout
	process.Stderr = presentation.stderr
	if err := process.Start(); err != nil {
		_ = reader.Close()
		_ = writer.Close()
		return func() error { return nil }, false
	}
	// The child owns the read end now; closing our copy lets the pager see EOF when we close writer.
	_ = reader.Close()
	presentation.writeMutex.Lock()
	originalStdout := presentation.stdout
	presentation.stdout = writer
	presentation.writeMutex.Unlock()
	return func() error {
		presentation.writeMutex.Lock()
		_ = writer.Close()
		presentation.stdout = originalStdout
		brokenPipe := errors.Is(presentation.outputError, syscall.EPIPE)
		if brokenPipe {
			presentation.outputError = nil
		}
		presentation.writeMutex.Unlock()
		waitErr := process.Wait()
		if brokenPipe {
			return nil
		}
		return waitErr
	}, true
}
