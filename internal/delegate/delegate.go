// Package delegate lets a command inside the shell sandbox start uio outside it. A sandboxed command cannot open uio's database, read credentials or reach the provider, so a uio it starts hands its arguments to the supervisor of its Bash call, which runs the real uio and streams the output back. The supervisor is outside the sandbox and is the process the run tracked for that call, so the started uio is checked by the same parent rules as a uio started from Bash without the sandbox.
package delegate

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// Variable names the descriptor a sandboxed command inherits to reach its supervisor.
const Variable = "UIO_DELEGATE_FD"

// Internal environment variables carrying authorized file descriptors from the supervisor to a delegated uio process.
const (
	// BoundMarkerVariable marks a delegated uio process whose working directory, attachments, and schema were pre-opened by the supervisor.
	BoundMarkerVariable = "UIO_DELEGATE_BOUND"
	// BoundDirVariable holds the inherited descriptor number of the authorized working directory.
	BoundDirVariable = "UIO_DELEGATE_CWD_FD"
	// BoundSchemaVariable holds the inherited descriptor number of the authorized --schema file.
	BoundSchemaVariable = "UIO_DELEGATE_SCHEMA_FD"
	// BoundFilesVariable holds a comma-separated list of inherited descriptor numbers matching promptReferences order.
	BoundFilesVariable = "UIO_DELEGATE_FILE_FDS"
	// BoundReachVariable holds the folders that the sandboxed caller can change, as a JSON array. The project of the started uio must lie in one of them.
	BoundReachVariable = "UIO_DELEGATE_REACH"
)

// IsInternalVariable reports whether name is a delegation transport variable that must not be forwarded from untrusted callers.
func IsInternalVariable(name string) bool {
	return name == Variable || name == BoundMarkerVariable || name == BoundDirVariable || name == BoundSchemaVariable || name == BoundFilesVariable || name == BoundReachVariable
}

// Version is the version of the delegation request. The uio inside the sandbox can be another build than the run's own, for example one a project installed, so the supervisor refuses a request of another version instead of misreading it.
const Version = 1

// Request is what a sandboxed uio sends: its arguments, its working directory and whether standard input carries data. Input is false for a terminal or /dev/null, so the started uio sees the same kind of input as the caller had.
type Request struct {
	Version   int      `json:"version"`
	Arguments []string `json:"arguments"`
	Directory string   `json:"directory"`
	Input     bool     `json:"input"`
	// Environment holds the caller's environment. The supervisor of a sandboxed caller keeps only the variables that set a setting (config.EnvironmentVariables), such as UIO_TOOLS; outside the sandbox it keeps all of it. Other variables stay behind, because the started uio runs outside the sandbox, where a variable such as UIO_DATA_DIR would choose what it opens. The started uio applies what is kept over the supervisor's environment, which holds the provider keys.
	Environment []string `json:"environment"`
	// BoundDir, BoundFiles, and BoundSchema carry open file descriptors authorized by the supervisor so the started uio never re-opens path names outside the sandbox.
	BoundDir    *os.File   `json:"-"`
	BoundFiles  []*os.File `json:"-"`
	BoundSchema *os.File   `json:"-"`
}

// CloseBound closes every open file descriptor attached to request after the child process has started or after a refusal.
func (request *Request) CloseBound() {
	if request == nil {
		return
	}
	if request.BoundDir != nil {
		_ = request.BoundDir.Close()
		request.BoundDir = nil
	}
	for _, file := range request.BoundFiles {
		if file != nil {
			_ = file.Close()
		}
	}
	request.BoundFiles = nil
	if request.BoundSchema != nil {
		_ = request.BoundSchema.Close()
		request.BoundSchema = nil
	}
}

// Limits are the reach of the sandboxed Bash call that a request comes from. A uio started for it may not reach further: it starts in a folder the call can change, attaches only files the call can read and uses the network only when the call can.
type Limits struct {
	Read  []string `json:"read"`
	Write []string `json:"write"`
	// Network is the call's sandbox.network mode: off, proxy or on.
	Network string `json:"network"`
	// Closed are uio's own folders, which the call cannot reach although Read or Write may contain them, and Reopened the parts of them that it can.
	Closed   []string `json:"closed"`
	Reopened []string `json:"reopened"`
	// HiddenBuiltin, HiddenPatterns and HiddenRoots are the call's hidden files (see sandbox.Hidden), which a started uio may not attach either.
	HiddenBuiltin  bool     `json:"hidden_builtin"`
	HiddenPatterns []string `json:"hidden_patterns"`
	HiddenRoots    []string `json:"hidden_roots"`
	// HiddenFiles are the credential files that are hidden although no pattern matches them (see sandbox.Policy.Credentials).
	HiddenFiles []string `json:"hidden_files"`
}

// Frame kinds. Each frame is one kind byte, a four-byte big-endian length and the payload.
const (
	frameRequest  = 'q'
	frameAccepted = 'a'
	frameInput    = 'i'
	frameInputEnd = 'e'
	frameOutput   = 'o'
	frameError    = 'r'
	frameExit     = 'x'
)

// acceptTimeout bounds the wait for the supervisor to confirm a request (see Forward).
const acceptTimeout = 30 * time.Second

// maximumFrame bounds a frame, so a broken peer cannot make the other side allocate without limit.
const maximumFrame = 1 << 20

// writeFrame sends one frame.
func writeFrame(writer io.Writer, kind byte, payload []byte) error {
	header := make([]byte, 5, 5+len(payload))
	header[0] = kind
	binary.BigEndian.PutUint32(header[1:], uint32(len(payload)))
	_, err := writer.Write(append(header, payload...))
	return err
}

// readFrame reads one frame.
func readFrame(reader io.Reader) (byte, []byte, error) {
	var header [5]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(header[1:])
	if size > maximumFrame {
		return 0, nil, errors.New("delegation frame too large")
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(reader, payload); err != nil {
		return 0, nil, err
	}
	return header[0], payload, nil
}

// frameWriter turns writes into frames of one kind. Output and errors share one connection, so writes are serialized by a shared lock.
type frameWriter struct {
	connection io.Writer
	kind       byte
	lock       *sync.Mutex
}

// Write sends the bytes as frames no larger than maximumFrame.
func (writer frameWriter) Write(data []byte) (int, error) {
	writer.lock.Lock()
	defer writer.lock.Unlock()
	for start := 0; start < len(data); start += maximumFrame {
		end := min(start+maximumFrame, len(data))
		if err := writeFrame(writer.connection, writer.kind, data[start:end]); err != nil {
			return start, err
		}
	}
	return len(data), nil
}

// Forward runs a uio command through the supervisor reached by descriptor and returns its exit status. It makes a new socket pair for this request and passes one end over the shared descriptor, so several uio commands started at once each get their own stream.
func Forward(descriptor int, arguments []string, input, output, errorOutput *os.File) int {
	fail := func(err error) int {
		_, _ = fmt.Fprintln(errorOutput, "uio: cannot reach the run outside the shell sandbox: "+err.Error())
		return 1
	}
	pair, err := socketPair()
	if err != nil {
		return fail(err)
	}
	// macOS can drop a socket that is still on its way to the receiver once the sender closes its own copy, so this copy stays open until the supervisor confirms the request, or until acceptTimeout if no confirmation comes. Keeping it longer would hide a supervisor that went away, because the stream only ends once every copy of the other end is closed.
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { _ = unix.Close(pair[1]) }) }
	defer release()
	timer := time.AfterFunc(acceptTimeout, release)
	defer timer.Stop()
	if err := unix.Sendmsg(descriptor, []byte{1}, unix.UnixRights(pair[1]), nil, 0); err != nil {
		return fail(err)
	}
	connection := os.NewFile(uintptr(pair[0]), "delegation")
	defer func() { _ = connection.Close() }()
	directory, err := os.Getwd()
	if err != nil {
		return fail(err)
	}
	request := Request{Version: Version, Arguments: arguments, Directory: directory, Input: carriesData(input)}
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		// Internal delegation variables belong to this caller and must never be forwarded to a started uio.
		if !IsInternalVariable(name) {
			request.Environment = append(request.Environment, entry)
		}
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		return fail(err)
	}
	lock := &sync.Mutex{}
	if err = (frameWriter{connection, frameRequest, lock}).writeLocked(encoded); err != nil {
		return fail(err)
	}
	if request.Input {
		go func() {
			// A failed copy ends the input early; the started uio then reads what arrived, as it would from a closed pipe.
			_, _ = io.Copy(frameWriter{connection, frameInput, lock}, input)
			_ = frameWriter{connection, frameInputEnd, lock}.writeLocked(nil)
		}()
	}
	for {
		kind, payload, err := readFrame(connection)
		if err != nil {
			return fail(errors.New("the run stopped before the command finished"))
		}
		switch kind {
		case frameAccepted:
			release()
		case frameOutput:
			_, _ = output.Write(payload)
		case frameError:
			_, _ = errorOutput.Write(payload)
		case frameExit:
			if len(payload) < 4 {
				return fail(errors.New("invalid exit status"))
			}
			if signalName := string(payload[4:]); signalName != "" {
				_, _ = fmt.Fprintf(errorOutput, "uio: killed by %s\n", signalName)
			}
			return int(binary.BigEndian.Uint32(payload))
		}
	}
}

// writeLocked sends one frame under the writer's lock, also when the payload is empty.
func (writer frameWriter) writeLocked(payload []byte) error {
	writer.lock.Lock()
	defer writer.lock.Unlock()
	return writeFrame(writer.connection, writer.kind, payload)
}

// carriesData reports whether standard input is a pipe, a socket or a file. A terminal or /dev/null carries no prompt input.
func carriesData(input *os.File) bool {
	info, err := input.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice == 0
}

// socketPair makes a connected pair of Unix stream sockets that close when a program starts. The fork lock keeps another goroutine from starting a program between the two steps, which would give it a copy of the sockets and keep them from ever reporting end of file.
func socketPair() ([2]int, error) {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		return pair, err
	}
	unix.CloseOnExec(pair[0])
	unix.CloseOnExec(pair[1])
	return pair, nil
}

// Starter checks a request and builds the command that serves it, without starting it. It may replace the directory with its resolved form. An error refuses the request and reaches the caller as its message.
type Starter func(*Request) (*exec.Cmd, error)

// Listen makes the socket pair a Bash call inherits: the first end stays with the supervisor for Serve, the second is passed to the command.
func Listen() (*os.File, *os.File, error) {
	pair, err := socketPair()
	if err != nil {
		return nil, nil, err
	}
	return os.NewFile(uintptr(pair[0]), "delegation"), os.NewFile(uintptr(pair[1]), "delegation"), nil
}

// Serve receives request sockets on listener until every command holding the other end has closed it, and serves each in its own goroutine. Serve owns listener and closes it when it returns; closing it earlier could let a later socket reuse its descriptor number while Serve still reads from it.
func Serve(listener *os.File, start Starter) {
	defer func() { _ = listener.Close() }()
	descriptor := int(listener.Fd())
	for {
		received, err := receive(descriptor)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return
		}
		for _, socket := range received {
			go serve(os.NewFile(uintptr(socket), "delegation"), start)
		}
	}
}

// receive waits for the next request and returns the sockets passed with it, marked to close when a program starts. It waits outside the fork lock and receives inside it, so no program can start while a received socket is still inheritable; io.EOF means every sender has gone.
func receive(descriptor int) ([]int, error) {
	waiting := []unix.PollFd{{Fd: int32(descriptor), Events: unix.POLLIN}}
	if _, err := unix.Poll(waiting, -1); err != nil {
		return nil, err
	}
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	data := make([]byte, 1)
	control := make([]byte, unix.CmsgSpace(4))
	// One byte at a time keeps each passed socket with the byte it was sent with.
	count, controlCount, _, _, err := unix.Recvmsg(descriptor, data, control, unix.MSG_DONTWAIT)
	if errors.Is(err, unix.EAGAIN) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, io.EOF
	}
	messages, err := unix.ParseSocketControlMessage(control[:controlCount])
	if err != nil {
		return nil, nil
	}
	var sockets []int
	for _, message := range messages {
		rights, err := unix.ParseUnixRights(&message)
		if err != nil {
			continue
		}
		for _, socket := range rights {
			unix.CloseOnExec(socket)
			sockets = append(sockets, socket)
		}
	}
	return sockets, nil
}

// stopGrace is how long a started uio gets to finish its run after the caller went away, before it is killed. It is the grace period of every other stop too.
const stopGrace = procinfo.StopGrace

// serve runs one request. When the caller goes away, for example because its Bash call timed out, the started uio gets SIGTERM, so it ends its run as it would on Ctrl+C, and SIGKILL if it is still running after stopGrace.
func serve(connection *os.File, start Starter) {
	defer func() { _ = connection.Close() }()
	lock := &sync.Mutex{}
	// A refusal reads as the same refusal would read from a uio started directly: "error: " and the message, with the same exit code.
	refuse := func(message string, code int) {
		_, _ = frameWriter{connection, frameError, lock}.Write([]byte("error: " + message + "\n"))
		status := make([]byte, 4)
		binary.BigEndian.PutUint32(status, uint32(code))
		_ = frameWriter{connection, frameExit, lock}.writeLocked(status)
	}
	kind, payload, err := readFrame(connection)
	if err != nil || kind != frameRequest {
		return
	}
	if err = (frameWriter{connection, frameAccepted, lock}).writeLocked(nil); err != nil {
		return
	}
	var request Request
	if err = json.Unmarshal(payload, &request); err != nil {
		refuse("invalid delegation request", 2)
		return
	}
	if request.Version != Version {
		refuse(fmt.Sprintf("this uio sends delegation requests of version %d, but the run's uio reads version %d; run the same uio build inside and outside the shell sandbox", request.Version, Version), 2)
		return
	}
	command, err := start(&request)
	if err != nil {
		request.CloseBound()
		// A refusal is exit code 5 unless the check chose another, such as the usage code for arguments that do not parse.
		code := 5
		var coded interface{ ExitCode() int }
		if errors.As(err, &coded) {
			code = coded.ExitCode()
		}
		refuse(err.Error(), code)
		return
	}
	command.Stdout = frameWriter{connection, frameOutput, lock}
	command.Stderr = frameWriter{connection, frameError, lock}
	var inputWriter io.WriteCloser
	if request.Input {
		if inputWriter, err = command.StdinPipe(); err != nil {
			request.CloseBound()
			refuse(err.Error(), 1)
			return
		}
	}
	err = command.Start()
	request.CloseBound()
	if err != nil {
		refuse(err.Error(), 1)
		return
	}
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		for {
			kind, payload, err := readFrame(connection)
			if err != nil {
				return
			}
			if inputWriter == nil {
				continue
			}
			switch kind {
			case frameInput:
				// A started uio that stopped reading early only loses input it did not want.
				_, _ = inputWriter.Write(payload)
			case frameInputEnd:
				_ = inputWriter.Close()
			}
		}
	}()
	finished := make(chan error, 1)
	go func() { finished <- command.Wait() }()
	var result error
	select {
	case result = <-finished:
	case <-gone:
		_ = command.Process.Signal(syscall.SIGTERM)
		// The caller is gone, so the exit status has no reader and is dropped.
		select {
		case result = <-finished:
		case <-time.After(stopGrace):
			_ = command.Process.Kill()
			result = <-finished
		}
		_ = result
		return
	}
	code, signalName, ok := procinfo.ExitStatus(result)
	if !ok {
		code = 1
	}
	// The name of a signal that killed the started uio follows the code, so the caller can say what stopped it.
	status := binary.BigEndian.AppendUint32(nil, uint32(code))
	_ = frameWriter{connection, frameExit, lock}.writeLocked(append(status, signalName...))
}
