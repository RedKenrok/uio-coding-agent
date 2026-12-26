package core

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/measure"
)

// DefaultEarlyGrace is how long an early-delivery Bash call waits for all commands to finish before returning early, so quick parallel commands return in one call while long commands still return early.
const DefaultEarlyGrace = 5 * time.Second

// batch runs the commands of one call at the same time. Every command runs in its own goroutine under the batch context, so canceling the batch stops all of them, and every goroutine sends exactly one outcome once its command has returned.
type batch struct {
	call     Call
	commands []Command
	outcomes chan outcome
	cancel   context.CancelFunc
	// open counts the commands whose outcome has not been received; done marks the others. Only the goroutine that currently follows the batch reads or changes them.
	open int
	done map[int]bool
}

// outcome is how one command of a batch ended: the exit it recorded, or the error that kept it from running.
type outcome struct {
	finished Finished
	err      error
}

// launch starts every command of a call. Each command records its own process before it may run, so recovery can stop or judge each one independently.
func (loop Loop) launch(ctx context.Context, run Run, call Call, commands []Command) *batch {
	ctx, cancel := context.WithCancel(ctx)
	commandBatch := &batch{call: call, commands: commands, outcomes: make(chan outcome, len(commands)), cancel: cancel, open: len(commands), done: map[int]bool{}}
	for _, command := range commands {
		loop.observer().ToolStarted(command)
	}
	for _, command := range commands {
		go func() {
			result, err := loop.Tool.Launch(ctx, run, command, func(process Process) error { return loop.Store.StartTool(ctx, run, command, process) }, func(pointName string) error { return loop.Pause(ctx, pointName) })
			commandBatch.outcomes <- outcome{Finished{Command: command, Result: result}, err}
		}()
	}
	return commandBatch
}

// next waits for at least one outcome and then takes every other one already available, so commands that finish together are recorded and delivered together. It returns the commands that exited and, separately, the first one that failed to run.
func (commandBatch *batch) next() (exited []Finished, failed *outcome) {
	// Receiving needs no context: a canceled batch makes every command return promptly.
	received := <-commandBatch.outcomes
	return commandBatch.drain(received)
}

// nextBefore waits for at least one outcome or until deadline fires, whichever comes first. It returns timedOut=true when deadline fires before any outcome arrives.
func (commandBatch *batch) nextBefore(deadline <-chan time.Time) (exited []Finished, failed *outcome, timedOut bool) {
	select {
	case received := <-commandBatch.outcomes:
		exited, failed = commandBatch.drain(received)
		return exited, failed, false
	case <-deadline:
		return nil, nil, true
	}
}

// drain consumes received and any additional outcomes already queued on commandBatch.outcomes.
func (commandBatch *batch) drain(received outcome) (exited []Finished, failed *outcome) {
	for {
		commandBatch.open--
		commandBatch.done[received.finished.Command.Index] = true
		if received.err != nil {
			if failed == nil {
				failed = &received
			}
		} else {
			exited = append(exited, received.finished)
		}
		if commandBatch.open == 0 {
			return exited, failed
		}
		select {
		case received = <-commandBatch.outcomes:
		default:
			return exited, failed
		}
	}
}

// running lists the commands without an outcome, in list order.
func (commandBatch *batch) running() []Command {
	var commands []Command
	for _, command := range commandBatch.commands {
		if !commandBatch.done[command.Index] {
			commands = append(commands, command)
		}
	}
	return commands
}

// stop cancels the commands that still run and waits until each has returned, which stops their process groups. Their outcomes are dropped: the run is ending, and finalization records them from durable state.
func (commandBatch *batch) stop() {
	commandBatch.cancel()
	for ; commandBatch.open > 0; commandBatch.open-- {
		<-commandBatch.outcomes
	}
}

// late follows the batches whose call result was delivered while some of their commands still ran. Each result is recorded as its command exits and waits here until the next request delivers it.
type late struct {
	mutex sync.Mutex
	// finished holds recorded results that were not delivered yet, in the order they finished.
	finished []Finished
	err      error
	// following counts the batches that still have running commands.
	following int
	batches   []*batch
	// changed wakes a run that waits for the remaining commands.
	changed   chan struct{}
	waitGroup sync.WaitGroup
}

// newLate returns a tracker with no followed batches.
func newLate() *late { return &late{changed: make(chan struct{}, 1)} }

// signal wakes a run that waits for the followed commands; a wake-up that is already pending is enough.
func (tracker *late) signal() {
	select {
	case tracker.changed <- struct{}{}:
	default:
	}
}

// pending reports whether a result is still running or waits for delivery. A run with pending results must not end, because the model has not seen them.
func (tracker *late) pending() bool {
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()
	return tracker.following > 0 || len(tracker.finished) > 0 || tracker.err != nil
}

// recordingContext is the context to record results with. Commands stopped at the run deadline return their results after the deadline has ended ctx, and those results must still be recorded before the run finishes.
func recordingContext(ctx context.Context) context.Context {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return context.WithoutCancel(ctx)
	}
	return ctx
}

// follow records the remaining results of a batch as its commands exit. run is a copy, because the loop changes its own run state between requests.
func (loop Loop) follow(ctx context.Context, tracker *late, run Run, commandBatch *batch) {
	tracker.mutex.Lock()
	tracker.following++
	tracker.batches = append(tracker.batches, commandBatch)
	tracker.mutex.Unlock()
	tracker.waitGroup.Add(1)
	go func() {
		defer tracker.waitGroup.Done()
		for commandBatch.open > 0 {
			exited, failed := commandBatch.next()
			var err error
			if len(exited) > 0 {
				err = loop.Store.FinishCommands(recordingContext(ctx), run, exited, nil)
			}
			if err == nil && failed != nil {
				err = failed.err
			}
			tracker.mutex.Lock()
			if err == nil {
				tracker.finished = append(tracker.finished, exited...)
			} else if tracker.err == nil {
				tracker.err = err
			}
			tracker.mutex.Unlock()
			tracker.signal()
			if err != nil {
				commandBatch.stop()
				break
			}
		}
		tracker.mutex.Lock()
		tracker.following--
		tracker.mutex.Unlock()
		tracker.signal()
	}()
}

// stopAll ends every followed command before the run finishes, so no command outlives its run and finalization sees settled process records.
func (tracker *late) stopAll() {
	tracker.mutex.Lock()
	batches := tracker.batches
	tracker.mutex.Unlock()
	for _, commandBatch := range batches {
		commandBatch.cancel()
	}
	tracker.waitGroup.Wait()
}

// deliverLate appends the results that finished since the last request as one note. With wait, it first waits until every followed command has exited, for a model that answered while commands still ran.
func (loop Loop) deliverLate(ctx context.Context, state *runState, wait bool) error {
	tracker := state.late
	if wait {
		waited := measure.Begin(ctx, "tool_wait")
		for {
			tracker.mutex.Lock()
			idle := tracker.following == 0 || tracker.err != nil
			tracker.mutex.Unlock()
			if idle {
				break
			}
			select {
			case <-tracker.changed:
			case <-ctx.Done():
				waited()
				return ctx.Err()
			}
		}
		waited()
	}
	tracker.mutex.Lock()
	finished, err := tracker.finished, tracker.err
	tracker.finished = nil
	tracker.mutex.Unlock()
	if err != nil {
		return err
	}
	if len(finished) == 0 {
		return nil
	}
	// One delivery per call keeps each call's labels under its own heading, in the order the calls first finished a command.
	var deliveries []Delivery
	deliveryIndex := map[string]int{}
	for _, entry := range finished {
		position, ok := deliveryIndex[entry.Command.Call.ID]
		if !ok {
			position = len(deliveries)
			deliveryIndex[entry.Command.Call.ID] = position
			deliveries = append(deliveries, Delivery{Call: entry.Command.Call})
		}
		deliveries[position].Finished = append(deliveries[position].Finished, entry)
	}
	if err = loop.Store.LateResults(ctx, state.run, deliveries); err != nil {
		return err
	}
	for _, entry := range finished {
		loop.observer().ToolFinished(entry, nil)
	}
	return nil
}

// runCall runs the commands of one call at the same time and records each result as its command exits. A call the model shaped wrongly runs nothing and gets a not_run result that explains the mistake, so the model can retry. The call's result is delivered once every command finished or, when early is set, as soon as one did; the remaining commands are then followed until a later request delivers them. A command that fails to run, rather than exiting non-zero, stops the others and ends the run, as a single command always did.
func (loop Loop) runCall(ctx context.Context, state *runState, call Call, early bool) error {
	texts, err := loop.Tool.Commands(call)
	var argumentError *ArgumentError
	if errors.As(err, &argumentError) {
		return loop.notRun(ctx, state.run, call, "invalid "+call.Name+" call", argumentError.Message)
	}
	if err != nil {
		return err
	}
	if loop.Limits.MaxCommands > 0 && len(texts) > loop.Limits.MaxCommands {
		return loop.refuse(ctx, state.run, call, len(texts))
	}
	// The span covers the durable start records and the commands until the call's result is delivered, so benchmarks can separate time spent waiting for tools from the rest.
	toolDone := measure.Begin(ctx, "tool_execution")
	commandBatch := loop.launch(ctx, state.run, call, call.CommandList(texts))
	graceDuration := loop.EarlyGrace
	if graceDuration == 0 {
		graceDuration = DefaultEarlyGrace
	}
	var graceTimer *time.Timer
	var graceChannel <-chan time.Time
	graceExpired := graceDuration < 0
	if early && len(texts) > 1 && !graceExpired {
		graceTimer = time.NewTimer(graceDuration)
		defer graceTimer.Stop()
		graceChannel = graceTimer.C
	}
	var delivered []Finished
	for {
		var exited []Finished
		var failed *outcome
		var timedOut bool
		if early && len(delivered) > 0 && !graceExpired {
			exited, failed, timedOut = commandBatch.nextBefore(graceChannel)
			if timedOut {
				graceExpired = true
			}
		} else {
			exited, failed = commandBatch.next()
			if early && !graceExpired && graceChannel != nil {
				select {
				case <-graceChannel:
					graceExpired = true
				default:
				}
			}
		}
		var delivery *Delivery
		if failed == nil && (commandBatch.open == 0 || (early && graceExpired && len(delivered)+len(exited) > 0)) {
			delivery = &Delivery{Call: call, Finished: append(append([]Finished(nil), delivered...), exited...), Outstanding: commandBatch.running()}
		}
		var recordErr error
		if len(exited) > 0 || delivery != nil {
			recordErr = loop.Store.FinishCommands(recordingContext(ctx), state.run, exited, delivery)
		}
		for _, entry := range exited {
			loop.observer().ToolFinished(entry, nil)
		}
		if failed != nil {
			loop.observer().ToolFinished(failed.finished, failed.err)
		}
		if failed != nil || recordErr != nil {
			commandBatch.stop()
			toolDone()
			if failed != nil {
				return failed.err
			}
			return recordErr
		}
		delivered = append(delivered, exited...)
		if delivery != nil {
			break
		}
	}
	toolDone()
	if commandBatch.open > 0 {
		loop.follow(ctx, state.late, state.run, commandBatch)
	}
	return loop.Pause(ctx, "after_tool_result")
}

// refuse answers a list longer than the limit without running any of it, so the model can split the list instead of the run failing.
func (loop Loop) refuse(ctx context.Context, run Run, call Call, count int) error {
	text := fmt.Sprintf("Refused: %d commands exceed tools.max_parallel_commands (%d). Nothing ran; send at most %d commands per call.", count, loop.Limits.MaxCommands, loop.Limits.MaxCommands)
	return loop.notRun(ctx, run, call, fmt.Sprintf("%d commands", count), text)
}

// revoked answers a call made while tool access is revoked. The tool definitions stay in every request so that switching access never changes earlier request bytes, which means the model can still call them. The refusal is an ordinary result, stored and replayed like any other, and the loop continues so the model can answer without tools.
func (loop Loop) revoked(ctx context.Context, run Run, call Call) error {
	commands := loop.Tool.Read(call)
	text, label := "Tool access is revoked for this turn; the command was not run.", "Bash"
	if len(commands) == 1 {
		label = commands[0]
	} else if len(commands) > 1 {
		text, label = "Tool access is revoked for this turn; the commands were not run.", fmt.Sprintf("%d commands", len(commands))
	}
	return loop.notRun(ctx, run, call, label, text)
}

// notRun records text as the whole result of a call that runs none of its commands. No tool supervisor starts, so there is no process to record or clean up.
func (loop Loop) notRun(ctx context.Context, run Run, call Call, label, text string) error {
	result := Result{Status: ToolNotRun, Output: text, ModelOutput: text}
	loop.observer().ToolFinished(Finished{Command: Command{Call: call, Count: 1, Text: label}, Result: result}, nil)
	if err := loop.Store.ToolResult(ctx, run, call, result); err != nil {
		return err
	}
	return loop.Pause(ctx, "after_tool_result")
}
