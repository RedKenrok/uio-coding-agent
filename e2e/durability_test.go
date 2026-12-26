package e2e

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/buildinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// TestKillAtEveryBoundary kills the process at each named pause point of a run. It then checks that the next invocation recovers: no unfinished run, no tool call without a result, and a recovery marker where one is needed.
func TestKillAtEveryBoundary(t *testing.T) {
	for _, point := range []string{"after_admission", "before_request", "mid_stream", "after_assistant_turn", "after_tool_started", "mid_tool", "after_tool_result", "before_finish"} {
		t.Run(point, func(t *testing.T) {
			fixture := setup(t)
			prompt := "fake:tools"
			if point == "before_finish" {
				prompt = "hello"
			}
			command, _ := paused(fixture, point, prompt)
			// Cleanup may race a process that has already exited.
			_ = command.Process.Kill()
			// These processes are deliberately stopped; their exit errors are expected.
			_ = command.Wait()
			fixture.run(0, "--trust", "continued")
			fixture.run(0, "continued again")
			database := fixture.database()
			var unfinished, missing, recovered, markers int
			for _, check := range []struct {
				query  string
				target *int
			}{{`SELECT count(*) FROM runs WHERE finished_at_ms IS NULL`, &unfinished}, {`SELECT count(*) FROM tool_calls t WHERE NOT EXISTS(SELECT 1 FROM events e WHERE e.run_id=t.run_id AND e.call_id=t.call_id AND e.kind='tool_result')`, &missing}, {`SELECT count(*) FROM events WHERE kind='notice' AND json_extract(payload_json,'$.reason')='run_recovered'`, &recovered}, {`SELECT count(*) FROM events WHERE kind='run_finished'`, &markers}} {
				if err := database.QueryRow(check.query).Scan(check.target); err != nil {
					t.Fatal(err)
				}
			}
			if unfinished != 0 || missing != 0 || recovered != 1 || markers != 3 {
				t.Fatal(unfinished, missing, recovered, markers)
			}
			rows, err := database.Query(`SELECT e.payload_json FROM events e JOIN runs r ON r.id=e.run_id WHERE e.kind='tool_result' AND r.id=(SELECT id FROM runs ORDER BY rowid LIMIT 1) ORDER BY e.id`)
			if err != nil {
				t.Fatal(err)
			}
			// The operation's result is already determined; closing this handle is cleanup only.
			defer func() { _ = rows.Close() }()
			var statuses []string
			for rows.Next() {
				var payload string
				if err := rows.Scan(&payload); err != nil {
					t.Fatal(err)
				}
				var decoded struct {
					Result core.Result `json:"result"`
				}
				if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
					t.Fatal(err)
				}
				statuses = append(statuses, string(decoded.Result.Status))
			}
			want := []string{}
			switch point {
			case "after_assistant_turn":
				want = []string{"not_run", "not_run"}
			case "after_tool_started", "mid_tool":
				want = []string{"unknown", "not_run"}
			case "after_tool_result":
				want = []string{"completed", "not_run"}
			}
			if strings.Join(statuses, ",") != strings.Join(want, ",") {
				t.Fatal(statuses, want)
			}
		})
	}
}

// TestAtomicAdmissionAndMigration kills the process just before the migration commit and just before the admission commit. A killed migration must leave no tables behind, and in both cases the next invocation must succeed with exactly one run start and one user message, so the killed attempt left nothing half done.
func TestAtomicAdmissionAndMigration(t *testing.T) {
	for _, point := range []string{"before_migration_commit", "before_admission_commit"} {
		t.Run(point, func(t *testing.T) {
			fixture := setup(t)
			command, _ := paused(fixture, point, "hello")
			// Cleanup may race a process that has already exited.
			_ = command.Process.Kill()
			// These processes are deliberately stopped; their exit errors are expected.
			_ = command.Wait()
			if point == "before_migration_commit" {
				fixture.snapshot(0)
				// A killed initializer must leave no partial schema behind for the next process to trust.
				var version, tables int
				if err := fixture.database().QueryRow(`SELECT (SELECT user_version FROM pragma_user_version),(SELECT count(*) FROM sqlite_master WHERE type='table')`).Scan(&version, &tables); err != nil {
					t.Fatal(err)
				}
				if version != 0 || tables != 0 {
					t.Fatal("partial migration", version, tables)
				}
			}
			fixture.run(0, "--trust", "next")
			database := fixture.database()
			var starts, users int
			if err := database.QueryRow(`SELECT count(*) FROM events WHERE kind='run_started'`).Scan(&starts); err != nil {
				t.Fatal(err)
			}
			if err := database.QueryRow(`SELECT count(*) FROM events WHERE kind='user_message'`).Scan(&users); err != nil {
				t.Fatal(err)
			}
			if starts != 1 || users != 1 {
				t.Fatal(starts, users)
			}
		})
	}
}

// TestConcurrentFreshOpen starts many invocations at once on an empty data directory. All must succeed, and the database must end with the current schema version, incremental auto-vacuum and WAL journal mode, as if one process had created it.
func TestConcurrentFreshOpen(t *testing.T) {
	fixture := setup(t)
	var commands []*exec.Cmd
	for i := 0; i < 24; i++ {
		command := fixture.command("--trust", "--name", fmt.Sprintf("n%d", i), "hello")
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		commands = append(commands, command)
	}
	for _, command := range commands {
		if err := command.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	database := fixture.database()
	var version, vacuum int
	var mode string
	if err := database.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRow(`PRAGMA auto_vacuum`).Scan(&vacuum); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if version != buildinfo.Schema || vacuum != 2 || mode != "wal" {
		t.Fatal(version, vacuum, mode)
	}
}

// Two processes that find the same empty database both need to initialize it. The second one must wait while the first holds its uncommitted schema, then accept that schema.
func TestTwoProcessesInitializeEmptyDatabase(t *testing.T) {
	fixture := setup(t)
	first, ready := paused(fixture, "before_migration_commit", "first")
	second := fixture.command("--trust", "--new", "second")
	var stderr bytes.Buffer
	second.Stderr = &stderr
	if err := second.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- second.Wait() }()
	select {
	case err := <-done:
		t.Fatalf("second process finished before the schema committed: %v %s", err, &stderr)
	case <-time.After(300 * time.Millisecond):
	}
	if err := os.WriteFile(ready+".release", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := first.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err, stderr.String())
	}
	var version, conversations int
	if err := fixture.database().QueryRow(`SELECT (SELECT user_version FROM pragma_user_version),(SELECT count(*) FROM conversations)`).Scan(&version, &conversations); err != nil {
		t.Fatal(err)
	}
	if version != buildinfo.Schema || conversations != 2 {
		t.Fatal(version, conversations)
	}
}

// Many processes opening an initialized database at once each check the schema under the shared write lock; none may reject the database or lose its own conversation.
func TestConcurrentExistingOpen(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "--new", "seed")
	var commands []*exec.Cmd
	for i := 0; i < 24; i++ {
		command := fixture.command("--trust", "--name", fmt.Sprintf("n%d", i), "hello")
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		commands = append(commands, command)
	}
	for _, command := range commands {
		if err := command.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	var conversations int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM conversations`).Scan(&conversations); err != nil {
		t.Fatal(err)
	}
	if conversations != 25 {
		t.Fatal(conversations)
	}
}

// TestVersionDoesNotInitializeStorage protects the rule that printing the version never creates the data directory.
func TestVersionDoesNotInitializeStorage(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--version", "--verbose")
	if _, err := os.Stat(fixture.dataDirectory); !os.IsNotExist(err) {
		t.Fatal("version created database", err)
	}
}

// TestDurabilityFailureAfterTool makes the write of a completed tool result fail after the tool ran. The run must exit with code 1, and the database must hold no tool call without a result and no unfinished run.
func TestDurabilityFailureAfterTool(t *testing.T) {
	fixture := setup(t)
	command, path := paused(fixture, "after_assistant_turn", "fake:tools")
	database := fixture.database()
	_, err := database.Exec(`CREATE TRIGGER fail_completed_result BEFORE INSERT ON events WHEN NEW.kind='tool_result' AND json_extract(NEW.payload_json,'$.result.status')='completed' BEGIN SELECT RAISE(ABORT,'simulated result write failure'); END`)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".release", nil, 0600); err != nil {
		t.Fatal(err)
	}
	err = command.Wait()
	if exitError := (*exec.ExitError)(nil); !errors.As(err, &exitError) || exitError.ExitCode() != 1 {
		t.Fatal(err)
	}
	var missing, unfinished int
	if err := database.QueryRow(`SELECT count(*) FROM tool_calls t WHERE NOT EXISTS(SELECT 1 FROM events e WHERE e.run_id=t.run_id AND e.call_id=t.call_id AND e.kind='tool_result')`).Scan(&missing); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRow(`SELECT count(*) FROM runs WHERE finished_at_ms IS NULL`).Scan(&unfinished); err != nil {
		t.Fatal(err)
	}
	if missing != 0 || unfinished != 0 {
		t.Fatal(missing, unfinished)
	}
}

// TestFailedFinalizationKeepsProtection makes the final write of a run fail. The command exits with code 1 and keeps its lease and the unfinished run, so nothing else can claim the conversation. Once the fault is removed, the next command recovers and finishes the run.
func TestFailedFinalizationKeepsProtection(t *testing.T) {
	fixture := setup(t)
	command, path := paused(fixture, "before_finish", "hello")
	database := fixture.database()
	_, err := database.Exec(`CREATE TRIGGER fail_finish BEFORE INSERT ON events WHEN NEW.kind='run_finished' BEGIN SELECT RAISE(ABORT,'simulated database failure'); END`)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".release", nil, 0600); err != nil {
		t.Fatal(err)
	}
	err = command.Wait()
	if exitError := (*exec.ExitError)(nil); !errors.As(err, &exitError) || exitError.ExitCode() != 1 {
		t.Fatal(err)
	}
	var leases, unfinished int
	if err := database.QueryRow(`SELECT count(*) FROM leases`).Scan(&leases); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRow(`SELECT count(*) FROM runs WHERE finished_at_ms IS NULL`).Scan(&unfinished); err != nil {
		t.Fatal(err)
	}
	if leases != 1 || unfinished != 1 {
		t.Fatal(leases, unfinished)
	}
	if _, err := database.Exec(`DROP TRIGGER fail_finish`); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "recovered")
	if err := database.QueryRow(`SELECT count(*) FROM runs WHERE finished_at_ms IS NULL`).Scan(&unfinished); err != nil {
		t.Fatal(err)
	}
	if unfinished != 0 {
		t.Fatal(unfinished)
	}
}

// TestUnverifiableToolBlocksContinuation protects against double execution: when a killed tool process cannot be verified as stopped, the conversation refuses to continue.
func TestUnverifiableToolBlocksContinuation(t *testing.T) {
	fixture := setup(t)
	command, _ := paused(fixture, "mid_tool", "fake:tools")
	database := fixture.database()
	var processID, start int64
	if err := database.QueryRow(`SELECT supervisor_pid,supervisor_start_us FROM tool_processes`).Scan(&processID, &start); err != nil {
		t.Fatal(err)
	}
	// Cleanup may race a process that has already exited.
	_ = command.Process.Kill()
	// These processes are deliberately stopped; their exit errors are expected.
	_ = command.Wait()
	if _, err := database.Exec(`UPDATE tool_processes SET supervisor_pid=-1`); err != nil {
		t.Fatal(err)
	}
	fixture.run(1, "must not be admitted")
	var runs, unfinished int
	if err := database.QueryRow(`SELECT count(*) FROM runs`).Scan(&runs); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRow(`SELECT count(*) FROM runs WHERE finished_at_ms IS NULL`).Scan(&unfinished); err != nil {
		t.Fatal(err)
	}
	if runs != 1 || unfinished != 1 {
		t.Fatal(runs, unfinished)
	}
	var state string
	if err := database.QueryRow(`SELECT state FROM tool_processes`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "unverifiable" {
		t.Fatal(state)
	}
	if _, err := database.Exec(`UPDATE tool_processes SET supervisor_pid=?,supervisor_start_us=?`, processID, start); err != nil {
		t.Fatal(err)
	}
	fixture.run(0, "continued after repair")
}

// TestEveryToolHelperIsReaped checks that after a run with two tool calls both recorded supervisor processes are gone and marked as exited, so no helper process leaks.
func TestEveryToolHelperIsReaped(t *testing.T) {
	fixture := setup(t)
	fixture.run(0, "--trust", "fake:tools")
	database := fixture.database()
	rows, err := database.Query(`SELECT boot_id,supervisor_pid,supervisor_start_us,state FROM tool_processes`)
	if err != nil {
		t.Fatal(err)
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var id procinfo.Identity
		var state string
		if err := rows.Scan(&id.Boot, &id.PID, &id.Start, &state); err != nil {
			t.Fatal(err)
		}
		alive, err := procinfo.Alive(id)
		if err != nil || alive || state != "exited" {
			t.Fatal(id, alive, state, err)
		}
		count++
	}
	if count != 2 {
		t.Fatal(count)
	}
}

// A call refused while tool access is revoked is stored like any other result, so after a hard kill the next request replays the refusal unchanged and adds no access notice.
func TestRefusedCallReplaysAfterKill(t *testing.T) {
	fixture := setup(t)
	ready := filepath.Join(filepath.Dir(fixture.dataDirectory), "ready-refused")
	command := fixture.command("--tools=off", "fake:tools")
	command.Env = append(command.Env, "UIO_TEST_PAUSE=after_tool_result", "UIO_TEST_READY="+ready)
	command.Stdout, command.Stderr = io.Discard, io.Discard
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waitFile(t, ready)
	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	// The process was killed on purpose; its exit error is expected.
	_ = command.Wait()
	var refusal string
	if err := fixture.database().QueryRow(`SELECT payload_json FROM events WHERE kind='tool_result' ORDER BY id LIMIT 1`).Scan(&refusal); err != nil {
		t.Fatal(err)
	}
	const text = "Tool access is revoked for this turn; the command was not run."
	if !strings.Contains(refusal, text) || !strings.Contains(refusal, `"not_run"`) {
		t.Fatal(refusal)
	}
	request := filepath.Join(filepath.Dir(fixture.dataDirectory), "request.json")
	next := fixture.command("--tools=off", "after the kill")
	next.Env = append(next.Env, "UIO_TEST_REQUEST="+request)
	if output, err := next.CombinedOutput(); err != nil {
		t.Fatal(string(output), err)
	}
	content, err := os.ReadFile(request)
	if err != nil {
		t.Fatal(err)
	}
	var segments []core.Segment
	if err := json.Unmarshal(content, &segments); err != nil {
		t.Fatal(err)
	}
	refused := 0
	for _, segment := range segments {
		if segment.Role == core.SegmentToolResults && bytes.Contains(segment.JSON, []byte(text)) {
			refused++
		}
	}
	last := segments[len(segments)-1]
	if refused != 1 || !bytes.Contains(last.JSON, []byte(`User request\nafter the kill`)) || bytes.Contains(last.JSON, []byte("Tool access has been")) {
		t.Fatal(refused, string(last.JSON))
	}
	var processes int
	if err := fixture.database().QueryRow(`SELECT count(*) FROM tool_processes`).Scan(&processes); err != nil || processes != 0 {
		t.Fatal("refusal started a supervisor", processes, err)
	}
}
