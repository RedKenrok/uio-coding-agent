package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/measure"
)

// Loop coordinates durable turns, shared budgets and supervised tools without depending on a concrete adapter.
type Loop struct {
	// BeforeFinish captures project files after all tools stop but before the conversation lease is released.
	BeforeFinish func()
	Store        Repository
	Provider     Provider
	Tool         Tool
	// Pause is the crash-test hook: it receives a named point of the loop and may stop the run there, so tests can kill the process between two durable writes. Unlike Observer it is required by Run, CompactNow and tool launches.
	Pause func(context.Context, string) error
	// Observer receives the run's progress; nil reports nothing.
	Observer Observer
	// Limits bounds what the run may spend.
	Limits LoopLimits
	// AllowUnknownUsage accepts turns whose usage the endpoint did not report. Admission allows it only for an unbudgeted primary run, so nothing depends on the missing counts.
	AllowUnknownUsage bool
	Cost              func(Usage) *float64
	// Equivalent prices a subscription request at the public API prices of the same model, or is nil for a model billed per token.
	Equivalent func(Usage) *float64
	// EarlyResults delivers the last call of a turn after its grace window expires once at least one command finished, instead of waiting for every command, so the model can continue while slow commands still run.
	EarlyResults bool
	// EarlyGrace is how long EarlyResults waits for all commands in a call to finish before returning early. Zero uses DefaultEarlyGrace (5 seconds); a negative value disables the grace window.
	EarlyGrace time.Duration
	// EditWait is how long a command waits for the edits before it in its list. Zero uses the constant EditWait (5 seconds).
	EditWait time.Duration
	// Interrupted is the finalize policy for declared tool calls that never recorded a result.
	Interrupted func(started bool) Result
	// Window is the model's context window in tokens; zero disables compaction.
	Window int64
	// WindowAssumed says that nothing states the model's window, for the notice of a compaction.
	WindowAssumed bool
	// Density estimates the tokens of request bytes for the model's tokenizer. LearnDensity updates it after completed requests with reported input tokens for models without a known tokenizer.
	Density      Density
	LearnDensity bool
	// OutputLowered is called when a request's output ceiling is lowered to fit a tight --max-tokens budget; nil reports nothing.
	OutputLowered func(requested, lowered int64)
	// Compactor summarizes the history when the next request would not fit the window. SummaryProvider sends the summary request: the run's own model without the room for tool output a turn keeps free, because a summary runs no tools.
	Compactor       Compactor
	SummaryProvider Provider
	// Checkpoints asks the provider for its own compaction of the history whenever the run compacts, or is nil when the model record does not enable native compaction.
	Checkpoints CheckpointProvider
	// Answer checks the final answer of a run with a schema; nil accepts any answer. A rejected answer gets one correction step, and a second rejection ends the run with StatusSchemaMismatch.
	Answer func(text string) error
	// Check runs the project's check commands after a final answer; nil runs none. A failure sends its output to the model, at most CheckAttempts times, after which the run ends with StatusCheckFailed.
	Check Checker
	// CheckResults reads the final per-command counters after any last checks at a limit.
	CheckResults  func() []CheckResult
	CheckAttempts int
	// CheckAfterLimit runs the project checks once when a step, token or context limit or a repeating response stops the run; nil runs none.
	CheckAfterLimit LimitChecker
	// AfterRun runs the after_run hooks once the run's ending is known and before it is finalized, so their results are stored with the run; nil runs none. It is not called for a canceled run or one whose time ran out.
	AfterRun func(ctx context.Context, run Run, ending Ending)
	// HookResults reads the outcome of every hook that ran, for run_finished.
	HookResults func() []CheckResult
}

// LoopLimits bounds one run of the loop. Admission decides the steps and the token limit, the model's plan the output ceiling and the settings the command list, and the loop reads them all from here.
type LoopLimits struct {
	// MaxSteps is the most model requests the run may make; zero leaves the run unbounded.
	MaxSteps int
	// TokenLimit is the billed token limit; zero leaves the run unbounded.
	TokenLimit int64
	// MaxOutput is the output ceiling of one request.
	MaxOutput int64
	// MaxCommands bounds the command list of one call; zero leaves it unbounded.
	MaxCommands int
}

// SchemaError is the reason a run with a schema ended without a matching answer.
type SchemaError struct{ Cause error }

// Error says why the last answer did not match.
func (schemaError *SchemaError) Error() string {
	return "the final answer did not match the schema: " + schemaError.Cause.Error()
}

// Unwrap exposes the validation error.
func (schemaError *SchemaError) Unwrap() error { return schemaError.Cause }

// correction is the message that asks the model to answer again. It repeats the validation error, because the model fixes a named problem more reliably than a vague one, and restates that only the JSON value may be sent.
func correction(cause error) string {
	reason := cause.Error()
	// The validator's public message leaves out the rejected value; the model needs it to fix the answer, and the correction stays in the local store.
	var detailed interface{ Detail() string }
	if errors.As(cause, &detailed) {
		reason = detailed.Detail()
	}
	return "Your final answer does not match the required JSON schema: " + reason + ". Answer again with only one JSON value that matches the schema, without Markdown fences or any other text."
}

// Observer receives the progress a Loop reports while it runs. The loop calls it from the goroutine that runs the loop, one event at a time. Only Turn can stop the run: the other events are for display and for collecting the run's result.
type Observer interface {
	// Ready is called before each model request is sent.
	Ready()
	// Text receives each text delta while a turn streams.
	Text(delta string)
	// Turn receives the text of each completed turn after it is stored. final is true for the turn that ends the run: it calls no tools and no late result is pending. An error fails the run, because the answer could not be shown.
	Turn(text string, final bool) error
	// ToolStarted is called for each command of a call just before the commands launch. For a command that waits for its turn, it is called once the command has started, or with a later request when the call returned before that.
	ToolStarted(Command)
	// ToolFinished is called for each command that exits, once its result is recorded, including a command whose result arrives late with a later request. It is also called for a command that could not run (err is set) and for a call answered without running anything; neither has a recorded process result.
	ToolFinished(Finished, error)
	// Compacting is called before each summary request, so progress can say why the run is busy without a model turn.
	Compacting()
	// Compacted is called for each completed compaction, for the notice and the run's result.
	Compacted(Compaction)
}

// UsageObserver is an optional part of an Observer: it receives the usage of each model turn once the turn is stored. It is separate so that observers that only show progress need not implement it.
type UsageObserver interface {
	Usage(Usage)
}

// NoObserver ignores every event. Embed it in a type that implements only the events it needs; the embedding type's own methods take precedence over these.
type NoObserver struct{}

// Ready ignores the event.
func (NoObserver) Ready() {}

// Text ignores the event.
func (NoObserver) Text(string) {}

// Turn ignores the event and never stops the run.
func (NoObserver) Turn(string, bool) error { return nil }

// ToolStarted ignores the event.
func (NoObserver) ToolStarted(Command) {}

// ToolFinished ignores the event.
func (NoObserver) ToolFinished(Finished, error) {}

// Compacting ignores the event.
func (NoObserver) Compacting() {}

// Compacted ignores the event.
func (NoObserver) Compacted(Compaction) {}

// observer returns the loop's observer, or one that ignores every event, so a loop built only to finalize or recover a run needs no observer.
func (loop Loop) observer() Observer {
	if loop.Observer == nil {
		return NoObserver{}
	}
	return loop.Observer
}

// Finalize ends a run: it stops the run's tool processes, finalizes its child runs and records the outcome. It also serves stale-run recovery. Cleanup happens without a SQL transaction; only durable results release protection. The outcome's Interrupted policy comes from the loop.
func (loop Loop) Finalize(ctx context.Context, run Run, outcome Outcome) error {
	processes, err := loop.Store.Processes(ctx, run)
	if err != nil {
		return err
	}
	for _, process := range processes {
		if err = loop.Tool.Stop(ctx, process); err != nil {
			if markErr := loop.Store.Unverifiable(ctx, run, process); markErr != nil {
				return fmt.Errorf("%w; recording cleanup failure: %w", err, markErr)
			}
			return err
		}
		if err = loop.Store.CleanProcess(ctx, run, process); err != nil {
			return err
		}
	}
	if err = loop.finalizeChildren(ctx, run); err != nil {
		return err
	}
	if loop.BeforeFinish != nil && !outcome.Recovered {
		loop.BeforeFinish()
		// Large projects can take longer to snapshot than the process cleanup timeout.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
	}
	outcome.Interrupted = loop.Interrupted
	return loop.Store.Finish(ctx, run, outcome)
}

// finalizeChildren recovers every unfinished subagent run of a run before the run itself finishes, so no child outlives the run that owns its budget.
func (loop Loop) finalizeChildren(ctx context.Context, run Run) error {
	for {
		children, err := loop.Store.Children(ctx, run)
		if err != nil || len(children) == 0 {
			return err
		}
		for _, child := range children {
			recovery, err := loop.Store.RecoverChild(ctx, child)
			if err != nil {
				var busy BusyError
				if !errors.As(err, &busy) || !busy.Busy() {
					return err
				}
				// A child may still be finishing after its launch group received SIGTERM.
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(20 * time.Millisecond):
				}
				continue
			}
			if recovery.ID != "" {
				if err = loop.Finalize(ctx, recovery, Outcome{Status: StatusFailed, Cause: CauseParentFinished, Message: "parent finished", Recovered: true, Release: true}); err != nil {
					return err
				}
			}
		}
	}
}

// runState is what one Run carries from request to request.
type runState struct {
	run Run
	// billed is what completed and failed requests of this run spent.
	billed int64
	// uncertain is set once a request of this run billed an unknown amount. A run with a token limit then sends nothing more, because its spending can no longer be bounded.
	uncertain bool
	// previousBytes is the size of the last request, so a request reserves only its new input.
	previousBytes int64
	// reasoningRetried is set once the run dropped replayed reasoning after a rejection, and checkpointDropped once it dropped the replayed compaction too, which bounds the retries of a rejected replay to two.
	reasoningRetried  bool
	checkpointDropped bool
	// base is what the last completed request of the epoch reported, from which the next request's context estimate starts.
	base ContextBase
	// compactions counts summary generations; compactedSinceStep is set from a compaction until the next step completes, so a compaction that frees too little stops the run instead of repeating.
	compactions        int
	compactedSinceStep bool
	// checkpointFailed is why a checkpoint request of this run failed, so the rest of the run compacts with the text summary alone instead of repeating a request the provider refuses, and records the same reason.
	checkpointFailed string
	// late follows commands that still run after their call was delivered.
	late *late
	// queue is closed once the last command that must run in order has ended, or nil before the first one.
	queue <-chan struct{}
	// corrected is set once a final answer was rejected and the model was asked again.
	corrected bool
	// calledTools is set once the run made a tool call, and checkAttempts counts the failed checks sent back to the model.
	calledTools   bool
	checkAttempts int
	// loopRetried is set from the retry of a response that repeated itself until the next turn completes, and loopRetries counts those retries over the whole run.
	loopRetried bool
	loopRetries int
	// density is the active byte-to-token density for this run, updated after completed requests when LearnDensity is enabled.
	density Density
	// outputFitted is set while the latest request carries an output ceiling that the window lowered, so an answer that stops there is a full window, not a ceiling the user chose.
	outputFitted bool
}

// effectiveDensity returns state.density when set, falling back to fallback.
func (state *runState) effectiveDensity(fallback Density) Density {
	if state.density.PerThousand > 0 {
		return state.density
	}
	return fallback
}

// Run finalizes every admitted invocation, including interrupted or failed requests. It repeats model requests and tool calls until the model answers without calls, a limit is reached or an error occurs, and returns how the run ended.
func (loop Loop) Run(ctx context.Context, run Run) (ending Ending, err error) {
	state := &runState{run: run, late: newLate(), density: loop.Density}
	defer func() {
		state.late.stopAll()
		check := loop.checkAfterLimit(ctx, state, err)
		ending, err = loop.conclude(ctx, state.run, err, check)
	}()
	if err = loop.Pause(ctx, "after_admission"); err != nil {
		return ending, err
	}
	if loop.Window > 0 {
		if state.base, err = loop.Store.ContextBase(ctx, run); err != nil {
			return ending, err
		}
	}
	for step := 0; loop.Limits.MaxSteps == 0 || step < loop.Limits.MaxSteps; {
		if err = loop.deliverLate(ctx, state, false); err != nil {
			return ending, err
		}
		if err = loop.requested(ctx, state); err != nil {
			return ending, err
		}
		turn, retry, stepErr := loop.request(ctx, state)
		if stepErr != nil {
			return ending, stepErr
		}
		if retry {
			continue
		}
		step++
		if len(turn.Calls) == 0 {
			// The model answered while commands still ran. It sees their results first and answers again, so no run ends with results the model never saw.
			if state.late.pending() {
				if err = loop.deliverLate(ctx, state, true); err != nil {
					return ending, err
				}
				continue
			}
			// The checks run before the schema check: an answer that a failing check sends back is replaced anyway, so its shape does not matter yet.
			failure, checkErr := loop.check(ctx, state)
			if checkErr != nil {
				return ending, checkErr
			}
			sendBack := failure != nil && state.checkAttempts < loop.CheckAttempts
			// The observer learns only now whether this answer ends the run, so an answer that a failing check made out of date is shown as progress instead of as the final answer.
			if err = loop.observer().Turn(turn.Text, !sendBack); err != nil {
				return ending, err
			}
			if sendBack {
				state.checkAttempts++
				if err = loop.Store.FailedCheck(ctx, state.run, *failure); err != nil {
					return ending, err
				}
				continue
			}
			if failure != nil {
				return ending, &CheckError{Failure: *failure}
			}
			if loop.Answer != nil {
				if mismatch := loop.Answer(turn.Text); mismatch != nil {
					if state.corrected {
						return ending, &SchemaError{Cause: mismatch}
					}
					state.corrected = true
					if err = loop.Store.Correction(ctx, state.run, correction(mismatch)); err != nil {
						return ending, err
					}
					continue
				}
			}
			return ending, loop.Pause(ctx, "before_finish")
		}
		state.calledTools = true
		if err = loop.runTools(ctx, state, turn.Calls); err != nil {
			return ending, err
		}
	}
	return ending, &LimitError{Kind: LimitSteps, Message: "step limit reached"}
}

// conclude decides how the run ended from the error that ended it (see Ended), then finalizes the run. A failed finalization turns any ending into a local failure, because the run's state is then unknown.
func (loop Loop) conclude(ctx context.Context, run Run, err error, check *CheckReport) (Ending, error) {
	ending := Ended(ctx, err)
	if ending.Cause == CauseLimitTime {
		err = &LimitError{Kind: LimitTime, Message: ending.Message}
	}
	// A canceled run must stop now, and one whose time ran out has none left for a hook.
	if loop.AfterRun != nil && ctx.Err() == nil {
		loop.AfterRun(ctx, run, ending)
	}
	// The run's own context may already be canceled, so cleanup needs a fresh one.
	cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	finalizationDone := measure.Begin(ctx, "run_finalization")
	outcome := Outcome{Status: ending.Status, Cause: ending.Cause, Message: ending.Message, Release: true, Check: check}
	if loop.CheckResults != nil {
		outcome.CheckResults = loop.CheckResults()
	}
	if loop.HookResults != nil {
		outcome.HookResults = loop.HookResults()
	}
	if operationErr := loop.Finalize(cleanup, run, outcome); operationErr != nil {
		err = fmt.Errorf("finalization blocked: %w", operationErr)
		ending = Ending{Status: StatusFailed, Cause: CauseLocalFailure, Message: err.Error(), Code: ExitFailure}
	}
	finalizationDone()
	measure.Mark(ctx, "run_complete")
	return ending, err
}

// request sends one model request and records its turn. retry reports that the same step runs again: the provider rejected replayed reasoning or the window overflowed and the projection was replaced, or the response repeated itself and was discarded.
func (loop Loop) request(ctx context.Context, state *runState) (turn Turn, retry bool, err error) {
	segments, size, estimate, err := loop.projection(ctx, state)
	if err != nil {
		return Turn{}, false, err
	}
	if segments, size, estimate, err = loop.fit(ctx, state, segments, size, estimate); err != nil {
		return Turn{}, false, err
	}
	if err = loop.Pause(ctx, "before_request"); err != nil {
		return Turn{}, false, err
	}
	ready := func() error { loop.observer().Ready(); return nil }
	var visible strings.Builder
	var firstOutput int64
	turn, err = loop.send(ctx, state, segments, size, estimate, loop.Limits.MaxOutput, ready, loop.Provider.Next, func(text string) {
		if firstOutput == 0 {
			firstOutput = time.Now().UnixMilli()
		}
		if text == "" {
			return
		}
		measure.Mark(ctx, "first_text")
		visible.WriteString(text)
		loop.observer().Text(text)
	})
	if turn.Text != "" {
		measure.Mark(ctx, "first_text")
	}
	turn.FirstOutputAtMS = firstOutput
	if err != nil {
		retry, err = loop.failed(ctx, state, segments, estimate, visible.String(), err)
		return Turn{}, retry, err
	}
	recordDone := measure.Begin(ctx, "assistant_record")
	turn, err = loop.Store.Assistant(ctx, state.run, turn)
	recordDone()
	if err != nil {
		return Turn{}, false, err
	}
	if !turn.Usage.Known() && !loop.AllowUnknownUsage {
		return Turn{}, false, errors.New("provider omitted required input/output usage; accounting is unknown and tools will not execute")
	}
	state.billed += turn.Usage.Billed()
	if observer, ok := loop.observer().(UsageObserver); ok {
		observer.Usage(turn.Usage)
	}
	state.previousBytes = size
	state.compactedSinceStep = false
	state.loopRetried = false
	if !turn.Usage.InputUnknown {
		state.base = ContextBase{Input: turn.Usage.Input, Segments: len(segments)}
		if loop.LearnDensity && size > 0 {
			var mediaTokens int64
			for _, segment := range segments {
				mediaTokens += referencedMediaTokens(segment.JSON)
			}
			if learned, ok := LearnedDensity(turn.Usage.Input-mediaTokens, size); ok {
				state.density = learned
				if setter, ok := loop.Compactor.(interface{ SetDensity(Density) }); ok {
					setter.SetDensity(learned)
				}
			}
		}
	}
	if loop.Limits.TokenLimit > 0 && state.billed >= loop.Limits.TokenLimit {
		return Turn{}, false, &LimitError{Kind: LimitTokens, Message: "billed token limit reached"}
	}
	if err = loop.Pause(ctx, "after_assistant_turn"); err != nil {
		return Turn{}, false, err
	}
	// A turn that may end the run is reported by Run, once the checks have decided whether it does.
	if len(turn.Calls) > 0 || state.late.pending() {
		if err = loop.observer().Turn(turn.Text, false); err != nil {
			return Turn{}, false, err
		}
	}
	return turn, false, nil
}

// checkAfterLimit runs the project checks once after a step, token or context limit or a repeating response stopped the run, so the user learns whether the unfinished work still passes. The model gets no attempt to fix a failure, because the limit has ended the run. A time limit or an interruption runs no checks: the user wanted the run to stop now, and a check can take minutes. The step limit ends the loop without an error, so it is recognized by its status.
func (loop Loop) checkAfterLimit(ctx context.Context, state *runState, err error) *CheckReport {
	if loop.CheckAfterLimit == nil || ctx.Err() != nil {
		return nil
	}
	var limit *LimitError
	if !errors.As(err, &limit) || limit.Kind != LimitSteps && limit.Kind != LimitTokens && limit.Kind != LimitContext && limit.Kind != LimitLoop {
		return nil
	}
	return loop.CheckAfterLimit(ctx, state.run, state.calledTools)
}

// check runs the project checks after a final answer, or returns nil without running them when the loop has no checker.
func (loop Loop) check(ctx context.Context, state *runState) (*CheckFailure, error) {
	if loop.Check == nil {
		return nil, nil
	}
	return loop.Check(ctx, state.run, state.calledTools)
}

// failed handles a request that produced no turn, after send recorded it as failed. A reasoning rejection before any visible text is retried once on a fresh projection epoch, and a request the window could not hold is retried once on a compacted one, as is a response that stopped at a ceiling the window had lowered; visible text is kept as a partial response so the next request knows what the user already saw. A response that repeated itself has its own rule (see responseLooped).
func (loop Loop) failed(ctx context.Context, state *runState, segments []Segment, estimate int64, visible string, cause error) (retry bool, err error) {
	var rejected *ReasoningError
	if visible == "" && errors.As(cause, &rejected) && !state.checkpointDropped {
		if dropped, err := loop.dropRejectedReplay(ctx, state, rejected); err != nil || dropped {
			return dropped, err
		}
	}
	var limit *LimitError
	if errors.As(cause, &limit) && limit.Kind == LimitLoop {
		return loop.responseLooped(ctx, state, visible, cause)
	}
	if visible == "" && loop.Compactor != nil && loop.Window > 0 && !state.compactedSinceStep && limit != nil && (limit.Kind == LimitContext || limit.Kind == LimitOutput && state.outputFitted) {
		if err = loop.compact(ctx, state, segments, estimate, CompactOverflowCause); err != nil {
			return false, err
		}
		return true, nil
	}
	if visible != "" {
		if err = loop.Store.Partial(context.Background(), state.run, visible); err != nil {
			return false, err
		}
	}
	return false, cause
}

// MaxLoopRetries is how often one run sends a request again because the response repeated itself. A second such response in a row ends the run earlier.
const MaxLoopRetries = 3

// responseLooped handles a response that the server stopped because it repeated itself. The notice goes into the history first, because the same request at temperature 0 would probably repeat itself again, and it is stored when the run ends here too, so the next prompt does not find an unexplained gap. The repeated text is not stored, because it would show the model the same pattern again. The user may have seen that text, so it is reported as progress and never as the final answer.
func (loop Loop) responseLooped(ctx context.Context, state *runState, visible string, cause error) (retry bool, err error) {
	if err = loop.Store.ResponseLoop(context.WithoutCancel(ctx), state.run); err != nil {
		return false, err
	}
	if visible != "" {
		if err = loop.observer().Turn(visible, false); err != nil {
			return false, err
		}
	}
	if state.loopRetried || state.loopRetries >= MaxLoopRetries {
		return false, cause
	}
	state.loopRetried = true
	state.loopRetries++
	return true, nil
}

// dropRejectedReplay moves the run to a new epoch without the replay the provider rejected, and reports whether it did, so the request can be sent again. The first rejection drops reasoning, or the compaction checkpoint when the provider named it. OpenAI reports a rejected encrypted compaction with the same error as rejected reasoning, so a rejection after reasoning was dropped drops the checkpoint too. The provider refused a compaction it wrote, so the rest of the run compacts with uio's summary instead of asking for another. When the history replays no checkpoint, a rejection after reasoning was dropped has nothing left to drop, and the run does not send the same request again. Callers stop retrying once checkpointDropped is set.
func (loop Loop) dropRejectedReplay(ctx context.Context, state *runState, rejected *ReasoningError) (bool, error) {
	cause := RebuildRejectedReasoning
	if rejected.Checkpoint || state.reasoningRetried {
		cause = RebuildRejectedCheckpoint
	}
	run, err := loop.Store.ResetProjection(ctx, state.run, cause)
	if errors.Is(err, ErrNoCheckpoint) {
		if state.reasoningRetried {
			state.checkpointDropped = true
			return false, nil
		}
		cause = RebuildRejectedReasoning
		run, err = loop.Store.ResetProjection(ctx, state.run, cause)
	}
	if err != nil {
		return false, err
	}
	state.run, state.reasoningRetried, state.base, state.previousBytes = run, true, ContextBase{}, 0
	if cause == RebuildRejectedCheckpoint {
		state.checkpointDropped, state.checkpointFailed = true, CheckpointRejected
		// The history the dropped checkpoint replaced is back, so compacting it again is progress, not a repeat.
		state.compactedSinceStep = false
	}
	return true, nil
}

// runTools executes a turn's calls in order: each call's commands run at the same time, and the next call starts once every command of the previous one finished. Only the last call may deliver early, because no request can be sent before every call has a result. While tool access is revoked, every call is refused instead.
func (loop Loop) runTools(ctx context.Context, state *runState, calls []Call) error {
	for index, call := range calls {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var err error
		if state.run.Tools {
			err = loop.runCall(ctx, state, call, loop.EarlyResults && index == len(calls)-1)
		} else {
			err = loop.revoked(ctx, state.run, call)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// send is the one path every model request of the run takes, a turn as well as a summary or checkpoint: it checks the request against the token limit, journals its attempts, bills the spending of failed attempts, records a request that produced no turn as failed and prices a completed one. Only the new input since the previous request is reserved, plus output, the request's output ceiling, because the prefix is the previous request's and cache reads are not billed; actual uncached usage can still exhaust the limit after a cache miss. ready runs once the request is admitted, just before it is sent.
func (loop Loop) send(ctx context.Context, state *runState, segments []Segment, size, estimate, output int64, ready func() error, provider func(context.Context, Request, func(string)) (Turn, error), delta func(string)) (Turn, error) {
	density := state.effectiveDensity(loop.Density)
	inputReserve := density.Tokens(size - state.previousBytes)
	requestMaxOutput := 0
	// Lower a turn request's output ceiling to what the token budget still has left, down to MinOutputCeiling, so small budgets like --max-tokens 5000 work with a 4,096-token default ceiling. Summary requests keep their own ceiling so compaction is not started without room to finish the summary.
	if loop.Limits.TokenLimit > 0 && !state.uncertain && state.run.Intent != IntentCompaction {
		remaining := loop.Limits.TokenLimit - state.billed - inputReserve
		if output > remaining && remaining >= MinOutputCeiling {
			requested := output
			output = remaining
			requestMaxOutput = int(output)
			if loop.OutputLowered != nil {
				loop.OutputLowered(requested, output)
			}
		}
	}
	// The budget keeps reserving the unlowered ceiling, because a subscription endpoint ignores the one that is sent.
	state.outputFitted = false
	if state.run.Intent != IntentCompaction {
		if fitted := loop.windowOutput(estimate, output); fitted < output {
			requestMaxOutput, state.outputFitted = int(fitted), true
		}
	}
	spend := &attemptBudget{limit: loop.Limits.TokenLimit, billed: state.billed, reserve: inputReserve + output, reserved: 1, ambiguous: state.uncertain}
	if err := spend.admit(); err != nil {
		return Turn{}, err
	}
	if err := ready(); err != nil {
		return Turn{}, err
	}
	var mediaTokens int64
	for _, segment := range segments {
		mediaTokens += referencedMediaTokens(segment.JSON)
	}
	state.run.RequestID = 0
	state.run.RequestBytes = 0
	if mediaTokens == 0 && size > 0 {
		state.run.RequestBytes = size
	}
	journal := &requestJournal{store: loop.Store, run: &state.run, budget: spend, cost: loop.Cost, equivalent: loop.Equivalent}
	turn, err := provider(ctx, Request{Segments: segments, Estimate: estimate, MaxOutput: requestMaxOutput, CacheKey: state.run.CacheKey, Attempts: journal.observer()}, delta)
	state.billed += spend.extra
	state.uncertain = spend.ambiguous
	if err != nil {
		state.uncertain = spend.uncertain()
		// The request failed, possibly because ctx ended, but the journal must still record that.
		if failErr := loop.Store.FailRequest(context.WithoutCancel(ctx), state.run); failErr != nil {
			return Turn{}, failErr
		}
		return Turn{}, err
	}
	if loop.Cost != nil {
		turn.CostUSD = loop.Cost(turn.Usage)
	}
	if loop.Equivalent != nil {
		turn.EquivalentUSD = loop.Equivalent(turn.Usage)
	}
	return turn, nil
}

// requestJournal records the physical attempts of one logical request. The first attempt creates the request record in the same transaction, so a request never exists without an attempt; later attempts are retries of it.
type requestJournal struct {
	store  Journal
	run    *Run
	budget *attemptBudget
	cost   func(Usage) *float64
	// equivalent prices a failed attempt at the API prices too, so a subscription's equivalent spending includes the retries it paid for.
	equivalent func(Usage) *float64
}

// observer returns the hooks the transport calls around each physical attempt.
func (journal *requestJournal) observer() AttemptObserver {
	return AttemptObserver{Begin: journal.begin, End: journal.end}
}

// begin checks the retry against the budget and journals the attempt, creating the request record for the first one.
func (journal *requestJournal) begin(ctx context.Context, ordinal int) (int64, error) {
	if err := journal.budget.begin(ordinal); err != nil {
		return 0, err
	}
	if journal.run.RequestID == 0 {
		request, attempt, err := journal.store.BeginRequestAttempt(ctx, *journal.run, ordinal)
		if err == nil {
			journal.run.RequestID = request
		}
		return attempt, err
	}
	return journal.store.BeginAttempt(ctx, *journal.run, ordinal)
}

// end counts the attempt against the budget and journals how it ended.
func (journal *requestJournal) end(ctx context.Context, id int64, result AttemptResult) error {
	journal.budget.end(&result, journal.cost, journal.equivalent)
	return journal.store.EndAttempt(ctx, *journal.run, id, result)
}
