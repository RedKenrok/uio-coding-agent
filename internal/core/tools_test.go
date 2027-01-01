package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// listStore records what the loop commits, in commit order, as short lines.
type listStore struct {
	budgetStore
	mutex   sync.Mutex
	log     []string
	started int
	// outputs holds the model output of each result recorded without running commands.
	outputs []string
}

// add appends one line to the commit log.
func (store *listStore) add(line string) {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	store.log = append(store.log, line)
}

// lines returns a copy of the commit log.
func (store *listStore) lines() []string {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	return append([]string(nil), store.log...)
}

// indexes lists the positions of finished commands in their list, in finishing order, separated by commas.
func indexes(finished []Finished) string {
	var parts []string
	for _, entry := range finished {
		parts = append(parts, fmt.Sprint(entry.Command.Index))
	}
	return strings.Join(parts, ",")
}

// StartTool counts the processes the loop started.
func (store *listStore) StartTool(context.Context, Run, Command, Process) error {
	store.mutex.Lock()
	defer store.mutex.Unlock()
	store.started++
	return nil
}

// FinishCommands logs the exited commands and, when given, the delivery that completes the call.
func (store *listStore) FinishCommands(_ context.Context, _ Run, finished []Finished, delivery *Delivery) error {
	if len(finished) > 0 {
		store.add("exit " + indexes(finished))
	}
	if delivery != nil {
		var running []string
		for _, outstanding := range delivery.Outstanding {
			running = append(running, fmt.Sprint(outstanding.Index))
		}
		line := "result " + indexes(delivery.Finished) + " running " + strings.Join(running, ",")
		if len(delivery.Waiting) > 0 {
			var waiting []string
			for _, command := range delivery.Waiting {
				waiting = append(waiting, fmt.Sprint(command.Index))
			}
			line += " waiting " + strings.Join(waiting, ",")
		}
		store.add(line)
	}
	return nil
}

// ToolResult logs a refused call and keeps the text the model reads.
func (store *listStore) ToolResult(_ context.Context, _ Run, _ Call, result Result) error {
	store.add("refused " + string(result.Status))
	store.mutex.Lock()
	defer store.mutex.Unlock()
	store.outputs = append(store.outputs, result.ModelOutput)
	return nil
}

// LateResults logs each late delivery.
func (store *listStore) LateResults(_ context.Context, _ Run, deliveries []Delivery) error {
	for _, delivery := range deliveries {
		store.add("late " + indexes(delivery.Finished))
	}
	return nil
}

// Projection logs the request the loop is about to send.
func (store *listStore) Projection(context.Context, Run) ([]Segment, error) {
	store.add("request")
	return nil, nil
}

// listProvider answers with the scripted turns in order, then with a final text.
type listProvider struct{ turns []Turn }

// Next returns the next scripted turn, or a final answer when the script is used up.
func (provider *listProvider) Next(context.Context, Request, func(string)) (Turn, error) {
	if len(provider.turns) == 0 {
		return Turn{Text: "done"}, nil
	}
	turn := provider.turns[0]
	provider.turns = provider.turns[1:]
	return turn, nil
}

// gateTool runs each command until the test releases it by its text, so a test fixes the order in which the commands of a list finish.
type gateTool struct {
	mutex   sync.Mutex
	gates   map[string]chan struct{}
	running chan string
}

// newGateTool returns a tool with no gates opened.
func newGateTool() *gateTool {
	return &gateTool{gates: map[string]chan struct{}{}, running: make(chan string, 16)}
}

// gate returns the channel that holds back the commands with the given text, creating it when needed.
func (tool *gateTool) gate(text string) chan struct{} {
	tool.mutex.Lock()
	defer tool.mutex.Unlock()
	if tool.gates[text] == nil {
		tool.gates[text] = make(chan struct{})
	}
	return tool.gates[text]
}

// release lets the commands with the given text finish.
func (tool *gateTool) release(text string) { close(tool.gate(text)) }

// Commands reads the command list from the call.
func (tool *gateTool) Commands(call Call) ([]string, error) {
	return listed(call), nil
}

// Read is the lenient reading, which for this tool is the same as Commands.
func (tool *gateTool) Read(call Call) []string { return listed(call) }

// InOrder queues the commands whose text starts with "session".
func (tool *gateTool) InOrder(command Command) bool {
	return strings.HasPrefix(command.Text, "session")
}

// Edits holds back the later commands of a list after a command whose text starts with "edit".
func (tool *gateTool) Edits(command Command) bool { return strings.HasPrefix(command.Text, "edit") }

// listed reads the commands array of a call's arguments, the one shape the test calls use, or nil.
func listed(call Call) []string {
	var arguments struct{ Commands []string }
	_ = json.Unmarshal(call.Arguments, &arguments)
	return arguments.Commands
}

// Launch authorizes a process, announces that the command runs and then waits for its gate or for cancellation.
func (tool *gateTool) Launch(ctx context.Context, _ Run, command Command, authorize func(Process) error, _ func(string) error) (Result, error) {
	if err := authorize(Process{}); err != nil {
		return Result{}, err
	}
	tool.running <- command.Text
	select {
	case <-tool.gate(command.Text):
		return Result{Status: ToolCompleted, Output: command.Text}, nil
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

// Stop accepts every process, because the commands of this tool are goroutines.
func (tool *gateTool) Stop(context.Context, Process) error { return nil }

// listCall is a model turn with one Bash call that lists the given commands.
func listCall(commands ...string) Turn {
	arguments, _ := json.Marshal(map[string]any{"commands": commands})
	return Turn{Calls: []Call{{ID: "call", Name: "bash", Arguments: arguments}}}
}

// shownCommands records each finished command in the store's log, so a test can check that a result is shown only after it was recorded.
type shownCommands struct {
	NoObserver
	store *listStore
}

// ToolFinished logs the command's position in its list.
func (observer shownCommands) ToolFinished(finished Finished, _ error) {
	observer.store.add("shown " + fmt.Sprint(finished.Command.Index))
}

// listLoop builds a loop that runs at most three commands per call and logs each command it shows.
func listLoop(store *listStore, provider Provider, tool Tool, early bool) Loop {
	return Loop{Store: store, Provider: provider, Tool: tool, EarlyResults: early, EarlyGrace: -1, Limits: LoopLimits{MaxCommands: 3},
		Pause:    func(ctx context.Context, _ string) error { return ctx.Err() },
		Observer: shownCommands{store: store}}
}

// awaitRunning waits until count commands have started.
func awaitRunning(t *testing.T, tool *gateTool, count int) {
	t.Helper()
	for i := 0; i < count; i++ {
		select {
		case <-tool.running:
		case <-time.After(5 * time.Second):
			t.Fatal("command did not start")
		}
	}
}

// TestListDeliversInFinishOrder protects that a later command that finishes first is recorded, shown and delivered first.
func TestListDeliversInFinishOrder(t *testing.T) {
	store, tool := &listStore{}, newGateTool()
	loop := listLoop(store, &listProvider{turns: []Turn{listCall("a", "b", "c")}}, tool, false)
	done := make(chan int)
	go func() { code, _ := runCode(withSteps(loop, 5), context.Background(), Run{Tools: true}); done <- code }()
	awaitRunning(t, tool, 3)
	tool.release("c")
	awaitLine(t, store, "exit 2", 1)
	tool.release("a")
	awaitLine(t, store, "exit 0", 1)
	tool.release("b")
	if code := <-done; code != ExitSuccess {
		t.Fatal(code)
	}
	want := "request|exit 2|shown 2|exit 0|shown 0|exit 1|result 2,0,1 running |shown 1|request"
	if got := strings.Join(store.lines(), "|"); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// TestEarlyResultsWaitForOutstandingCommandsBeforeTheRunEnds protects the early result flow: the call returns after its first command, the model answers while the others still run, so the run waits, delivers them in one note and asks the model again.
func TestEarlyResultsWaitForOutstandingCommandsBeforeTheRunEnds(t *testing.T) {
	store, tool := &listStore{}, newGateTool()
	loop := listLoop(store, &listProvider{turns: []Turn{listCall("a", "b", "c")}}, tool, true)
	done := make(chan int)
	go func() { code, _ := runCode(withSteps(loop, 5), context.Background(), Run{Tools: true}); done <- code }()
	awaitRunning(t, tool, 3)
	tool.release("b")
	// The early result and the following request happen while a and c still run.
	awaitLine(t, store, "request", 2)
	tool.release("c")
	awaitLine(t, store, "exit 2", 1)
	tool.release("a")
	if code := <-done; code != ExitSuccess {
		t.Fatal(code)
	}
	want := "request|exit 1|result 1 running 0,2|shown 1|request|exit 2|exit 0|late 2,0|shown 2|shown 0|request"
	if got := strings.Join(store.lines(), "|"); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// TestEarlyGraceWindowBatchesQuickCommands verifies that EarlyGrace waits for quick commands (such as 8 fast commands) to finish and return in a single call, while a slow command next to quick ones still returns early once the grace window expires.
func TestEarlyGraceWindowBatchesQuickCommands(t *testing.T) {
	t.Run("eight quick commands return in one call", func(t *testing.T) {
		store, tool := &listStore{}, newGateTool()
		names := []string{"c1", "c2", "c3", "c4", "c5", "c6", "c7", "c8"}
		loop := Loop{Store: store, Provider: &listProvider{turns: []Turn{listCall(names...)}}, Tool: tool, EarlyResults: true, EarlyGrace: 200 * time.Millisecond, Limits: LoopLimits{MaxCommands: 8},
			Pause: func(ctx context.Context, _ string) error { return ctx.Err() }}
		done := make(chan int)
		go func() { code, _ := runCode(withSteps(loop, 5), context.Background(), Run{Tools: true}); done <- code }()
		awaitRunning(t, tool, len(names))
		for _, name := range names {
			tool.release(name)
			time.Sleep(2 * time.Millisecond)
		}
		if code := <-done; code != ExitSuccess {
			t.Fatal(code)
		}
		lines := strings.Join(store.lines(), "|")
		if strings.Contains(lines, "late ") || !strings.Contains(lines, " running |") {
			t.Fatalf("expected all 8 quick commands in one delivery without late results, got: %s", lines)
		}
		if strings.Count(lines, "request") != 2 {
			t.Fatalf("expected 2 requests total (call + final answer), got: %s", lines)
		}
	})

	t.Run("slow command returns early after grace expires", func(t *testing.T) {
		store, tool := &listStore{}, newGateTool()
		loop := Loop{Store: store, Provider: &listProvider{turns: []Turn{listCall("slow", "fast")}}, Tool: tool, EarlyResults: true, EarlyGrace: 40 * time.Millisecond, Limits: LoopLimits{MaxCommands: 8},
			Pause: func(ctx context.Context, _ string) error { return ctx.Err() }}
		done := make(chan int)
		go func() { code, _ := runCode(withSteps(loop, 5), context.Background(), Run{Tools: true}); done <- code }()
		awaitRunning(t, tool, 2)
		tool.release("fast")
		awaitLine(t, store, "request", 2)
		tool.release("slow")
		if code := <-done; code != ExitSuccess {
			t.Fatal(code)
		}
		lines := strings.Join(store.lines(), "|")
		if !strings.Contains(lines, "result 1 running 0") || !strings.Contains(lines, "late 0") {
			t.Fatalf("expected fast early delivery after grace and slow late delivery, got: %s", lines)
		}
	})
}

// TestListLongerThanLimitIsRefused protects that a list longer than the limit runs nothing and tells the model why.
func TestListLongerThanLimitIsRefused(t *testing.T) {
	store, tool := &listStore{}, newGateTool()
	loop := listLoop(store, &listProvider{turns: []Turn{listCall("a", "b", "c", "d")}}, tool, true)
	if code, err := runCode(withSteps(loop, 5), context.Background(), Run{Tools: true}); code != ExitSuccess || err != nil {
		t.Fatal(code, err)
	}
	if got := strings.Join(store.lines(), "|"); got != "request|shown 0|refused not_run|request" || store.started != 0 {
		t.Fatal(got, store.started)
	}
}

// TestRevokedAccessRefusesEveryCall protects that while tool access is revoked, every call is refused as a whole without starting a command, and the loop continues so the model can answer.
func TestRevokedAccessRefusesEveryCall(t *testing.T) {
	store, tool := &listStore{}, newGateTool()
	turn := listCall("a", "b")
	single := listCall("c")
	turn.Calls = append(turn.Calls, Call{ID: "single", Name: "bash", Arguments: single.Calls[0].Arguments})
	loop := listLoop(store, &listProvider{turns: []Turn{turn}}, tool, true)
	if code, err := runCode(withSteps(loop, 5), context.Background(), Run{}); code != ExitSuccess || err != nil {
		t.Fatal(code, err)
	}
	if got := strings.Join(store.lines(), "|"); got != "request|shown 0|refused not_run|shown 0|refused not_run|request" || store.started != 0 {
		t.Fatal(got, store.started)
	}
	want := []string{"Tool access is revoked for this turn; the commands were not run.", "Tool access is revoked for this turn; the command was not run."}
	if strings.Join(store.outputs, "|") != strings.Join(want, "|") {
		t.Fatal(store.outputs)
	}
}

// strictTool is a gate tool that refuses a call without a readable command list, as the Bash tool refuses arguments that do not match its schema, or fails with a plain error when failure is set.
type strictTool struct {
	*gateTool
	failure error
}

// Commands refuses a call without commands as the model's mistake, or returns the configured failure.
func (tool strictTool) Commands(call Call) ([]string, error) {
	if tool.failure != nil {
		return nil, tool.failure
	}
	if len(listed(call)) == 0 {
		return nil, &ArgumentError{Message: "Invalid bash arguments: commands must be an array."}
	}
	return listed(call), nil
}

// TestMisshapedCallIsAnsweredAndTheRunContinues protects that a call whose arguments do not match the schema runs nothing, gets a not_run result with the tool's explanation, and that the model's corrected call in the next turn runs normally.
func TestMisshapedCallIsAnsweredAndTheRunContinues(t *testing.T) {
	store, tool := &listStore{}, strictTool{gateTool: newGateTool()}
	tool.release("a")
	misshaped := Turn{Calls: []Call{{ID: "call", Name: "bash", Arguments: json.RawMessage(`{"commands":5}`)}}}
	loop := listLoop(store, &listProvider{turns: []Turn{misshaped, listCall("a")}}, tool, false)
	if code, err := runCode(withSteps(loop, 5), context.Background(), Run{Tools: true}); code != ExitSuccess || err != nil {
		t.Fatal(code, err)
	}
	if got := strings.Join(store.lines(), "|"); got != "request|shown 0|refused not_run|request|exit 0|result 0 running |shown 0|request" || store.started != 1 {
		t.Fatal(got, store.started)
	}
	if len(store.outputs) != 1 || store.outputs[0] != "Invalid bash arguments: commands must be an array." {
		t.Fatal(store.outputs)
	}
}

// TestToolFailureOutsideTheCallEndsTheRun protects that a validation failure that is not the model's mistake still ends the run instead of being handed back as a result.
func TestToolFailureOutsideTheCallEndsTheRun(t *testing.T) {
	store, tool := &listStore{}, strictTool{gateTool: newGateTool(), failure: errors.New("tools are disabled")}
	loop := listLoop(store, &listProvider{turns: []Turn{listCall("a")}}, tool, false)
	if code, err := runCode(withSteps(loop, 5), context.Background(), Run{Tools: true}); code == ExitSuccess || err == nil || len(store.outputs) != 0 {
		t.Fatal(code, err, store.outputs)
	}
}

// TestInterruptionStopsEveryRunningCommand protects that an interruption stops every running command of a list, also those that kept running after an early result, and that the run still finalizes.
func TestInterruptionStopsEveryRunningCommand(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(fmt.Sprint("early=", early), func(t *testing.T) {
			store, tool := &listStore{}, newGateTool()
			turns := []Turn{listCall("a", "b", "c")}
			if early {
				// The model keeps working after the early result and starts another list.
				turns = append(turns, listCall("d", "e"))
			}
			loop := listLoop(store, &listProvider{turns: turns}, tool, early)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan int)
			go func() { code, _ := runCode(withSteps(loop, 5), ctx, Run{Tools: true}); done <- code }()
			awaitRunning(t, tool, 3)
			if early {
				tool.release("a")
				awaitRunning(t, tool, 2)
			}
			cancel()
			select {
			case code := <-done:
				if code != ExitInterrupted || !store.finished {
					t.Fatal(code, store.finished)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("running commands kept the run alive")
			}
		})
	}
}

// startedCommands logs the start and the end of each command as a display sees them.
type startedCommands struct {
	NoObserver
	store *listStore
}

// ToolStarted logs the text of a command that starts.
func (observer startedCommands) ToolStarted(command Command) {
	observer.store.add("began " + command.Text)
}

// ToolFinished logs the text of a command that ended.
func (observer startedCommands) ToolFinished(finished Finished, _ error) {
	observer.store.add("ended " + finished.Command.Text)
}

// awaitText waits until the command with the given text runs, and fails when another one starts first.
func awaitText(t *testing.T, tool *gateTool, text string) {
	t.Helper()
	select {
	case started := <-tool.running:
		if started != text {
			t.Fatalf("%s started, want %s", started, text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal(text, "did not start")
	}
}

// nothingStarts fails when a command starts within a short time.
func nothingStarts(t *testing.T, tool *gateTool) {
	t.Helper()
	select {
	case started := <-tool.running:
		t.Fatal(started, "did not wait for its turn")
	case <-time.After(30 * time.Millisecond):
	}
}

// TestOrderedCommandsRunOneAfterAnother protects the order of commands that share state: each waits for the one before, shows as started only then, and leaves the other commands of the list alone.
func TestOrderedCommandsRunOneAfterAnother(t *testing.T) {
	store, tool := &listStore{}, newGateTool()
	loop := listLoop(store, &listProvider{turns: []Turn{listCall("session one", "session two", "plain")}}, tool, false)
	loop.Observer = startedCommands{store: store}
	done := make(chan int)
	go func() { code, _ := runCode(withSteps(loop, 5), context.Background(), Run{Tools: true}); done <- code }()
	awaitRunning(t, tool, 2)
	nothingStarts(t, tool)
	tool.release("plain")
	awaitLine(t, store, "ended plain", 1)
	tool.release("session one")
	awaitLine(t, store, "began session two", 1)
	awaitText(t, tool, "session two")
	tool.release("session two")
	if code := <-done; code != ExitSuccess {
		t.Fatal(code)
	}
	want := "request|began session one|began plain|exit 2|ended plain|exit 0|ended session one|began session two|exit 1|result 2,0,1 running |ended session two|request"
	if got := strings.Join(store.lines(), "|"); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// TestOrderHoldsAcrossCalls protects the order when a call returned while its command still runs: the ordered command of the next call waits for it, and an ordinary one does not.
func TestOrderHoldsAcrossCalls(t *testing.T) {
	store, tool := &listStore{}, newGateTool()
	loop := listLoop(store, &listProvider{turns: []Turn{listCall("session one", "fast"), listCall("session two", "plain")}}, tool, true)
	done := make(chan int)
	go func() { code, _ := runCode(withSteps(loop, 5), context.Background(), Run{Tools: true}); done <- code }()
	awaitRunning(t, tool, 2)
	tool.release("fast")
	awaitText(t, tool, "plain")
	nothingStarts(t, tool)
	tool.release("session one")
	awaitText(t, tool, "session two")
	tool.release("session two")
	tool.release("plain")
	if code := <-done; code != ExitSuccess {
		t.Fatal(code)
	}
}

// TestCommandsWaitForEarlierEdits protects a check that stands after an edit: it starts when every earlier edit of its list has ended, also when an edit failed, while the commands before the edit run at once. The next call does not wait for an edit that still runs.
func TestCommandsWaitForEarlierEdits(t *testing.T) {
	store, tool := &listStore{}, newGateTool()
	loop := listLoop(store, &listProvider{turns: []Turn{listCall("plain", "edit one", "edit two", "check", "check two"), listCall("next")}}, exitOneTool{tool}, true)
	loop.Limits.MaxCommands = 5
	done := make(chan int)
	go func() { code, _ := runCode(withSteps(loop, 9), context.Background(), Run{Tools: true}); done <- code }()
	awaitRunning(t, tool, 2)
	nothingStarts(t, tool)
	tool.release("plain")
	awaitText(t, tool, "next")
	awaitLine(t, store, "result 0 running 1 waiting 2,3,4", 1)
	tool.release("edit one")
	awaitText(t, tool, "edit two")
	nothingStarts(t, tool)
	tool.release("edit two")
	awaitRunning(t, tool, 2)
	tool.release("check")
	tool.release("check two")
	tool.release("next")
	if code := <-done; code != ExitSuccess {
		t.Fatal(code)
	}
}

// TestEditHoldsBackForALimitedTime protects a command that needs the one before it to keep running, such as a request to a server that writes to a log: it starts when the wait ends.
func TestEditHoldsBackForALimitedTime(t *testing.T) {
	store, tool := &listStore{}, newGateTool()
	loop := listLoop(store, &listProvider{turns: []Turn{listCall("edit server", "request")}}, tool, true)
	loop.EditWait = 40 * time.Millisecond
	done := make(chan int)
	go func() { code, _ := runCode(withSteps(loop, 5), context.Background(), Run{Tools: true}); done <- code }()
	awaitText(t, tool, "edit server")
	awaitText(t, tool, "request")
	tool.release("request")
	awaitLine(t, store, "result 1 running 0", 1)
	tool.release("edit server")
	if code := <-done; code != ExitSuccess {
		t.Fatal(code)
	}
}

// TestCheckAfterASlowEditGetsItsOwnGrace protects the result of a quick check after an edit that took longer than the grace window: both stand in the result of the call.
func TestCheckAfterASlowEditGetsItsOwnGrace(t *testing.T) {
	store, tool := &listStore{}, newGateTool()
	loop := listLoop(store, &listProvider{turns: []Turn{listCall("edit", "check")}}, tool, true)
	loop.EarlyGrace = 100 * time.Millisecond
	done := make(chan int)
	go func() { code, _ := runCode(withSteps(loop, 5), context.Background(), Run{Tools: true}); done <- code }()
	awaitText(t, tool, "edit")
	time.Sleep(150 * time.Millisecond)
	tool.release("edit")
	awaitText(t, tool, "check")
	tool.release("check")
	if code := <-done; code != ExitSuccess {
		t.Fatal(code)
	}
	awaitLine(t, store, "result 0,1 running ", 1)
}

// exitOneTool is a gate tool whose commands end with exit 1.
type exitOneTool struct{ *gateTool }

// Launch turns the result of the command into a failure.
func (tool exitOneTool) Launch(ctx context.Context, run Run, command Command, authorize func(Process) error, pause func(string) error) (Result, error) {
	result, err := tool.gateTool.Launch(ctx, run, command, authorize, pause)
	result.ExitCode = 1
	return result, err
}

// TestInterruptionDropsCommandsAfterAnEdit protects the end of a run while a command waits for an edit: the run ends and the command never starts.
func TestInterruptionDropsCommandsAfterAnEdit(t *testing.T) {
	store, tool := &listStore{}, newGateTool()
	loop := listLoop(store, &listProvider{turns: []Turn{listCall("edit one", "edit two", "check")}}, tool, true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int)
	go func() { code, _ := runCode(withSteps(loop, 5), ctx, Run{Tools: true}); done <- code }()
	awaitText(t, tool, "edit one")
	cancel()
	select {
	case code := <-done:
		if code != ExitInterrupted || store.started != 1 {
			t.Fatal(code, store.started)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiting commands kept the run alive")
	}
	nothingStarts(t, tool)
}

// TestInterruptionDropsWaitingCommands protects the end of a run while commands wait for their turn, in the same call and in a later one: the run ends and none of them starts.
func TestInterruptionDropsWaitingCommands(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(fmt.Sprint("early=", early), func(t *testing.T) {
			store, tool := &listStore{}, newGateTool()
			turns := []Turn{listCall("session one", "session two", "fast")}
			if early {
				turns = append(turns, listCall("session three"))
			}
			loop := listLoop(store, &listProvider{turns: turns}, tool, early)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan int)
			go func() { code, _ := runCode(withSteps(loop, 5), ctx, Run{Tools: true}); done <- code }()
			awaitRunning(t, tool, 2)
			if early {
				tool.release("fast")
				awaitLine(t, store, "request", 2)
			}
			cancel()
			select {
			case code := <-done:
				if code != ExitInterrupted || store.started != 2 {
					t.Fatal(code, store.started)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("waiting commands kept the run alive")
			}
			nothingStarts(t, tool)
		})
	}
}

// lateInterruptTool interrupts the run while the call with "session three" is read, which is after the last check of the loop and before the command enters the queue. It then waits until the queue is free.
type lateInterruptTool struct {
	*gateTool
	cancel context.CancelFunc
}

// Commands interrupts the run before it returns the commands of that call.
func (tool lateInterruptTool) Commands(call Call) ([]string, error) {
	commands := listed(call)
	if commands[0] == "session three" {
		tool.cancel()
		time.Sleep(30 * time.Millisecond)
	}
	return commands, nil
}

// TestInterruptionBeforeTheStart protects a command that has nothing to wait for because the interruption already ended the queue: it does not start either.
func TestInterruptionBeforeTheStart(t *testing.T) {
	store, tool := &listStore{}, newGateTool()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	loop := listLoop(store, &listProvider{turns: []Turn{listCall("session one", "session two", "fast"), listCall("session three")}}, lateInterruptTool{tool, cancel}, true)
	done := make(chan int)
	go func() { code, _ := runCode(withSteps(loop, 5), ctx, Run{Tools: true}); done <- code }()
	awaitRunning(t, tool, 2)
	tool.release("fast")
	if code := <-done; code != ExitInterrupted || store.started != 2 {
		t.Fatal(code, store.started)
	}
}

// deadlineTool is a gate tool whose commands return a result at the run's deadline, as the Bash tool does.
type deadlineTool struct{ *gateTool }

// Launch turns the end of the deadline into a result.
func (tool deadlineTool) Launch(ctx context.Context, run Run, command Command, authorize func(Process) error, pause func(string) error) (Result, error) {
	result, err := tool.gateTool.Launch(ctx, run, command, authorize, pause)
	if errors.Is(err, context.DeadlineExceeded) {
		return Result{Status: ToolDeadline}, nil
	}
	return result, err
}

// TestDeadlineKeepsResultsNextToWaitingCommands protects the output of a command that ran until the run's deadline: a command that still waited for its turn does not start and does not cost the others their results.
func TestDeadlineKeepsResultsNextToWaitingCommands(t *testing.T) {
	store, tool := &listStore{}, deadlineTool{newGateTool()}
	loop := listLoop(store, &listProvider{turns: []Turn{listCall("session one", "session two", "plain")}}, tool, false)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if code, _ := runCode(withSteps(loop, 5), ctx, Run{Tools: true}); code == ExitSuccess || store.started != 2 {
		t.Fatal(code, store.started)
	}
	if lines := strings.Join(store.lines(), "|"); !strings.Contains(lines, "shown 0") || !strings.Contains(lines, "shown 1") || !strings.Contains(lines, "shown 2") || !strings.Contains(lines, "result ") {
		t.Fatal(lines)
	}
}

// TestCommandFailureStopsTheList protects that a command that fails to run, rather than exiting non-zero, stops the others.
func TestCommandFailureStopsTheList(t *testing.T) {
	store := &listStore{}
	tool := &failingTool{gateTool: newGateTool()}
	loop := listLoop(store, &listProvider{turns: []Turn{listCall("a", "fail", "c")}}, tool, false)
	done := make(chan error)
	go func() { _, err := withSteps(loop, 5).Run(context.Background(), Run{Tools: true}); done <- err }()
	select {
	case err := <-done:
		if err == nil || err.Error() != "launch failed" {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("other commands kept running after a failure")
	}
}

// failingTool is a gateTool whose command "fail" cannot be launched at all.
type failingTool struct{ *gateTool }

// Launch fails the command "fail" and delegates every other command to the gate tool.
func (tool *failingTool) Launch(ctx context.Context, run Run, command Command, authorize func(Process) error, pause func(string) error) (Result, error) {
	if command.Text == "fail" {
		return Result{}, errors.New("launch failed")
	}
	return tool.gateTool.Launch(ctx, run, command, authorize, pause)
}

// TestDeliveryLabelsResults protects the text the model reads for a delivery: labels with positions, outcomes, excerpts instead of full output, and the note about commands that still run.
func TestDeliveryLabelsResults(t *testing.T) {
	call := Call{ID: "local", Name: "bash"}
	commands := call.CommandList([]string{"go test ./internal/...", "sleep 5\necho done", strings.Repeat("x", 70)})
	delivery := Delivery{Call: call, Finished: []Finished{
		{Command: commands[0], Result: Result{Status: ToolCompleted, ExitCode: 1, Output: "FAIL full", ModelOutput: "FAIL", Bytes: 9, DurationMS: 4200}},
		{Command: commands[2], Result: Result{Status: ToolUnknown, Output: "Interrupted"}},
	}, Outstanding: []Command{commands[1]}}
	event := delivery.Event("wire")
	want := "$ [1/3] go test ./internal/... (exit 1, 4.2s)\nFAIL\n$ [3/3] " + strings.Repeat("x", 60) + " ... (interrupted, outcome unknown)\nInterrupted\n" + stillRunning + "[2/3] sleep 5 ...\n"
	if event.Result.ModelOutput != want {
		t.Fatalf("%q", event.Result.ModelOutput)
	}
	if !strings.Contains(event.Result.Output, "FAIL full\n") || event.Result.ExitCode != 1 || event.Result.Status != ToolUnknown || event.ProviderID != "wire" || len(event.Commands) != 3 || !event.Commands[2].Running {
		t.Fatal(event)
	}
	waiting := Delivery{Call: call, Outstanding: commands[:1], Waiting: commands[1:2]}.Event("wire")
	if want := stillRunning + "[1/3] go test ./internal/...\n" + notStartedYet + "[2/3] sleep 5 ...\n"; waiting.Result.ModelOutput != want {
		t.Fatalf("%q", waiting.Result.ModelOutput)
	}
	single := Delivery{Call: call, Finished: []Finished{{Command: call.CommandList([]string{"pwd"})[0], Result: Result{Status: ToolCompleted, Output: "/tmp\n", DurationMS: 30}}}}
	if got := single.Event("wire").Result.ModelOutput; got != "$ pwd (exit 0, 0.0s)\n/tmp\n" {
		t.Fatalf("%q", got)
	}
}

// TestDeliveryLabelsMinifiedResults protects that only the model's label names a minification: the full output keeps the plain label, and the record travels in the command status, not in the result the model reads.
func TestDeliveryLabelsMinifiedResults(t *testing.T) {
	call := Call{ID: "local", Name: "bash"}
	minified := &Minification{Transforms: []AppliedTransform{{Name: "json", Version: 1}}, Bytes: 48213, MinifiedBytes: 39904}
	delivery := Delivery{Call: call, Finished: []Finished{{Command: call.CommandList([]string{"curl -s api/items"})[0], Result: Result{Status: ToolCompleted, Output: "{\n}\n", ModelOutput: "{}\n", DurationMS: 300, Minified: minified}}}}
	event := delivery.Event("wire")
	if want := "$ curl -s api/items (exit 0, 0.3s, minified: json; 47 KiB to 39 KiB; verbatim: true for the exact output)\n{}\n"; event.Result.ModelOutput != want {
		t.Fatalf("%q", event.Result.ModelOutput)
	}
	if event.Result.Output != "$ curl -s api/items (exit 0, 0.3s)\n{\n}\n" || event.Result.Minified != nil || event.Commands[0].Minified != minified {
		t.Fatal(event)
	}
}

// TestDeliveryLabelsNameSavedOutput protects that the model's label passes on the file with the whole output, in place of the advice to run the command again, and that the stored output keeps the plain label.
func TestDeliveryLabelsNameSavedOutput(t *testing.T) {
	call := Call{ID: "local", Name: "bash"}
	minified := &Minification{Transforms: []AppliedTransform{{Name: "strings", Version: 3}}, Bytes: 48213, MinifiedBytes: 39904}
	for want, record := range map[string]*Minification{
		"$ make (exit 0, 0.3s; whole output until this run ends: $UIO_OUTPUT/4.txt)\n{}\n":                                      nil,
		"$ make (exit 0, 0.3s, minified: strings; 47 KiB to 39 KiB; whole output until this run ends: $UIO_OUTPUT/4.txt)\n{}\n": minified,
	} {
		delivery := Delivery{Call: call, Finished: []Finished{{Command: call.CommandList([]string{"make"})[0], Result: Result{Status: ToolCompleted, Output: "{\n}\n", ModelOutput: "{}\n", DurationMS: 300, Minified: record, SavedOutput: "$UIO_OUTPUT/4.txt"}}}}
		event := delivery.Event("wire")
		if event.Result.ModelOutput != want || event.Result.Output != "$ make (exit 0, 0.3s)\n{\n}\n" || event.Result.SavedOutput != "" || event.Commands[0].SavedOutput != "$UIO_OUTPUT/4.txt" {
			t.Fatalf("%q %q", event.Result.ModelOutput, event.Result.Output)
		}
	}
}

// awaitLine waits until the store has logged line count times, so a test releases the next command only after the previous one was recorded.
func awaitLine(t *testing.T, store *listStore, line string, count int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		seen := 0
		for _, logged := range store.lines() {
			if logged == line {
				seen++
			}
		}
		if seen >= count {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("%q was not logged %d times: %v", line, count, store.lines())
}
