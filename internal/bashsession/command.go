// Package bashsession implements bash_session, a command that runs Bash scripts which share their variables, functions and working directory for the length of one run. No shell stays alive between two scripts: each call restores the state in a new Bash and saves it again.
package bashsession

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// Name is the program name that runs the command through a link to the uio binary.
const Name = "bash_session"

// FolderVariable names the environment variable that holds the folder of the session. Only the commands of a model get it: the state is a script that those commands can change, so nothing with more access may run it.
const FolderVariable = "UIO_SESSION"

// ExitUsage is the exit code of a call that ran no script. Any other code is the script's own.
const ExitUsage = 2

// stateLimit bounds the saved state, because every call restores and saves all of it. One text of this size takes about 0.06 seconds, and an array of 20,000 short elements up to 0.3 seconds with the Bash of macOS.
const stateLimit = 1 << 20

// help explains the command to a model that tries --help.
const help = `bash_session runs a Bash script that keeps its variables, functions and working directory for later scripts of the same run.

  bash_session <<'EOF'      run a script from standard input
  bash_session -c 'SCRIPT'  run a short script; it can read standard input
  bash_session --list       show the names in the session, without values
  bash_session --reset      start again with an empty state

Shell options, traps, open files and background jobs are not kept. Keep data over 1 MiB in a file in $TMPDIR.
`

// Main runs bash_session and returns its exit code, which is that of the script when one ran.
func Main(arguments []string, stdin io.Reader, stdout, stderr io.Writer) int {
	say := func(message string) { _, _ = fmt.Fprintf(stderr, "%s: %s\n", Name, message) }
	refuse := func(message string) int {
		say(message + ". Nothing ran.")
		return ExitUsage
	}
	if len(arguments) == 1 && (arguments[0] == "-h" || arguments[0] == "--help") {
		_, _ = io.WriteString(stdout, help)
		return 0
	}
	folder := os.Getenv(FolderVariable)
	if folder == "" {
		return refuse("there is no session here; only the Bash commands of a uio run have one")
	}
	current := session{folder: folder, say: say}
	var script []byte
	switch {
	case len(arguments) == 0:
		if terminal, ok := stdin.(*os.File); ok {
			if info, err := terminal.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
				return refuse("no script given; pass it on standard input, for example " + Name + " <<'EOF' ... EOF")
			}
		}
		var err error
		if script, err = io.ReadAll(stdin); err != nil {
			return refuse("reading the script: " + err.Error())
		}
		stdin = nil
	case len(arguments) == 2 && arguments[0] == "-c":
		script = []byte(arguments[1])
	case len(arguments) == 1 && arguments[0] == "--list":
		saved, err := current.load()
		if err != nil {
			return refuse("the state cannot be read: " + err.Error())
		}
		_, _ = io.WriteString(stdout, saved.list())
		return 0
	case len(arguments) == 1 && arguments[0] == "--reset":
	default:
		return refuse("pass the script on standard input or as " + Name + " -c 'SCRIPT'; the other options are --list and --reset")
	}
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return refuse(err.Error())
	}
	unlock, err := current.lock()
	if errors.Is(err, unix.EWOULDBLOCK) {
		return refuse("another script of this session is still running. Put steps that belong together in one script, or wait for its result")
	}
	if err != nil {
		return refuse(err.Error())
	}
	defer unlock()
	if script == nil {
		for _, name := range []string{stateName, runningName} {
			if err := os.Remove(current.path(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return refuse(err.Error())
			}
		}
		say("the state is now empty")
		return 0
	}
	code, err := current.run(script, stdin, stdout, stderr)
	if err != nil {
		return refuse(err.Error())
	}
	return code
}

// The files of a session, in its folder.
const (
	lockName  = "lock"
	stateName = "state.json"
	// runningName exists while a script runs, so the next call can tell that one was killed.
	runningName = "running"
	// restoreName and scriptName hold what the new Bash sources: the state and the script of the model. Bash names the second one in its error messages.
	restoreName = "restore"
	scriptName  = "script"
)

// session is the folder of one session. say prints one line for the model.
type session struct {
	folder string
	say    func(string)
}

// path is the path of a file of the session.
func (current session) path(name string) string { return filepath.Join(current.folder, name) }

// lock takes the session for this process, or fails with EWOULDBLOCK when another script runs. The system frees the lock when the process ends, also after a kill, and Bash does not inherit it, so a job that a script leaves in the background does not hold it.
func (current session) lock() (func(), error) {
	file, err := os.OpenFile(current.path(lockName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = file.Close()
		return nil, err
	}
	return func() { _ = file.Close() }, nil
}

// run runs a script with the state of the session and saves the new state. The error is one from before the script started; every later problem is a line for the model, because the script has had its effects by then.
func (current session) run(script []byte, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	saved, err := current.load()
	if err != nil {
		return 0, fmt.Errorf("the state cannot be read (%w); start again with %s --reset", err, Name)
	}
	if _, err = os.Lstat(current.path(runningName)); err == nil {
		current.say("the previous script was stopped before its end, so its changes to the state are lost")
	}
	if saved.empty {
		current.say("started with an empty state")
	}
	directory := saved.Directory
	if info, statError := os.Stat(directory); directory != "" && (statError != nil || !info.IsDir()) {
		current.say("the working directory of the session is gone; the script starts in the directory of this command")
		directory = ""
	}
	for name, content := range map[string][]byte{restoreName: append(saved.Restore, restored...), scriptName: script, runningName: nil} {
		if err = os.WriteFile(current.path(name), content, 0o600); err != nil {
			return 0, err
		}
	}
	reader, writer, err := inheritablePipe()
	if err != nil {
		return 0, err
	}
	defer func() { _ = reader.Close() }()
	command := exec.Command("bash", "-c", wrapper(writer), Name, current.path(restoreName), current.path(scriptName))
	command.Dir = directory
	command.Stdin, command.Stdout, command.Stderr = stdin, stdout, stderr
	err = command.Start()
	// Bash has its own copy. An open one here would keep the pipe from ending.
	_ = unix.Close(writer)
	if err != nil {
		return 0, err
	}
	dumped := make(chan dump, 1)
	go func() { dumped <- readDump(reader) }()
	// The exit code below says all that the error does.
	_ = command.Wait()
	// Bash has written everything by now. Only a job in the background of a killed script can still hold the pipe open, and it writes nothing.
	_ = reader.SetReadDeadline(time.Now().Add(time.Second))
	result := <-dumped
	if !result.restored {
		_ = os.Remove(current.path(runningName))
		return 0, fmt.Errorf("the saved state cannot be restored; start again with %s --reset", Name)
	}
	switch {
	case !result.complete:
		current.say("the state was not saved, because the script was killed, set its own EXIT trap or used exec. The state from before it stays")
	case len(result.state.Restore) > stateLimit:
		largest := result.state.largest()
		current.say(fmt.Sprintf("the state was not saved, because it is %s and the limit is %s; the largest variable is %s with %s. The state from before the script stays. Keep large data in a file in $TMPDIR", textutil.Size(int64(len(result.state.Restore))), textutil.Size(stateLimit), largest.Name, textutil.Size(int64(largest.Bytes))))
	default:
		if err = current.store(result.state); err != nil {
			current.say("the state was not saved: " + err.Error())
		}
	}
	_ = os.Remove(current.path(runningName))
	return exitCode(command.ProcessState), nil
}

// exitCode is the code of an ended process as a shell reports it: 128 plus the signal that killed it, or its own code.
func exitCode(state *os.ProcessState) int {
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return state.ExitCode()
}

// inheritableDescriptor is the lowest number for the pipe that Bash writes its state to. Scripts use low numbers themselves, and a uio that a script starts reaches its parent through descriptor 3.
const inheritableDescriptor = 100

// inheritablePipe makes a pipe whose writing end keeps its number in the child, which the exec package cannot do without closing the descriptors below it.
func inheritablePipe() (*os.File, int, error) {
	var ends [2]int
	if err := unix.Pipe(ends[:]); err != nil {
		return nil, 0, err
	}
	unix.CloseOnExec(ends[0])
	writer, err := unix.FcntlInt(uintptr(ends[1]), unix.F_DUPFD, inheritableDescriptor)
	_ = unix.Close(ends[1])
	if err == nil {
		// The reader needs this for its deadline. It does not change the writing end.
		err = unix.SetNonblock(ends[0], true)
	}
	if err != nil {
		_ = unix.Close(ends[0])
		return nil, 0, err
	}
	return os.NewFile(uintptr(ends[0]), "state"), writer, nil
}
