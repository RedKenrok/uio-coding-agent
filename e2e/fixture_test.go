package e2e

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

var binary string

// parallelTests tracks tests already marked parallel so calling setup(t) more than once in one test never calls t.Parallel twice.
var parallelTests sync.Map

// TestMain builds the uio binary once for the whole package unless UIO_TEST_BINARY names a prebuilt one, so every test runs the real executable. The build adds the uio_test tag, because the tests reach crash boundaries, lowered limits and the fake tool through hooks that release builds leave out.
func TestMain(testMain *testing.M) {
	binary = os.Getenv("UIO_TEST_BINARY")
	if binary == "" {
		directory, err := os.MkdirTemp("", "uio-e2e-build-")
		if err != nil {
			panic(err)
		}
		binary = filepath.Join(directory, "uio")
		command := exec.Command("go", "build", "-tags", "sqlite_omit_load_extension uio_test", "-o", binary, "./cmd/uio")
		command.Dir = ".."
		if output, err := command.CombinedOutput(); err != nil {
			panic(string(output))
		}
		code := testMain.Run()
		// Temporary artifacts do not affect the completed test result.
		_ = os.RemoveAll(directory)
		os.Exit(code)
	}
	os.Exit(testMain.Run())
}

// testFixture is an isolated uio installation for one test: its own data directory, working directory and shell key. Every command runs the real binary against it.
type testFixture struct {
	t                                    *testing.T
	dataDirectory, workingDirectory, key string
	// limits lowers fixed safety bounds through UIO_TEST_LIMITS so tests reach them quickly.
	limits string
}

// setup creates a fixture in a temporary directory and marks the test parallel because each fixture uses isolated paths and environment variables. Symbolic links are resolved first so paths compare equal to what the binary reports.
func setup(t *testing.T) *testFixture {
	t.Helper()
	if _, loaded := parallelTests.LoadOrStore(t, struct{}{}); !loaded {
		t.Parallel()
		t.Cleanup(func() { parallelTests.Delete(t) })
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workingDirectory := filepath.Join(root, "project")
	if err = os.Mkdir(workingDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	return &testFixture{t: t, dataDirectory: filepath.Join(root, "data"), workingDirectory: workingDirectory, key: "test-shell"}
}

// systemPath returns the PATH of the tests with the system folders first. A developer's PATH can start with a folder of wrappers, such as a guarded rm, which the sandbox refuses to run because it lies in the home folder.
func systemPath() string {
	return "/usr/bin:/bin:/usr/sbin:/sbin:" + os.Getenv("PATH")
}

// providerKeys are the variables that hold the keys of the built-in providers. A key from the developer's shell would change which model uio chooses.
var providerKeys = []string{"OPENAI_API_KEY=", "ANTHROPIC_API_KEY=", "GEMINI_API_KEY=", "OPENROUTER_API_KEY="}

// command builds a uio invocation for the fixture with a clean environment, so settings from the developer's own shell or terminal never leak into the test.
func (fixture *testFixture) command(arguments ...string) *exec.Cmd {
	crossProcessBoundary()
	command := exec.Command(binary, arguments...)
	command.Dir = fixture.workingDirectory
	// Piped stdio still inherits /dev/tty from an interactive test runner. Only explicit PTY tests should have a controlling terminal.
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	environment := []string{}
	for _, variable := range os.Environ() {
		isProviderKey := slices.ContainsFunc(providerKeys, func(key string) bool { return strings.HasPrefix(variable, key) })
		if !isProviderKey && !strings.HasPrefix(variable, "UIO_") && !strings.HasPrefix(variable, "XDG_CONFIG_HOME=") {
			environment = append(environment, variable)
		}
	}
	command.Env = append(environment, "PATH="+systemPath(), "XDG_CONFIG_HOME="+filepath.Join(filepath.Dir(fixture.dataDirectory), "config"), "UIO_DATA_DIR="+fixture.dataDirectory, "UIO_SHELL_KEY="+fixture.key, "UIO_TEST_MODEL=fake/echo", "UIO_TEST_OIU_ENDPOINT="+filepath.Join(filepath.Dir(fixture.dataDirectory), "oiu-endpoint.json"))
	if fixture.limits != "" {
		command.Env = append(command.Env, "UIO_TEST_LIMITS="+fixture.limits)
	}
	return command
}

// processBoundary guards nothing by itself; crossProcessBoundary uses it to order memory accesses.
var processBoundary sync.Mutex

// crossProcessBoundary tells the race detector about an order that it cannot see. A test starts uio, uio sends its requests to a fake server in the test process, and uio ends before the test reads what the server recorded. That order runs through another process, so the test and the server each call this function on their side of it.
func crossProcessBoundary() {
	processBoundary.Lock()
	defer processBoundary.Unlock()
}

// run executes uio, fails the test unless the exit code is the expected one, and returns the standard output and standard error.
func (fixture *testFixture) run(code int, arguments ...string) (string, string) {
	fixture.t.Helper()
	command := fixture.command(arguments...)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	crossProcessBoundary()
	got := 0
	if err != nil {
		if exitError := (*exec.ExitError)(nil); errors.As(err, &exitError) {
			got = exitError.ExitCode()
		} else {
			fixture.t.Fatal(err)
		}
	}
	if got != code {
		fixture.t.Fatalf("%q exit %d want %d: %s / %s", arguments, got, code, &stdout, &stderr)
	}
	return stdout.String(), stderr.String()
}

// database opens the fixture's SQLite database for direct inspection. It is closed when the test ends.
func (fixture *testFixture) database() *sql.DB {
	fixture.t.Helper()
	database, err := sql.Open("sqlite3", filepath.Join(fixture.dataDirectory, "uio.db")+"?_foreign_keys=on&_busy_timeout=5000")
	if err != nil {
		fixture.t.Fatal(err)
	}
	fixture.t.Cleanup(func() { // The operation's result is already determined; closing this handle is cleanup only.
		_ = database.Close()
	})
	return database
}

// status runs the status command and decodes its JSON output.
func (fixture *testFixture) status() store.Conversation {
	fixture.t.Helper()
	output, _ := fixture.run(0, "status", "--json")
	var conversation store.Conversation
	if err := member(output, "conversation", &conversation); err != nil {
		fixture.t.Fatal(output, err)
	}
	return conversation
}

// events runs the history command and decodes its JSON output.
func (fixture *testFixture) events() []core.Event {
	fixture.t.Helper()
	output, _ := fixture.run(0, "history", "--json")
	var events []core.Event
	if err := member(output, "events", &events); err != nil {
		fixture.t.Fatal(err)
	}
	return events
}

// member decodes one top-level member of a command's JSON result into target. Every result is an object, so a list sits in a named member such as events or requests.
func member(output, name string, target any) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(output), &object); err != nil {
		return err
	}
	raw, ok := object[name]
	if !ok {
		return fmt.Errorf("no member %q in %s", name, output)
	}
	return json.Unmarshal(raw, target)
}

// waitFile blocks until the path exists and fails the test after a timeout.
func waitFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("pause was not reached", path)
}

// paused starts uio with a test pause point and returns once the process has reached it, together with the path of the readiness file. The process is killed when the test ends if it is still running.
func paused(fixture *testFixture, point, prompt string) (*exec.Cmd, string) {
	fixture.t.Helper()
	path := filepath.Join(filepath.Dir(fixture.dataDirectory), "ready-"+point)
	command := fixture.command("--trust", prompt)
	command.Env = append(command.Env, "UIO_TEST_PAUSE="+point, "UIO_TEST_READY="+path)
	command.Stdout = io.Discard
	command.Stderr = io.Discard
	if err := command.Start(); err != nil {
		fixture.t.Fatal(err)
	}
	fixture.t.Cleanup(func() {
		if command.ProcessState == nil {
			// Cleanup may race a process that has already exited.
			_ = command.Process.Kill()
			// These processes are deliberately stopped; their exit errors are expected.
			_ = command.Wait()
		}
	})
	waitFile(fixture.t, path)
	return command, path
}

// waitUntil polls the condition for a default period and fails the test if it never holds.
func waitUntil(t *testing.T, condition func() bool) {
	t.Helper()
	waitUntilFor(t, 5*time.Second, condition)
}

// waitUntilFor polls the condition until it holds and fails the test when the limit passes first.
func waitUntilFor(t *testing.T, limit time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timeout waiting for fixture")
}
