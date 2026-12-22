package delegate

import (
	"encoding/binary"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// served starts Serve with a starter that runs the request's arguments as a shell script, and returns the descriptor a caller forwards through.
func served(t *testing.T, start Starter) int {
	t.Helper()
	listener, callerEnd, err := Listen()
	if err != nil {
		t.Fatal(err)
	}
	// Closing the caller's end ends Serve, which closes its own end.
	t.Cleanup(func() { _ = callerEnd.Close() })
	go Serve(listener, start)
	return int(callerEnd.Fd())
}

// shellStarter runs the first argument with sh.
func shellStarter(request *Request) (*exec.Cmd, error) {
	command := exec.Command("sh", "-c", request.Arguments[0])
	command.Dir = request.Directory
	return command, nil
}

// forward runs Forward with the given input and returns the output, the error output and the status.
func forward(t *testing.T, descriptor int, input *os.File, arguments ...string) (string, string, int) {
	t.Helper()
	folder := t.TempDir()
	output, err := os.Create(filepath.Join(folder, "output"))
	if err != nil {
		t.Fatal(err)
	}
	errorOutput, err := os.Create(filepath.Join(folder, "error"))
	if err != nil {
		t.Fatal(err)
	}
	code := Forward(descriptor, arguments, input, output, errorOutput)
	_ = output.Close()
	_ = errorOutput.Close()
	outputText, _ := os.ReadFile(output.Name())
	errorText, _ := os.ReadFile(errorOutput.Name())
	return string(outputText), string(errorText), code
}

// TestForwardStreamsAndStatus protects the protocol: standard input reaches the started command when the caller has piped input, output and error output come back on their own streams, and the exit status passes through. A command killed by a signal gives 128 plus the signal number and names the signal, as a shell reports it.
func TestForwardStreamsAndStatus(t *testing.T) {
	descriptor := served(t, shellStarter)
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = writer.WriteString("piped\n"); _ = writer.Close() }()
	output, errorOutput, code := forward(t, descriptor, reader, "read line; echo \"got $line\"; echo warning >&2; exit 7")
	if output != "got piped\n" || errorOutput != "warning\n" || code != 7 {
		t.Fatalf("output %q, error %q, code %d", output, errorOutput, code)
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	// Without piped input the started command reads end of file at once, as from /dev/null.
	if output, errorOutput, code := forward(t, descriptor, null, "cat; echo done"); output != "done\n" || code != 0 {
		t.Fatalf("output %q, error %q, code %d", output, errorOutput, code)
	}
	if _, errorOutput, code := forward(t, descriptor, null, "kill -KILL $$"); code != 128+int(unix.SIGKILL) || errorOutput != "uio: killed by SIGKILL\n" {
		t.Fatalf("error %q, code %d", errorOutput, code)
	}
}

// codedError is a refusal that chooses its own exit code, like the usage error of arguments that do not parse.
type codedError struct{ code int }

// Error returns a fixed message.
func (codedError) Error() string { return "coded refusal" }

// ExitCode returns the chosen code.
func (refusal codedError) ExitCode() int { return refusal.code }

// TestForwardRefusal protects the refusal path: a starter error reaches the caller as an error with the refusal status 5, or with the code the error carries, as a direct refusal reads, and nothing runs.
func TestForwardRefusal(t *testing.T) {
	null, _ := os.Open(os.DevNull)
	defer func() { _ = null.Close() }()
	descriptor := served(t, func(*Request) (*exec.Cmd, error) { return nil, os.ErrPermission })
	_, errorOutput, code := forward(t, descriptor, null, "true")
	if code != 5 || !strings.HasPrefix(errorOutput, "error: ") {
		t.Fatalf("error %q, code %d", errorOutput, code)
	}
	descriptor = served(t, func(*Request) (*exec.Cmd, error) { return nil, codedError{2} })
	_, errorOutput, code = forward(t, descriptor, null, "true")
	if code != 2 || errorOutput != "error: coded refusal\n" {
		t.Fatalf("error %q, code %d", errorOutput, code)
	}
}

// TestOtherVersionIsRefused protects the version check: a request from a uio build of another protocol version is refused with a message that names both versions, and nothing runs.
func TestOtherVersionIsRefused(t *testing.T) {
	pair, err := socketPair()
	if err != nil {
		t.Fatal(err)
	}
	caller := os.NewFile(uintptr(pair[0]), "caller")
	defer func() { _ = caller.Close() }()
	go serve(os.NewFile(uintptr(pair[1]), "supervisor"), func(*Request) (*exec.Cmd, error) {
		t.Error("a request of another version was started")
		return nil, os.ErrPermission
	})
	encoded, err := json.Marshal(Request{Version: Version + 1, Arguments: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = writeFrame(caller, frameRequest, encoded); err != nil {
		t.Fatal(err)
	}
	message, code := "", -1
	for code < 0 {
		kind, payload, err := readFrame(caller)
		if err != nil {
			t.Fatal(err)
		}
		switch kind {
		case frameError:
			message += string(payload)
		case frameExit:
			code = int(binary.BigEndian.Uint32(payload))
		}
	}
	if code != 2 || !strings.Contains(message, "version "+strconv.Itoa(Version+1)) {
		t.Fatalf("error %q, code %d", message, code)
	}
}

// TestCallerGoneStopsCommand protects cleanup: when the caller disappears, for example because its Bash call timed out, the started command is stopped instead of running on unseen.
func TestCallerGoneStopsCommand(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "pid")
	listener, callerEnd, err := Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = callerEnd.Close() }()
	go Serve(listener, shellStarter)
	pair, err := socketPair()
	if err != nil {
		t.Fatal(err)
	}
	if err = unix.Sendmsg(int(callerEnd.Fd()), []byte{1}, unix.UnixRights(pair[1]), nil, 0); err != nil {
		t.Fatal(err)
	}
	connection := os.NewFile(uintptr(pair[0]), "caller")
	encoded, _ := json.Marshal(Request{Version: Version, Arguments: []string{"echo $$ > " + marker + "; exec sleep 60"}, Directory: "/"})
	if err = writeFrame(connection, frameRequest, encoded); err != nil {
		t.Fatal(err)
	}
	var pid int
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if content, err := os.ReadFile(marker); err == nil && strings.HasSuffix(string(content), "\n") {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(content)))
			break
		}
	}
	if pid == 0 {
		t.Fatal("the command did not start")
	}
	// The caller's copy of the passed end stays open until the request was taken, as Forward keeps it (see there), and closes with the caller.
	_ = unix.Close(pair[1])
	_ = connection.Close()
	for deadline := time.Now().Add(stopGrace + 2*time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if unix.Kill(pid, 0) != nil {
			return
		}
	}
	t.Fatal("the command kept running after its caller went away")
}
