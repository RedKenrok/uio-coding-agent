package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/measure"
)

// Compaction limits. They are fixed rather than settings: each one is a share of the model's context window, so the window already scales them, and a user who wants compaction to start earlier configures a smaller context_window for the model.
const (
	// CompactThreshold is the share of the window, in percent, above which a request is not sent before the history is compacted. The rest of the window absorbs the error of the token estimate and leaves room for the next step and the summary request; a small window compacts earlier when they need more.
	CompactThreshold = 85
	// CompactProgress is the share the estimate must fall below after a compaction; a compaction that frees less would only fire again on the next step.
	CompactProgress = 60
	// MaxCompactions guards against a loop of compactions within one run. Each summary generation counts, including a retry after an invalid summary.
	MaxCompactions = 4
	// SummaryOutput is the output ceiling of a summary generation, in tokens.
	SummaryOutput = 8192
	// SummaryAllowance covers what a renderer adds around the summary instructions, in bytes, like the envelope of the user message that carries them.
	SummaryAllowance = 4096
	// SummaryTimeout bounds one summary generation; the run's own deadline can be shorter.
	SummaryTimeout = 300 * time.Second
	// MaxCheckpointBytes bounds a provider's own compaction, which every later request of the epoch repeats. A larger one is not used.
	MaxCheckpointBytes = 2 << 20
)

// Reasons why a run whose model enables native compaction compacted without the provider's checkpoint, recorded with the context_compacted event.
const (
	// CheckpointFailed: the checkpoint request failed, for example because the provider refused it for this model.
	CheckpointFailed = "failed"
	// CheckpointInvalid: the provider answered with something other than one compaction.
	CheckpointInvalid = "invalid"
	// CheckpointOversized: the compaction exceeded MaxCheckpointBytes or its start did not fit the window.
	CheckpointOversized = "oversized"
	// CheckpointRejected: the provider refused a compaction it wrote earlier when a request replayed it.
	CheckpointRejected = "rejected"
)

// ErrCheckpointOversized is the validation failure of a checkpoint whose compacted start does not fit the window, so the next attempt writes uio's own summary instead.
var ErrCheckpointOversized = errors.New("the compacted start with the provider's compaction does not fit half of the context window")

// Compaction causes, recorded with each context_compacted event.
const (
	CompactThresholdCause = "threshold"
	CompactOverflowCause  = "overflow"
	CompactManualCause    = "manual"
	// CompactSwitchCause writes a readable summary of a history whose latest compaction only the provider can read, before the conversation continues with another model.
	CompactSwitchCause = "switch"
	// CompactRequestedCause starts from a summary that the agent wrote itself and handed over with "uio agent compact", so it sends no summary request.
	CompactRequestedCause = "requested"
)

// CompactionRequest is a compaction the agent asked for during its own run. Summary replaces the history before Turn, the local event number of the assistant turn whose command asked. That turn and everything after it stay verbatim, because the agent wrote the summary before it saw their results.
type CompactionRequest struct {
	Turn    int64
	Summary string
}

// RequestIntent tells a model request that continues the run apart from one that only summarizes its history. Both are journaled, budgeted and billed as requests of the run.
type RequestIntent string

const (
	IntentTurn       RequestIntent = "turn"
	IntentCompaction RequestIntent = "compaction"
)

// Density is how many tokens a model's tokenizer spends on request bytes, PerThousand tokens for every thousand bytes, and how many tokens a provider adds to every request beyond what it was sent, such as the system prompt Anthropic adds for tool use. The zero value is DenseTokens, so a caller that knows no tokenizer errs high.
type Density struct {
	PerThousand int64
	Request     int64
}

// O200kTokens and DenseTokens are the densities of the tokenizer families. Each is at or above the reported input of every captured request of its family (docs/technical/performance/findings.md#context-estimate-density): o200k requests reached 0.19 tokens per byte, Claude requests 0.35 once they are larger than a few kilobytes, and small Claude and Chat requests up to 0.73, because of the tokens the provider adds. Claude's vocabulary is the densest measured, so its density serves every model whose tokenizer is unknown.
var (
	O200kTokens = Density{PerThousand: 300}
	DenseTokens = Density{PerThousand: 500, Request: 256}
)

// DensityFor returns the density of a model record's tokenizer family.
func DensityFor(tokenizer string) Density {
	if tokenizer == "o200k" {
		return O200kTokens
	}
	return DenseTokens
}

// LearnedDensity derives a byte-to-token density from a provider's reported input tokens and the segment bytes that produced them, for models without a known tokenizer. Ratios outside [150, 1500] tokens per 1,000 bytes are ignored so endpoints reporting placeholder token counts do not under- or over-estimate future requests.
func LearnedDensity(inputTokens, requestBytes int64) (Density, bool) {
	if inputTokens <= 0 || requestBytes <= 0 {
		return DenseTokens, false
	}
	perThousand := (inputTokens*1000 + requestBytes - 1) / requestBytes
	if perThousand < 150 || perThousand > 1500 {
		return DenseTokens, false
	}
	return Density{PerThousand: perThousand}, true
}

// Tokens estimates the tokens of request bytes, rounded up. A provider's overflow error catches an estimate that is still too low.
func (density Density) Tokens(bytes int64) int64 {
	if density.PerThousand <= 0 {
		density = DenseTokens
	}
	return (max(bytes, 0)*density.PerThousand + 999) / 1000
}

// RequestTokens estimates the input tokens of a whole request of the given size, including what the provider adds to it.
func (density Density) RequestTokens(bytes int64) int64 {
	if density.PerThousand <= 0 {
		density = DenseTokens
	}
	return density.Tokens(bytes) + density.Request
}

// ContextBase is what the last completed request of the current epoch reported: its input tokens and how many segments it sent. Input zero means no request reported one.
type ContextBase struct {
	Input    int64
	Segments int
}

// ContextEstimate estimates the input tokens of a request: the reported input of the last completed request of the same epoch plus the estimated tokens of the segments appended since. Without a report it estimates every segment from its bytes, adds what the provider adds to a request, and counts each image or PDF a segment refers to from the tokens its reference carries. Counting bytes as tokens instead would refuse requests at about a third of the real window.
func ContextEstimate(base ContextBase, segments []Segment, density Density) int64 {
	if density.PerThousand <= 0 {
		density = DenseTokens
	}
	from := 0
	if base.Input > 0 && base.Segments <= len(segments) {
		from = base.Segments
	} else {
		base.Input = 0
	}
	if base.Input == 0 {
		return density.Request + SegmentTokens(segments, density)
	}
	return base.Input + SegmentTokens(segments[from:], density)
}

// SegmentTokens estimates the tokens of segments within a request, without what the provider adds to the request as a whole.
func SegmentTokens(segments []Segment, density Density) int64 {
	var bytes, media int64
	for _, segment := range segments {
		bytes += int64(len(segment.JSON))
		media += referencedMediaTokens(segment.JSON)
	}
	return density.Tokens(bytes) + media
}

// StepReserve is the room a request keeps free for the next step: the model's answer and, with tool access, the output of the tools it calls. It is a twelfth of the window and at most 32,768 tokens, not the output ceiling, because a step rarely comes near a ceiling that can be half of the window. A step that needs more is compacted and sent again. Without tools the answer cannot need more than output, its ceiling. A window of 0 is unknown and reserves the whole ceiling.
func StepReserve(window, output int64, tools bool) int64 {
	if window <= 0 {
		return output
	}
	share := min(32768, window/12)
	if tools {
		return share
	}
	return min(output, share)
}

// windowOutput is the output ceiling to send with a request of estimate tokens, so that input and output together fit the window: some providers refuse a request whose input and ceiling exceed it. It never goes below the step's reserve; a request without that much room is refused before it is sent.
func (loop Loop) windowOutput(estimate, output int64) int64 {
	if loop.Window <= 0 {
		return output
	}
	return min(output, max(loop.Window-estimate, StepReserve(loop.Window, output, false)))
}

// SummaryRequest is the request a compaction sends: the run's history, possibly cut at an earlier step, followed by the summary instructions as the last segment. Estimate is its estimated input. A checkpoint request sends the same segments without the instructions, so both requests share a prefix the provider can read from its prompt cache.
type SummaryRequest struct {
	Segments []Segment
	Estimate int64
}

// Compaction describes one completed compaction for the run's notice, footer and result.
type Compaction struct {
	EventID        string `json:"event_id"`
	Cause          string `json:"cause"`
	EstimateBefore int64  `json:"estimate_before"`
	EstimateAfter  int64  `json:"estimate_after"`
	// Window is the context window the estimates are measured against.
	Window int64 `json:"-"`
	// WindowAssumed says that nothing states the model's window, so uio assumed it.
	WindowAssumed bool `json:"-"`
	// SummaryTokens is the output of the summary generation.
	SummaryTokens int64 `json:"-"`
	// KeptSteps is how many of the latest steps the new start repeats verbatim.
	KeptSteps int `json:"-"`
	// Checkpoint is the provider's own compaction of the summarized history, which the compacted epoch starts with in place of a summary, or nil. CheckpointBytes is its size once stored.
	Checkpoint      json.RawMessage `json:"-"`
	CheckpointBytes int             `json:"checkpoint_bytes,omitempty"`
	// CheckpointReason says why a model that enables native compaction compacted without a checkpoint.
	CheckpointReason string `json:"checkpoint_reason,omitempty"`
}

// Compactor turns a run's history into a summary and starts a compacted projection epoch from it. The agent loop decides when to compact and sends the summary request itself, so the request is journaled and budgeted like the run's other requests; the compactor only knows what to ask and how to continue from the answer.
//
// Request prepares the summary request for the history the next request would send, and Commit uses the latest prepared request, so the two are always called in that order.
type Compactor interface {
	// Reserve estimates the tokens that the summary instructions add to the history. earlier reports whether the history holds anything besides the latest user message, which a compaction repeats verbatim and so cannot shorten.
	Reserve(ctx context.Context, run Run) (tokens int64, earlier bool, err error)
	// Request builds the summary request for segments, the history the next request would send, whose input is estimate tokens. When the whole history does not fit limit tokens with the instructions, it is cut before an earlier step and the steps after the cut are kept verbatim.
	Request(ctx context.Context, run Run, segments []Segment, estimate, limit int64) (SummaryRequest, error)
	// Commit validates the summary in turn and starts the compacted epoch, which the returned run uses. An invalid summary returns an *InvalidSummaryError.
	Commit(ctx context.Context, run Run, turn Turn, compaction Compaction) (Run, Compaction, error)
	// Requested starts the compacted epoch from a summary the agent wrote, without a summary request. segments is the history the next request would send. A start that does not fit or saves nothing returns a *LimitError of kind LimitContext and changes nothing.
	Requested(ctx context.Context, run Run, segments []Segment, request CompactionRequest, compaction Compaction) (Run, Compaction, error)
}

// InvalidSummaryError reports a generated summary that cannot be used, so the loop may generate it once more.
type InvalidSummaryError struct{ Err error }

// Error describes why the summary failed validation.
func (invalid *InvalidSummaryError) Error() string {
	return "summary failed validation: " + invalid.Err.Error()
}

// Unwrap exposes the validation failure to errors.Is and errors.As.
func (invalid *InvalidSummaryError) Unwrap() error { return invalid.Err }

// compactionTrigger reports whether the history must be compacted before a request with estimate is sent. reserve is what the summary instructions would add. The second condition keeps the summary request itself possible: waiting another step could otherwise leave no room for it.
func (loop Loop) compactionTrigger(estimate, reserve int64, tools bool) bool {
	if loop.Window <= 0 {
		return false
	}
	next := StepReserve(loop.Window, loop.Limits.MaxOutput, tools)
	return estimate*100 > loop.Window*CompactThreshold || estimate+next+reserve > loop.Window
}

// summaryReserve is the room a summary request needs beyond the history, before the instructions are rendered: its output ceiling and the renderer allowance.
func (loop Loop) summaryReserve(density Density) int64 {
	return SummaryOutputFor(loop.Window) + density.Tokens(SummaryAllowance)
}

// SummaryOutputFor is the output ceiling of a summary generation for a model with window: SummaryOutput, but never more than a quarter of the window. A fixed 8,192 tokens would leave a model with a small window no room to answer even a short prompt. A window of 0 is unknown and does not lower the ceiling.
func SummaryOutputFor(window int64) int64 {
	if window > 0 {
		return min(SummaryOutput, window/4)
	}
	return SummaryOutput
}

// compact summarizes the run's history and continues on the compacted epoch. segments and estimate describe the request that did not fit. An invalid summary, a summary that repeated itself or a failed request is generated once more; both attempts count toward MaxCompactions.
func (loop Loop) compact(ctx context.Context, state *runState, segments []Segment, estimate int64, cause string) error {
	limit := loop.Window - loop.summaryReserve(state.effectiveDensity(loop.Density))
	if cause == CompactOverflowCause {
		// The provider found the request too long although the estimate fit, so the estimate is low for this history; the summary request must stay well below it.
		limit = min(limit, estimate*7/10)
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if state.compactions >= MaxCompactions {
			return &LimitError{Kind: LimitContext, Message: fmt.Sprintf("context window full after %d compactions in this run", MaxCompactions)}
		}
		state.compactions++
		request, err := loop.Compactor.Request(ctx, state.run, segments, estimate, limit)
		if err != nil {
			return err
		}
		loop.observer().Compacting()
		compacted := Compaction{Cause: cause, EstimateBefore: estimate, Window: loop.Window, WindowAssumed: loop.WindowAssumed}
		// A checkpoint takes the place of uio's summary, so its request is the compaction's only one. An encrypted checkpoint has no readable summary; an epoch for another model asks for one when it needs it (see SummaryNeededError in the store).
		var turn Turn
		native := false
		compacted.CheckpointReason = state.checkpointFailed
		if loop.Checkpoints != nil && state.checkpointFailed == "" {
			checkpoint, reason, err := loop.checkpoint(ctx, state, request)
			switch {
			case err != nil:
				return err
			case reason != "":
				state.checkpointFailed, compacted.CheckpointReason = reason, reason
			default:
				turn, native, compacted.Checkpoint = checkpoint, true, checkpoint.Checkpoint
			}
		}
		if !native {
			turn, err = loop.summarize(ctx, state, request.Segments, request.Estimate, loop.SummaryProvider.Next)
		}
		if err != nil {
			var limitErr *LimitError
			if ctx.Err() != nil || errors.As(err, &limitErr) && limitErr.Kind != LimitContext && limitErr.Kind != LimitLoop {
				return err
			}
			// The history the summary request sends can hold the replay the provider refuses. That is not a failed summary: dropping the replay lets the same attempt run again on the new epoch, at most twice per run.
			var rejected *ReasoningError
			if errors.As(err, &rejected) && !state.checkpointDropped {
				dropped, dropErr := loop.dropRejectedReplay(ctx, state, rejected)
				if dropErr != nil {
					return dropErr
				}
				if !dropped {
					lastErr = err
					continue
				}
				if segments, _, estimate, err = loop.projection(ctx, state); err != nil {
					return err
				}
				attempt--
				state.compactions--
				continue
			}
			if limitErr != nil && limitErr.Kind == LimitContext {
				limit = request.Estimate * 7 / 10
			}
			lastErr = err
			continue
		}
		compacted.SummaryTokens = turn.Usage.Output
		run, done, err := loop.Compactor.Commit(ctx, state.run, turn, compacted)
		var invalid *InvalidSummaryError
		if errors.As(err, &invalid) {
			if rejectErr := loop.reject(ctx, state, turn); rejectErr != nil {
				return rejectErr
			}
			// The next attempt writes uio's own summary rather than asking the provider for the same unusable one.
			if native {
				state.checkpointFailed = CheckpointInvalid
				if errors.Is(err, ErrCheckpointOversized) {
					state.checkpointFailed = CheckpointOversized
				}
			}
			lastErr = err
			continue
		}
		if err != nil {
			return err
		}
		state.billed += turn.Usage.Billed()
		run.Intent = ""
		state.run, state.base, state.previousBytes = run, ContextBase{}, 0
		state.compactedSinceStep = true
		loop.observer().Compacted(done)
		if cause != CompactManualCause && cause != CompactSwitchCause && done.EstimateAfter*100 >= loop.Window*CompactProgress {
			return &LimitError{Kind: LimitContext, Message: "compaction made no progress"}
		}
		return nil
	}
	return &LimitError{Kind: LimitContext, Message: "context window full and compaction failed: " + lastErr.Error()}
}

// requested applies the compaction that a command of the run asked for since the previous request, if any. It costs no model request, so it does not count toward MaxCompactions, and the automatic compaction stays available after it. One that cannot be applied leaves the history as it is and tells the model why, because the run can still continue.
func (loop Loop) requested(ctx context.Context, state *runState) error {
	request, found, err := loop.Store.TakeCompaction(ctx, state.run)
	if err != nil || !found {
		return err
	}
	if loop.Compactor == nil || loop.Window <= 0 {
		return loop.Store.CompactionSkipped(ctx, state.run, "the model's context window is unknown")
	}
	segments, _, estimate, err := loop.projection(ctx, state)
	if err != nil {
		return err
	}
	run := state.run
	// The run still names its latest request, which already settled with its own turn.
	run.RequestID = 0
	run, done, err := loop.Compactor.Requested(ctx, run, segments, request, Compaction{Cause: CompactRequestedCause, EstimateBefore: estimate, Window: loop.Window, WindowAssumed: loop.WindowAssumed})
	var limit *LimitError
	if errors.As(err, &limit) && limit.Kind == LimitContext {
		return loop.Store.CompactionSkipped(ctx, state.run, limit.Message)
	}
	if err != nil {
		return err
	}
	state.run, state.base, state.previousBytes = run, ContextBase{}, 0
	loop.observer().Compacted(done)
	return nil
}

// checkpoint asks the provider for its own compaction of the history the summary request covers. A failed or unusable answer returns the reason the compaction continues without it; only an ended context or the run's token limit returns an error, because those stop the compaction as well.
func (loop Loop) checkpoint(ctx context.Context, state *runState, request SummaryRequest) (Turn, string, error) {
	history, estimate := request.Segments, request.Estimate
	if last := len(history) - 1; last >= 0 {
		history, estimate = history[:last], estimate-state.effectiveDensity(loop.Density).Tokens(int64(len(history[last].JSON)))
	}
	turn, err := loop.summarize(ctx, state, history, estimate, func(ctx context.Context, request Request, _ func(string)) (Turn, error) {
		return loop.Checkpoints.Checkpoint(ctx, request)
	})
	if err != nil {
		var limitErr *LimitError
		if ctx.Err() != nil || errors.As(err, &limitErr) && limitErr.Kind == LimitTokens {
			return Turn{}, "", err
		}
		return Turn{}, CheckpointFailed, nil
	}
	reason := ""
	switch {
	case len(turn.Checkpoint) == 0:
		reason = CheckpointInvalid
	case len(turn.Checkpoint) > MaxCheckpointBytes:
		reason = CheckpointOversized
	}
	if reason != "" {
		return Turn{}, reason, loop.reject(ctx, state, turn)
	}
	return turn, "", nil
}

// summarize sends a summary or checkpoint request as a request of the run with intent compaction. It is checked against the token limit like a turn: new input since the previous request plus the output ceiling, because its prefix is the previous request's and cache reads are not billed. A turn the provider completed stays pending in the journal until Commit or RejectRequest settles it with its usage; a turn that cannot be used is settled here.
func (loop Loop) summarize(ctx context.Context, state *runState, segments []Segment, estimate int64, send func(context.Context, Request, func(string)) (Turn, error)) (Turn, error) {
	ctx, cancel := context.WithTimeout(ctx, SummaryTimeout)
	defer cancel()
	var size int64
	for _, segment := range segments {
		size += int64(len(segment.JSON))
	}
	state.run.Intent = IntentCompaction
	defer func() { state.run.Intent = "" }()
	turn, err := loop.send(ctx, state, segments, size, estimate, SummaryOutputFor(loop.Window), func() error { return loop.Pause(ctx, "before_compaction") }, send, func(string) {})
	if err != nil {
		return Turn{}, err
	}
	switch {
	case !turn.Usage.Known() && !loop.AllowUnknownUsage:
		err = errors.New("provider omitted required usage")
	case len(turn.Calls) != 0:
		err = errors.New("the model called a tool, which a summary request does not run")
	case loop.Limits.TokenLimit > 0 && state.billed+turn.Usage.Billed() > loop.Limits.TokenLimit:
		err = &LimitError{Kind: LimitTokens, Message: "billed token limit reached"}
	}
	if err != nil {
		if rejectErr := loop.reject(ctx, state, turn); rejectErr != nil {
			return Turn{}, rejectErr
		}
		return Turn{}, err
	}
	return turn, nil
}

// reject settles a completed summary request that produced no compaction. Its usage is known only when the provider reported it; otherwise the request stays uncertain.
func (loop Loop) reject(ctx context.Context, state *runState, turn Turn) error {
	ctx = context.WithoutCancel(ctx)
	var err error
	if turn.Usage.Known() {
		err = loop.Store.RejectRequest(ctx, state.run, turn)
		state.billed += turn.Usage.Billed()
	} else {
		err = loop.Store.FailRequest(ctx, state.run)
		state.uncertain = true
	}
	return err
}

// projection reads the request the run would send next, with its size in bytes and its estimated input tokens.
func (loop Loop) projection(ctx context.Context, state *runState) ([]Segment, int64, int64, error) {
	projectionDone := measure.Begin(ctx, "history_projection")
	segments, err := loop.Store.Projection(ctx, state.run)
	projectionDone()
	if err != nil {
		return nil, 0, 0, err
	}
	var size int64
	for _, segment := range segments {
		size += int64(len(segment.JSON))
	}
	return segments, size, ContextEstimate(state.base, segments, state.effectiveDensity(loop.Density)), nil
}

// fit compacts the history when the next request would not fit the window and returns the request to send instead. Rendering the summary instructions reads the whole history, so their exact size is only computed once the request comes within a quarter window of the limit; an index larger than that would not fit a summary request anyway. A first message that fits is sent as it is, although no summary request would fit beside it: there is no earlier history to summarize yet.
func (loop Loop) fit(ctx context.Context, state *runState, segments []Segment, size, estimate int64) ([]Segment, int64, int64, error) {
	if loop.Compactor == nil || loop.Window <= 0 {
		return segments, size, estimate, nil
	}
	reserve := loop.summaryReserve(state.effectiveDensity(loop.Density))
	if !loop.compactionTrigger(estimate, reserve+loop.Window/4, state.run.Tools) {
		return segments, size, estimate, nil
	}
	index, earlier, err := loop.Compactor.Reserve(ctx, state.run)
	if err != nil {
		return nil, 0, 0, err
	}
	if !loop.compactionTrigger(estimate, reserve+index, state.run.Tools) {
		return segments, size, estimate, nil
	}
	if !earlier && estimate+StepReserve(loop.Window, loop.Limits.MaxOutput, state.run.Tools) <= loop.Window {
		return segments, size, estimate, nil
	}
	if state.compactedSinceStep {
		return nil, 0, 0, &LimitError{Kind: LimitContext, Message: "compaction made no progress"}
	}
	if err = loop.compact(ctx, state, segments, estimate, CompactThresholdCause); err != nil {
		return nil, 0, 0, err
	}
	return loop.projection(ctx, state)
}

// CompactNow compacts the run's history once, whatever its size, and finalizes the run. It serves "uio compact" (cause CompactManualCause), which a user runs before a pause so the summary is generated while the provider's prompt cache still holds the history, and the readable summary written before a switch to another model (cause CompactSwitchCause).
func (loop Loop) CompactNow(ctx context.Context, run Run, cause string) (ending Ending, err error) {
	state := &runState{run: run, late: newLate(), density: loop.Density}
	defer func() {
		ending, err = loop.conclude(ctx, state.run, err, nil)
	}()
	if state.base, err = loop.Store.ContextBase(ctx, run); err != nil {
		return ending, err
	}
	segments, _, estimate, err := loop.projection(ctx, state)
	if err != nil {
		return ending, err
	}
	return ending, loop.compact(ctx, state, segments, estimate, cause)
}
