// Package fake exercises durable authorization with a child that cannot execute user commands.
package fake

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash/bashcall"
)

// Tool is the fake Bash tool: it starts a real child process so authorization, tracking and stopping are exercised, but the child only reports its working directory.
type Tool struct{}

// Commands accepts any list: the child never runs the command text. A call without a readable list is refused like the real tool refuses it, so the loop answers it instead of failing the run.
func (Tool) Commands(call core.Call) ([]string, error) {
	commands := bashcall.Commands(call)
	if len(commands) == 0 {
		return nil, &core.ArgumentError{Message: "Invalid bash arguments: commands must be a non-empty array of strings. Nothing ran."}
	}
	return commands, nil
}

// Read is the lenient reading of a call, the same as the real tool's.
func (Tool) Read(call core.Call) []string { return bashcall.Commands(call) }

// InOrder lets every command start at once, because the child of this tool shares nothing.
func (Tool) InOrder(core.Command) bool { return false }

// Edits lets every command start at once, because the child of this tool changes no files.
func (Tool) Edits(core.Command) bool { return false }

// Launch starts the child and walks it through the same steps as a real tool: authorize the tracked process, pause at the injected crash points, release the child, wait for its answer and collect its output. Three pipes synchronize the processes: "proceed" tells the child to start, "liveness" shows the child that the parent is still alive (the child exits when it closes) and "ready" tells the parent that the child has written its output.
func (Tool) Launch(ctx context.Context, run core.Run, _ core.Command, authorize func(core.Process) error, pause func(string) error) (core.Result, error) {
	executable, operationErr := os.Executable()
	if operationErr != nil {
		return core.Result{}, operationErr
	}
	proceedRead, proceedWrite, operationErr := os.Pipe()
	if operationErr != nil {
		return core.Result{}, operationErr
	}
	// Every pipe end is also closed explicitly once it is handed over or consumed; closing an end a second time cannot affect the result.
	defer func() { _ = proceedRead.Close() }()
	defer func() { _ = proceedWrite.Close() }()
	livenessRead, livenessWrite, operationErr := os.Pipe()
	if operationErr != nil {
		return core.Result{}, operationErr
	}
	defer func() { _ = livenessRead.Close() }()
	defer func() { _ = livenessWrite.Close() }()
	readyRead, readyWrite, operationErr := os.Pipe()
	if operationErr != nil {
		return core.Result{}, operationErr
	}
	defer func() { _ = readyRead.Close() }()
	defer func() { _ = readyWrite.Close() }()
	command := exec.Command(executable, "__fake_tool")
	command.Dir = run.WorkDir
	command.ExtraFiles = []*os.File{proceedRead, livenessRead, readyWrite}
	var captured bytes.Buffer
	command.Stdout = &captured
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if operationErr = command.Start(); operationErr != nil {
		return core.Result{}, operationErr
	}
	// The parent keeps only the ends it uses: the child owns its copies now.
	_ = proceedRead.Close()
	_ = livenessRead.Close()
	_ = readyWrite.Close()
	// done is closed once the child has exited; waitError then holds its exit status.
	done := make(chan struct{})
	var waitError error
	waited := false
	go func() { waitError = command.Wait(); close(done) }()
	// A child never outlives a returning caller, even if durable authorization failed.
	defer func() {
		// Closing the liveness pipe tells the child to exit.
		_ = livenessWrite.Close()
		if waited {
			return
		}
		select {
		case <-done:
		case <-time.After(time.Second):
			// The process may have exited already; the wait above still reaps it.
			_ = command.Process.Kill()
			<-done
		}
	}()
	identity, operationErr := procinfo.Inspect(command.Process.Pid)
	if operationErr != nil {
		return core.Result{}, operationErr
	}
	bootID, operationErr := procinfo.BootID()
	if operationErr != nil {
		return core.Result{}, operationErr
	}
	if operationErr = authorize(core.Process{ProcessIdentity: core.ProcessIdentity{Boot: bootID, PID: identity.PID, Start: identity.Start}, Group: identity.PID}); operationErr != nil {
		return core.Result{}, operationErr
	}
	if operationErr = pause("after_tool_started"); operationErr != nil {
		return core.Result{}, operationErr
	}
	if _, operationErr = proceedWrite.Write([]byte{1}); operationErr != nil {
		return core.Result{}, operationErr
	}
	_ = proceedWrite.Close()
	acknowledgement := make(chan error, 1)
	go func() { var signal [1]byte; _, err := io.ReadFull(readyRead, signal[:]); acknowledgement <- err }()
	select {
	case operationErr = <-acknowledgement:
		if operationErr != nil {
			return core.Result{}, operationErr
		}
	case <-ctx.Done():
		return core.Result{}, ctx.Err()
	}
	if operationErr = pause("mid_tool"); operationErr != nil {
		return core.Result{}, operationErr
	}
	if ctx.Err() != nil {
		return core.Result{}, ctx.Err()
	}
	// Releasing the liveness pipe lets the child finish.
	_ = livenessWrite.Close()
	select {
	case <-done:
		operationErr = waitError
		waited = true
		if operationErr != nil {
			return core.Result{}, operationErr
		}
	case <-ctx.Done():
		return core.Result{}, ctx.Err()
	}
	result := core.Result{Status: core.ToolCompleted, Output: textutil.Clean(captured.String()), ExitCode: 0}
	return result, nil
}

// Internal is the body of the child process started by Launch (the hidden "__fake_tool" command). It reads the three inherited pipes at fixed descriptors (3 proceed, 4 liveness, 5 ready), prints its working directory after the parent releases it and then stays alive until the parent closes the liveness pipe. With UIO_TEST_TOOL_TEXT set it prints text with escape sequences and invalid bytes instead, to test output cleaning.
func Internal() int {
	proceedRead := os.NewFile(3, "go")
	livenessRead := os.NewFile(4, "liveness")
	readyWrite := os.NewFile(5, "ready")
	defer func() { _ = readyWrite.Close() }()
	defer func() { _ = proceedRead.Close() }()
	defer func() { _ = livenessRead.Close() }()
	// Descriptors above 2 must not leak into anything this process starts.
	unix.CloseOnExec(3)
	unix.CloseOnExec(4)
	unix.CloseOnExec(5)
	done := make(chan struct{})
	// EOF and read failures both mean the parent liveness pipe is gone.
	go func() { _, _ = io.Copy(io.Discard, livenessRead); close(done) }()
	proceed := make(chan error, 1)
	go func() { var signal [1]byte; _, err := io.ReadFull(proceedRead, signal[:]); proceed <- err }()
	select {
	case <-done:
		return 0
	case err := <-proceed:
		if err != nil {
			return 0
		}
	}
	workingDirectory, err := os.Getwd()
	if err != nil {
		return 1
	}
	if os.Getenv("UIO_TEST_TOOL_TEXT") != "" {
		workingDirectory = "\xff\x1b[31mred\x1b[0m"
	}
	if _, err = os.Stdout.WriteString(workingDirectory); err != nil {
		return 1
	}
	if _, err = readyWrite.Write([]byte{1}); err != nil {
		return 1
	}
	_ = readyWrite.Close()
	<-done
	return 0
}

// Stop ends the tracked process group, after checking that the recorded identity is the one Launch authorized (the child leads its own group).
func (Tool) Stop(ctx context.Context, process core.Process) error {
	if process.Group != process.PID {
		return errors.New("invalid tracked tool identity")
	}
	return procinfo.StopGroup(ctx, process.ProcessIdentity)
}
