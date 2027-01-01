package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/measure"
)

// DefaultEarlyGrace is how long an early-delivery Bash call waits for all commands to finish before returning early, so quick parallel commands return in one call while long commands still return early.
const DefaultEarlyGrace = 5 * time.Second

// EditWait is how long a command waits for the edits before it in its list. A command that looks like an edit can run for long, such as a server that writes to a log, and the command after it may need that server.
const EditWait = DefaultEarlyGrace

// batch runs the commands of one call at the same time. Every command runs in its own goroutine under the batch context, so canceling the batch stops all of them, and every goroutine sends exactly one outcome once its command has returned.
type batch struct {
	call     Call
	commands []Command
	outcomes chan outcome
	cancel   context.CancelFunc
	// open counts the commands whose outcome has not been received; done marks the others. Only the goroutine that currently follows the batch reads or changes them.
	open int
	done map[int]bool
	// began holds the commands that started after a wait and were not reported yet. It belongs to the same goroutine as open.
	began []Command
	// waiting marks the commands that have not started because an edit before them in the list still runs. It belongs to the same goroutine as open.
	waiting map[int]bool
	// edits holds the positions of the commands that hold back the later ones.
	edits []int
}

// outcome is how one command of a batch ended: the exit it recorded, or the error that kept it from running. With began set, it only says that the command started after a wait, and its real outcome follows.
type outcome struct {
	finished Finished
	err      error
	began    bool
}

// turnstile is the place of a command in the queue of commands that run one after another. A nil channel means that there is nothing to wait for, or nobody to tell.
type turnstile struct {
	// before is closed once the previous command of the queue has ended, and after once this one has.
	before <-chan struct{}
	after  chan struct{}
	// edits are closed once the earlier commands of the same list that edit files have ended, and edited once this one has.
	edits  []<-chan struct{}
	edited chan struct{}
}

// waits reports whether the command cannot start at once.
func (place turnstile) waits() bool { return place.before != nil || len(place.edits) > 0 }

// wait returns once the previous command of the queue and the earlier edits have ended, or when ctx ends first. It waits at most limit for the edits.
func (place turnstile) wait(ctx context.Context, limit time.Duration) {
	if place.before != nil {
		select {
		case <-place.before:
		case <-ctx.Done():
			return
		}
	}
	if len(place.edits) == 0 {
		return
	}
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for _, ended := range place.edits {
		select {
		case <-ended:
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

// leave lets the commands go that wait for this one.
func (place turnstile) leave() {
	if place.after != nil {
		close(place.after)
	}
	if place.edited != nil {
		close(place.edited)
	}
}

// enter gives a command its place in the run's queue when the tool wants it to run in order. The queue covers the whole run, because a call can return while its commands still run.
func (loop Loop) enter(state *runState, command Command) turnstile {
	if !loop.Tool.InOrder(command) {
		return turnstile{}
	}
	place := turnstile{before: state.queue, after: make(chan struct{})}
	state.queue = place.after
	if place.before != nil {
		select {
		case <-place.before:
			place.before = nil
		default:
		}
	}
	return place
}

// notStarted is what the model reads for a command that still waited for its turn at the run's deadline.
const notStarted = "The run reached its deadline before this command started."

// launch starts every command of a call. Each command records its own process before it may run, so recovery can stop or judge each one independently. A command that must run in order first waits for the previous one of the run, and a command after an edit in the same list waits for that edit. Its timeout starts after the wait.
func (loop Loop) launch(ctx context.Context, state *runState, call Call, commands []Command) *batch {
	ctx, cancel := context.WithCancel(ctx)
	run := state.run
	// Two entries per command leave room for the start of a command that waited, so no goroutine blocks on a batch that nobody follows any more.
	commandBatch := &batch{call: call, commands: commands, outcomes: make(chan outcome, 2*len(commands)), cancel: cancel, open: len(commands), done: map[int]bool{}, waiting: map[int]bool{}}
	places := make([]turnstile, len(commands))
	var edits []<-chan struct{}
	editWait := loop.EditWait
	if editWait == 0 {
		editWait = EditWait
	}
	for position, command := range commands {
		place := loop.enter(state, command)
		place.edits = slices.Clone(edits)
		if position < len(commands)-1 && loop.Tool.Edits(command) {
			place.edited = make(chan struct{})
			edits = append(edits, place.edited)
			commandBatch.edits = append(commandBatch.edits, command.Index)
		}
		places[position] = place
		commandBatch.waiting[command.Index] = len(place.edits) > 0
		if !place.waits() {
			loop.observer().ToolStarted(command)
		}
	}
	for position, command := range commands {
		go func() {
			place := places[position]
			defer place.leave()
			place.wait(ctx, editWait)
			// This also covers a command without a wait: the end of the run stops the commands before it, which can free its place in the queue just before it enters.
			if ctx.Err() != nil {
				skipped := outcome{finished: Finished{Command: command}, err: ctx.Err()}
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					// An error would drop the results of the commands that ran until the deadline.
					skipped.finished.Result, skipped.err = Result{Status: ToolNotRun, Output: notStarted, ModelOutput: notStarted}, nil
				}
				commandBatch.outcomes <- skipped
				if place.before != nil {
					// The next command of the queue may start only when nothing before it runs.
					<-place.before
				}
				return
			}
			if place.waits() {
				commandBatch.outcomes <- outcome{finished: Finished{Command: command}, began: true}
			}
			result, err := loop.Tool.Launch(ctx, run, command, func(process Process) error { return loop.Store.StartTool(ctx, run, command, process) }, func(pointName string) error { return loop.Pause(ctx, pointName) })
			commandBatch.outcomes <- outcome{finished: Finished{Command: command, Result: result}, err: err}
		}()
	}
	return commandBatch
}

// report shows commands that exited, and commands that started after a wait. A start is shown before the end of the same command and after the ends that came before it.
func (loop Loop) report(began []Command, exited []Finished) {
	for _, entry := range exited {
		for position, command := range began {
			if command.Call.ID == entry.Command.Call.ID && command.Index == entry.Command.Index {
				loop.observer().ToolStarted(command)
				began = slices.Delete(slices.Clone(began), position, position+1)
				break
			}
		}
		loop.observer().ToolFinished(entry, nil)
	}
	for _, command := range began {
		loop.observer().ToolStarted(command)
	}
}

// takeBegan returns the commands that started after a wait since the last call.
func (commandBatch *batch) takeBegan() []Command {
	began := commandBatch.began
	commandBatch.began = nil
	return began
}

// next waits for at least one outcome and then takes every other one already available, so commands that finish together are recorded and delivered together. It returns the commands that exited and, separately, the first one that failed to run. It returns neither when a command only started after its wait.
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
		switch {
		case received.began:
			commandBatch.began = append(commandBatch.began, received.finished.Command)
		default:
			commandBatch.open--
			commandBatch.done[received.finished.Command.Index] = true
			if received.err == nil {
				exited = append(exited, received.finished)
			} else if failed == nil {
				failed = &received
			}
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

// release reports whether a command stopped waiting for the edits before it since the last call: it started, or the last of those edits ended, so that it starts now.
func (commandBatch *batch) release() bool {
	released := false
	for _, command := range commandBatch.commands {
		if !commandBatch.waiting[command.Index] {
			continue
		}
		started := commandBatch.done[command.Index] || slices.ContainsFunc(commandBatch.began, func(began Command) bool { return began.Index == command.Index })
		held := slices.ContainsFunc(commandBatch.edits, func(edit int) bool { return edit < command.Index && !commandBatch.done[edit] })
		if started || !held {
			commandBatch.waiting[command.Index] = false
			released = true
		}
	}
	return released
}

// split divides the commands without an outcome into those that run and those that wait for an edit.
func (commandBatch *batch) split() (running, waiting []Command) {
	for _, command := range commandBatch.running() {
		if commandBatch.waiting[command.Index] {
			waiting = append(waiting, command)
		} else {
			running = append(running, command)
		}
	}
	return running, waiting
}

// stop cancels the commands that still run and waits until each has returned, which stops their process groups. Their outcomes are dropped: the run is ending, and finalization records them from durable state.
func (commandBatch *batch) stop() {
	commandBatch.cancel()
	for commandBatch.open > 0 {
		if received := <-commandBatch.outcomes; !received.began {
			commandBatch.open--
		}
	}
}

// late follows the batches whose call result was delivered while some of their commands still ran. Each result is recorded as its command exits and waits here until the next request delivers it.
type late struct {
	mutex sync.Mutex
	// finished holds recorded results that were not delivered yet, in the order they finished.
	finished []Finished
	// began holds the commands that started after a wait and were not shown yet.
	began []Command
	err   error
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
			tracker.began = append(tracker.began, commandBatch.takeBegan()...)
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
	finished, began, err := tracker.finished, tracker.began, tracker.err
	tracker.finished, tracker.began = nil, nil
	tracker.mutex.Unlock()
	if err != nil {
		return err
	}
	if len(finished) == 0 {
		loop.report(began, nil)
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
	loop.report(began, finished)
	return nil
}

// runCall runs the commands of one call at the same time, except those that the tool wants in order, and records each result as its command exits. A call the model shaped wrongly runs nothing and gets a not_run result that explains the mistake, so the model can retry. The call's result is delivered once every command finished or, when early is set, as soon as one did; the remaining commands are then followed until a later request delivers them. A command that fails to run, rather than exiting non-zero, stops the others and ends the run, as a single command always did.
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
	commandBatch := loop.launch(ctx, state, call, call.CommandList(texts))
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
		// A check that waited gets the same grace as one that started at once. Otherwise its result would always miss the result of the call after a slow edit.
		if commandBatch.release() && graceTimer != nil {
			graceTimer.Reset(graceDuration)
			graceExpired = false
		}
		var delivery *Delivery
		if failed == nil && (commandBatch.open == 0 || (early && graceExpired && len(delivered)+len(exited) > 0)) {
			running, waiting := commandBatch.split()
			delivery = &Delivery{Call: call, Finished: append(append([]Finished(nil), delivered...), exited...), Outstanding: running, Waiting: waiting}
		}
		var recordErr error
		if len(exited) > 0 || delivery != nil {
			recordErr = loop.Store.FinishCommands(recordingContext(ctx), state.run, exited, delivery)
		}
		loop.report(commandBatch.takeBegan(), exited)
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
