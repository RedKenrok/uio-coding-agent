package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestBuiltinTasksAreReproducible verifies all ten tasks exist, produce deterministic Git commit hashes across separate workspaces, and start in a failing state before the agent runs.
func TestBuiltinTasksAreReproducible(t *testing.T) {
	tasks := BuiltinTasks()
	if len(tasks) != 10 {
		t.Fatalf("expected 10 built-in tasks, got %d", len(tasks))
	}
	seenIDs := map[string]bool{}
	firstRoot := t.TempDir()
	secondRoot := t.TempDir()
	for _, task := range tasks {
		if seenIDs[task.ID] {
			t.Fatalf("duplicate task ID %s", task.ID)
		}
		seenIDs[task.ID] = true
		repoOne, commitOne, _, err := prepareWorkspace(firstRoot, task)
		if err != nil {
			t.Fatalf("%s prepare one: %v", task.ID, err)
		}
		_, commitTwo, _, err := prepareWorkspace(secondRoot, task)
		if err != nil {
			t.Fatalf("%s prepare two: %v", task.ID, err)
		}
		if commitOne == "" || commitOne != commitTwo {
			t.Fatalf("%s commit hash not reproducible: %q vs %q", task.ID, commitOne, commitTwo)
		}
		if task.CheckCommand != "" {
			if err := runCheckCommand(context.Background(), repoOne, task.CheckCommand); err == nil {
				t.Fatalf("%s check command unexpectedly passed before any agent fix", task.ID)
			}
		}
	}
}

// TestRunnerWithRealBinaryAndComparison exercises the runner offline with a real uio binary (when UIO_TEST_BINARY is set) and verifies two-build comparison, unexpected-file detection, and history metrics parsing.
func TestRunnerWithRealBinaryAndComparison(t *testing.T) {
	// Verify unexpected file detection catches edits outside AllowedFiles while keeping pre-existing dirty edits untouched.
	changed, unexpected := diffWorkspaceFiles(
		map[string]string{"calc.sh": "old", "notes.txt": "wip"},
		map[string]string{"calc.sh": "new", "notes.txt": "wip", "stray.txt": "oops"},
		[]string{"calc.sh"},
	)
	if strings.Join(changed, ",") != "calc.sh,stray.txt" || strings.Join(unexpected, ",") != "stray.txt" {
		t.Fatalf("unexpected diff result: changed=%v unexpected=%v", changed, unexpected)
	}

	// Verify history event metrics detect file rereads before an edit and gutter-related patch failures.
	sampleEvents := `{
		"events": [
			{"kind":"assistant_turn","payload":{"calls":[
				{"id":"c1","arguments":"{\"commands\":[\"cat formatter.sh\"]}"},
				{"id":"c2","arguments":"{\"commands\":[\"cat formatter.sh\"]}"},
				{"id":"c3","arguments":"{\"commands\":[\"apply_patch <<'EOF'\\n*** Begin Patch\\n*** Update File: formatter.sh\\n@@\\n-  10\\t  printf '* %s'\\n+  10\\t  printf '- %s'\\n*** End Patch\\nEOF\"]}"}
			]}},
			{"kind":"tool_result","payload":{"call_id":"c3","result":{"exit_code":1,"output":"apply_patch: no match found in formatter.sh"}}}
		]
	}`
	rereads, gutterFailures := analyzeHistoryEvents([]byte(sampleEvents))
	if rereads != 1 || gutterFailures != 1 {
		t.Fatalf("expected 1 reread and 1 gutter failure, got rereads=%d gutterFailures=%d", rereads, gutterFailures)
	}

	// Verify two-build comparison formatting reports pass rates per model and changed tasks.
	baseScript := writeMockBinary(t, "base", false)
	candScript := writeMockBinary(t, "cand", true)
	subset, err := selectTasks("pipe-explain-failure,dirty-checkout-fix")
	if err != nil {
		t.Fatal(err)
	}
	baseReport, err := RunSuite(context.Background(), RunConfig{
		Binary:     baseScript,
		BuildLabel: "baseline",
		Model:      "mock/small",
		Timeout:    15 * time.Second,
		Tasks:      subset,
	})
	if err != nil {
		t.Fatal(err)
	}
	candReport, err := RunSuite(context.Background(), RunConfig{
		Binary:     candScript,
		BuildLabel: "candidate",
		Model:      "mock/small",
		Timeout:    15 * time.Second,
		Tasks:      subset,
	})
	if err != nil {
		t.Fatal(err)
	}
	if baseReport.Passed != 0 || candReport.Passed != 2 {
		t.Fatalf("expected baseline 0/2 and candidate 2/2, got %d/%d and %d/%d", baseReport.Passed, baseReport.Total, candReport.Passed, candReport.Total)
	}
	comparisons := CompareReports([]SuiteReport{baseReport}, []SuiteReport{candReport})
	summary := FormatComparison(comparisons)
	for _, want := range []string{"Model mock/small: baseline 0/2 (0.0%) -> candidate 2/2 (100.0%) (delta +2)", "pipe-explain-failure (improved)", "dirty-checkout-fix (improved)"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("comparison missing %q:\n%s", want, summary)
		}
	}

	// When the real uio-test binary is available (make test), verify offline execution with fake/echo.
	realBinary := os.Getenv("UIO_TEST_BINARY")
	if realBinary == "" {
		return
	}
	pipeTask, err := selectTasks("pipe-explain-failure")
	if err != nil {
		t.Fatal(err)
	}
	// Provide a custom prompt so fake/echo echoes the expected diagnosis and exercises real --new --json execution.
	pipeTask[0].Prompt = "ParseTimeout failed on 0s because non-positive duration is invalid"
	realReport, err := RunSuite(context.Background(), RunConfig{
		Binary:     realBinary,
		BuildLabel: "uio-test",
		Model:      "fake/echo",
		Timeout:    30 * time.Second,
		Tasks:      pipeTask,
	})
	if err != nil {
		t.Fatal(err)
	}
	if realReport.Passed != 1 || realReport.Results[0].Steps != 1 {
		t.Fatalf("expected real uio-test fake/echo pipe task to pass in 1 step: %+v", realReport.Results[0])
	}
}

// writeMockBinary creates a small shell script acting like uio --json for deterministic two-build comparison tests.
func writeMockBinary(t *testing.T, name string, solve bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name+".sh")
	script := `#!/bin/sh
if [ "$1" = "history" ]; then
  echo '{"events":[]}'
  exit 0
fi
if [ "` + boolFlag(solve) + `" = "1" ]; then
  if [ -f calc.sh ]; then
    sed 's/$1 - $2/$1 + $2/' calc.sh > calc.sh.tmp && mv calc.sh.tmp calc.sh
  fi
  echo '{"conversation_id":"c1","status":"completed","response":"ParseTimeout returned nil error for 0s non-positive duration","steps":2,"usage":{"input_tokens":100,"output_tokens":20,"billed_tokens":120,"estimated_cost_usd":0.001}}'
  exit 0
fi
echo '{"conversation_id":"c1","status":"completed","response":"wrong answer","steps":1,"usage":{"input_tokens":50,"output_tokens":5,"billed_tokens":55,"estimated_cost_usd":0.0005}}'
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// boolFlag turns a Go boolean into "1" or "0" for shell scripts.
func boolFlag(value bool) string {
	if value {
		return "1"
	}
	return "0"
}
