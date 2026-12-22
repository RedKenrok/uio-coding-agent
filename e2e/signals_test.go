package e2e

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"testing"
)

// TestSignalsAndPartial stops a run in the middle of a streamed response with each of SIGINT, SIGTERM and SIGHUP. The command exits with 128 plus the signal number (130, 143 or 129), as shells report it, the history holds one partial answer without tool calls and one finished run, and the next prompt works.
func TestSignalsAndPartial(t *testing.T) {
	for _, signal := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(fmt.Sprint(signal), func(t *testing.T) {
			fixture := setup(t)
			command, _ := paused(fixture, "mid_stream", "fake:tools")
			if err := command.Process.Signal(signal); err != nil {
				t.Fatal(err)
			}
			err := command.Wait()
			if exitError := (*exec.ExitError)(nil); !errors.As(err, &exitError) || exitError.ExitCode() != 128+int(signal) {
				t.Fatal(err)
			}
			events := fixture.events()
			partial, finished := 0, 0
			for _, event := range events {
				if event.Kind == "notice" && strings.Contains(string(event.Payload), `"reason":"assistant_partial"`) {
					partial++
					if strings.Contains(string(event.Payload), `"calls"`) {
						t.Fatal("partial calls")
					}
				}
				if event.Kind == "run_finished" {
					finished++
				}
			}
			if partial != 1 || finished != 1 {
				t.Fatal(partial, finished)
			}
			fixture.run(0, "next")
		})
	}
}

// TestCancelBetweenCallsAndLimits protects run endings. A SIGTERM between tool calls keeps both tool results. A step limit ends with exit code 4, a provider failure with exit code 1, and no run stays unfinished.
func TestCancelBetweenCallsAndLimits(t *testing.T) {
	fixture := setup(t)
	command, _ := paused(fixture, "after_tool_result", "fake:tools")
	if err := command.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	// These processes are deliberately stopped; their exit errors are expected.
	_ = command.Wait()
	database := fixture.database()
	var count int
	if err := database.QueryRow(`SELECT count(*) FROM events WHERE kind='tool_result'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatal(count)
	}
	fixture.run(4, "--max-steps", "1", "fake:tools")
	fixture.run(1, "fake:fail")
	if err := database.QueryRow(`SELECT count(*) FROM runs WHERE finished_at_ms IS NULL`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal(count)
	}
}
