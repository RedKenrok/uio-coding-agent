package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash/bashcall"
)

// listRun declares one call with three commands and returns them.
func listRun(t *testing.T, store *Store, run core.Run) []core.Command {
	t.Helper()
	calls := []core.Call{{ProviderID: "wire", Name: "bash", Arguments: json.RawMessage(`{"commands":["printf a","sleep 30","sleep 31"],"timeout_seconds":null}`)}}
	declared, err := store.Assistant(context.Background(), run, chatTurn("", calls))
	if err != nil {
		t.Fatal(err)
	}
	call := declared.Calls[0]
	return call.CommandList(bashcall.Commands(call))
}

// process builds a tool process identity for pid, which leads its own group on a fixed boot.
func process(pid int) core.Process {
	return core.Process{ProcessIdentity: core.ProcessIdentity{Boot: "boot", PID: pid, Start: 1}, Group: pid}
}

// payloads returns the payloads of a run's events of one kind, in order.
func payloads(t *testing.T, store *Store, run core.Run, kind core.EventKind) []string {
	t.Helper()
	results, err := queryAll(context.Background(), store.DB, `SELECT payload_json FROM events WHERE run_id=? AND kind=? ORDER BY id`, func(rows *sql.Rows) (string, error) {
		var payload string
		return payload, rows.Scan(&payload)
	}, run.ID, kind)
	if err != nil {
		t.Fatal(err)
	}
	return results
}

// notices returns the payloads of the run's notices with the given reason, oldest first.
func notices(t *testing.T, store *Store, run core.Run, reason core.NoticeReason) []string {
	t.Helper()
	results, err := queryAll(context.Background(), store.DB, `SELECT payload_json FROM events WHERE run_id=? AND kind='notice' AND json_extract(payload_json,'$.reason')=? ORDER BY id`, func(rows *sql.Rows) (string, error) {
		var payload string
		return payload, rows.Scan(&payload)
	}, run.ID, reason)
	if err != nil {
		t.Fatal(err)
	}
	return results
}

// TestFinishComposesResultFromMixedCommands checks that a run killed while a list ran gets one result for the call, from what each command recorded: the exited command keeps its output, the started one is unknown and the one that never started did not run.
func TestFinishComposesResultFromMixedCommands(t *testing.T) {
	store, _, run := setup(t)
	ctx := context.Background()
	commands := listRun(t, store, run)
	for i, pid := range []int{1000, 1001} {
		if err := store.StartTool(ctx, run, commands[i], process(pid)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.FinishCommands(ctx, run, []core.Finished{{Command: commands[0], Result: core.Result{Status: core.ToolCompleted, Output: "a", ModelOutput: "a", DurationMS: 20}}}, nil); err != nil {
		t.Fatal(err)
	}
	// Recovery stops the surviving process before the run may finish.
	if err := store.CleanProcess(ctx, run, process(1001)); err != nil {
		t.Fatal(err)
	}
	if err := store.Finish(ctx, run, finish("failed", "interrupted", true, true)); err != nil {
		t.Fatal(err)
	}
	results := payloads(t, store, run, core.EventToolResult)
	if len(results) != 1 {
		t.Fatal(results)
	}
	var result core.ToolResultEvent
	if err := json.Unmarshal([]byte(results[0]), &result); err != nil {
		t.Fatal(err)
	}
	want := "$ [1/3] printf a (exit 0, 0.0s)\na\n$ [2/3] sleep 30 (interrupted, outcome unknown)\nInterrupted\n$ [3/3] sleep 31 (not run)\nInterrupted\n"
	if result.Result.ModelOutput != want || result.Result.Status != core.ToolUnknown || len(result.Commands) != 3 {
		t.Fatalf("%q %v", result.Result.ModelOutput, result)
	}
	var waiting int
	if err := store.DB.QueryRow(`SELECT count(*) FROM tool_processes WHERE result_json IS NOT NULL OR delivered_event_id IS NULL`).Scan(&waiting); err != nil || waiting != 0 {
		t.Fatal("a recorded command was left undelivered", waiting, err)
	}
}

// TestStoreKeepsOnlyTheTextTheModelRead protects the size of the database: the full capture of a command stays out of the waiting process row, the tool result and the late-results note, while the excerpt and the byte count stay in each of them.
func TestStoreKeepsOnlyTheTextTheModelRead(t *testing.T) {
	store, _, run := setup(t)
	ctx := context.Background()
	commands := listRun(t, store, run)
	var finished []core.Finished
	for index, command := range commands {
		if err := store.StartTool(ctx, run, command, process(1000+index)); err != nil {
			t.Fatal(err)
		}
		finished = append(finished, core.Finished{Command: command, Result: core.Result{Status: core.ToolCompleted, Output: "full capture", ModelOutput: "excerpt", Bytes: 12}})
	}
	check := func(where, stored string) {
		t.Helper()
		if strings.Contains(stored, "full capture") || !strings.Contains(stored, "excerpt") || !strings.Contains(stored, `"bytes":12`) {
			t.Fatal(where, stored)
		}
	}
	if err := store.FinishCommands(ctx, run, finished[:1], &core.Delivery{Call: commands[0].Call, Finished: finished[:1], Outstanding: commands[1:]}); err != nil {
		t.Fatal(err)
	}
	check("tool result", strings.Join(payloads(t, store, run, core.EventToolResult), ""))
	if err := store.FinishCommands(ctx, run, finished[1:], nil); err != nil {
		t.Fatal(err)
	}
	var waiting string
	if err := store.DB.QueryRow(`SELECT result_json FROM tool_processes WHERE run_id=? AND command_index=1`, run.ID).Scan(&waiting); err != nil {
		t.Fatal(err)
	}
	check("waiting result", waiting)
	if err := store.LateResults(ctx, run, []core.Delivery{{Call: commands[0].Call, Finished: finished[1:]}}); err != nil {
		t.Fatal(err)
	}
	check("late results", strings.Join(payloads(t, store, run, core.EventNotice), ""))
}

// TestLateResultsReplayAndFinish checks that commands still running when their call returned are delivered in a note, in the order they finished, and that a rebuilt epoch replays exactly the bytes the requests carried. A run that ends before delivering them adds them to a final note.
func TestLateResultsReplayAndFinish(t *testing.T) {
	store, _, run := setup(t)
	ctx := context.Background()
	commands := listRun(t, store, run)
	for i, pid := range []int{1000, 1001, 1002} {
		if err := store.StartTool(ctx, run, commands[i], process(pid)); err != nil {
			t.Fatal(err)
		}
	}
	first := core.Finished{Command: commands[0], Result: core.Result{Status: core.ToolCompleted, Output: "a", DurationMS: 10}}
	if err := store.FinishCommands(ctx, run, []core.Finished{first}, &core.Delivery{Call: commands[0].Call, Finished: []core.Finished{first}, Outstanding: commands[1:]}); err != nil {
		t.Fatal(err)
	}
	third := core.Finished{Command: commands[2], Result: core.Result{Status: core.ToolCompleted, ExitCode: 3, DurationMS: 31000}}
	if err := store.FinishCommands(ctx, run, []core.Finished{third}, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.LateResults(ctx, run, []core.Delivery{{Call: commands[0].Call, Finished: []core.Finished{third}}}); err != nil {
		t.Fatal(err)
	}
	original, err := store.Projection(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	last := string(original[len(original)-1].JSON)
	if !strings.Contains(last, "Results of commands that were still running when call wire returned:\\n$ [3/3] sleep 31 (exit 3, 31.0s)") || !strings.Contains(string(original[len(original)-2].JSON), "Still running") {
		t.Fatal(last)
	}
	// The note follows the tool result it belongs to, so the adapters fold it into that result; the rebuild below must decide the same.
	if original[len(original)-1].Role != core.SegmentToolNote || original[len(original)-2].Role != core.SegmentToolResults {
		t.Fatal(original[len(original)-1].Role, original[len(original)-2].Role)
	}
	reset, err := store.ResetProjection(ctx, run, core.RebuildRejectedReasoning)
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, err := store.Projection(ctx, reset)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(original, rebuilt) {
		t.Fatal("rebuilt epoch differs from the delivered requests")
	}
	if err = store.CleanProcess(ctx, reset, process(1001)); err != nil {
		t.Fatal(err)
	}
	if err = store.Finish(ctx, reset, finish("failed", "interrupted", true, true)); err != nil {
		t.Fatal(err)
	}
	notes := notices(t, store, run, core.NoticeLateResults)
	// A summary reads each note's calls by their provider ID and the excerpt the model saw.
	if !strings.Contains(notes[0], `"provider_id":"wire"`) || !strings.Contains(notes[0], `"model_output":"$ [3/3] sleep 31 (exit 3, 31.0s)\n"`) {
		t.Fatal(notes[0])
	}
	if len(notes) != 2 || !strings.Contains(notes[1], `[2/3] sleep 30 (interrupted, outcome unknown)`) || strings.Contains(notes[1], "sleep 31") {
		t.Fatal(notes)
	}
}

// TestResponseLoopKeepsEarlierSegments protects the prompt cache around the notice about a repeating response: earlier segments keep their stored bytes, the notice is a tool note after tool results and after a late note, and a rebuilt epoch holds the same segments.
func TestResponseLoopKeepsEarlierSegments(t *testing.T) {
	store, _, run := setup(t)
	ctx := context.Background()
	commands := listRun(t, store, run)
	for index, pid := range []int{1000, 1001, 1002} {
		if err := store.StartTool(ctx, run, commands[index], process(pid)); err != nil {
			t.Fatal(err)
		}
	}
	first := core.Finished{Command: commands[0], Result: core.Result{Status: core.ToolCompleted, Output: "a", DurationMS: 10}}
	if err := store.FinishCommands(ctx, run, []core.Finished{first}, &core.Delivery{Call: commands[0].Call, Finished: []core.Finished{first}, Outstanding: commands[1:]}); err != nil {
		t.Fatal(err)
	}
	loop := func() {
		t.Helper()
		before, err := store.Projection(ctx, run)
		if err != nil {
			t.Fatal(err)
		}
		if err = store.ResponseLoop(ctx, run); err != nil {
			t.Fatal(err)
		}
		after, err := store.Projection(ctx, run)
		if err != nil {
			t.Fatal(err)
		}
		if len(after) != len(before)+1 || !reflect.DeepEqual(after[:len(before)], before) || after[len(before)].Role != core.SegmentToolNote {
			t.Fatal("the notice changed earlier segments or its place", after[len(after)-1].Role)
		}
	}
	loop()
	third := core.Finished{Command: commands[2], Result: core.Result{Status: core.ToolCompleted, DurationMS: 31000}}
	if err := store.FinishCommands(ctx, run, []core.Finished{third}, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.LateResults(ctx, run, []core.Delivery{{Call: commands[0].Call, Finished: []core.Finished{third}}}); err != nil {
		t.Fatal(err)
	}
	loop()
	original, err := store.Projection(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	reset, err := store.ResetProjection(ctx, run, core.RebuildRejectedReasoning)
	if err != nil {
		t.Fatal(err)
	}
	if rebuilt, err := store.Projection(ctx, reset); err != nil || !reflect.DeepEqual(original, rebuilt) {
		t.Fatal("the rebuilt epoch differs from the sent requests", err)
	}
}

// TestConcurrentCommandCommits checks that the commands of a list can record their starts and results from their own goroutines. The store's single connection serializes those transactions, so none fails as busy and none is lost.
func TestConcurrentCommandCommits(t *testing.T) {
	store, _, run := setup(t)
	ctx := context.Background()
	texts := make([]string, 16)
	for i := range texts {
		texts[i] = "true"
	}
	arguments, err := json.Marshal(map[string]any{"commands": texts, "timeout_seconds": nil})
	if err != nil {
		t.Fatal(err)
	}
	declared, err := store.Assistant(ctx, run, chatTurn("", []core.Call{{ProviderID: "wire", Name: "bash", Arguments: arguments}}))
	if err != nil {
		t.Fatal(err)
	}
	commands := declared.Calls[0].CommandList(texts)
	failures := make(chan error, len(commands))
	for i, command := range commands {
		go func() {
			if err := store.StartTool(ctx, run, command, process(2000+i)); err != nil {
				failures <- err
				return
			}
			failures <- store.FinishCommands(ctx, run, []core.Finished{{Command: command, Result: core.Result{Status: core.ToolCompleted}}}, nil)
		}()
	}
	for range commands {
		if err := <-failures; err != nil {
			t.Fatal(err)
		}
	}
	var exited, sequenced int
	if err := store.DB.QueryRow(`SELECT count(*),count(DISTINCT result_seq) FROM tool_processes WHERE state='exited'`).Scan(&exited, &sequenced); err != nil || exited != 16 || sequenced != 16 {
		t.Fatal(exited, sequenced, err)
	}
}
