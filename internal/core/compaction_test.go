package core

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// TestContextEstimate protects the estimate of a request's input: every byte is estimated without a report, with what the provider adds to a request, a report covers the segments it sent, and a stale report is ignored.
func TestContextEstimate(t *testing.T) {
	segments := []Segment{{JSON: json.RawMessage(strings.Repeat("x", 1000))}, {JSON: json.RawMessage(strings.Repeat("y", 100))}}
	if got := ContextEstimate(ContextBase{}, segments, O200kTokens); got != 330 {
		t.Fatal("without a report every byte is estimated", got)
	}
	if got := ContextEstimate(ContextBase{}, segments, DenseTokens); got != 550+256 {
		t.Fatal("a dense tokenizer counts more tokens and the provider's additions", got)
	}
	if got := ContextEstimate(ContextBase{}, segments, Density{}); got != 550+256 {
		t.Fatal("an unknown tokenizer is estimated as dense", got)
	}
	if got := ContextEstimate(ContextBase{Input: 500, Segments: 1}, segments, DenseTokens); got != 550 {
		t.Fatal("a reported input counts the segments it sent and the provider's additions", got)
	}
	// A base from more segments than the request has belongs to another projection.
	if got := ContextEstimate(ContextBase{Input: 500, Segments: 3}, segments, O200kTokens); got != 330 {
		t.Fatal("stale base", got)
	}
}

// TestCompactionTrigger protects when compaction starts: above the threshold share of the window, or when the next step and the summary request would not fit, and never for an unknown window.
func TestCompactionTrigger(t *testing.T) {
	loop := Loop{Window: 100000, Limits: LoopLimits{MaxOutput: 1000}}
	reserve := loop.summaryReserve(loop.Density)
	if reserve != SummaryOutput+loop.Density.Tokens(SummaryAllowance) {
		t.Fatal("summary reserve", reserve)
	}
	// A small window lowers the summary's output ceiling to a quarter of it, so a short prompt still fits.
	if SummaryOutputFor(8000) != 2000 || SummaryOutputFor(0) != SummaryOutput {
		t.Fatal("summary ceiling", SummaryOutputFor(8000), SummaryOutputFor(0))
	}
	// Below the threshold, the next step and the summary request must still fit: a twelfth of the window for the step and the summary reserve.
	fits := loop.Window - loop.Window/12 - reserve
	for _, testCase := range []struct {
		estimate int64
		tools    bool
		want     bool
	}{
		{70000, false, false},
		{85000, false, false},
		{85001, false, true},
		{fits + 1, true, true},
		{fits, true, false},
	} {
		if got := loop.compactionTrigger(testCase.estimate, reserve, testCase.tools); got != testCase.want {
			t.Fatal(testCase, got)
		}
	}
	if (Loop{}).compactionTrigger(1<<40, reserve, true) {
		t.Fatal("an unknown window triggered")
	}
	// On the default window the threshold decides, even for a subscription model whose output ceiling is almost half of the window.
	large := Loop{Window: 272000, Limits: LoopLimits{MaxOutput: 128000}}
	if large.compactionTrigger(231200, reserve+1000, true) || !large.compactionTrigger(231201, reserve+1000, true) {
		t.Fatal("the output ceiling moved the trigger on a large window")
	}
	// On a small window the summary reserve alone decides.
	small := Loop{Window: 16000, Limits: LoopLimits{MaxOutput: 1000}}
	if !small.compactionTrigger(4000, reserve+500, true) || small.compactionTrigger(4000, reserve+500, false) {
		t.Fatal("reserve rule on a small window")
	}
}

// TestWindowOutputFitsBesideTheInput protects the output ceiling that is sent: it stays whole while it fits, shrinks to the room the input leaves, and never goes below the step's reserve.
func TestWindowOutputFitsBesideTheInput(t *testing.T) {
	loop := Loop{Window: 100000}
	for _, testCase := range []struct{ estimate, output, want int64 }{
		{50000, 32768, 32768},
		{80000, 32768, 20000},
		{95000, 32768, 8333},
		{95000, 4000, 4000},
	} {
		if got := loop.windowOutput(testCase.estimate, testCase.output); got != testCase.want {
			t.Fatal(testCase, got)
		}
	}
	if (Loop{}).windowOutput(1<<40, 32768) != 32768 {
		t.Fatal("an unknown window lowered the ceiling")
	}
}

// TestLoweredOutputLimitCompacts protects the retry of an answer that stopped at a ceiling the window had lowered: the run compacts and repeats the step. An answer that stopped at the full ceiling ends the run instead.
func TestLoweredOutputLimitCompacts(t *testing.T) {
	for _, fitted := range []bool{true, false} {
		compactor := &scriptedCompactor{after: 1000}
		loop := compactLoop(compactor, &compactStore{})
		state := &runState{run: Run{Tools: true}, late: newLate(), outputFitted: fitted}
		retry, err := loop.failed(context.Background(), state, nil, 80000, "", &LimitError{Kind: LimitOutput, Message: "stopped"})
		if retry != fitted || (err == nil) != fitted || (compactor.commits == 1) != fitted {
			t.Fatal(fitted, retry, err, compactor.commits)
		}
	}
}

// TestTokenLoopDoesNotCompact protects a response that repeated itself under a ceiling the window had lowered: the window is not full, so the run asks again instead of compacting, and only once in a row.
func TestTokenLoopDoesNotCompact(t *testing.T) {
	compactor, store := &scriptedCompactor{after: 1000}, &compactStore{}
	loop := compactLoop(compactor, store)
	state := &runState{run: Run{Tools: true}, late: newLate(), outputFitted: true}
	for _, want := range []bool{true, false} {
		retry, err := loop.failed(context.Background(), state, nil, 80000, "", &LimitError{Kind: LimitLoop, Message: "repeated"})
		if retry != want || (err == nil) != want {
			t.Fatal(want, retry, err)
		}
	}
	if compactor.requests != 0 || store.loops != 2 {
		t.Fatal(compactor.requests, store.loops)
	}
}

// loopingSummaryProvider answers its first summary requests, as many as loops, with a response that repeated itself, and the later ones with an empty document.
type loopingSummaryProvider struct {
	summaryProvider
	loops int
}

// Next counts the request and repeats itself or answers.
func (provider *loopingSummaryProvider) Next(ctx context.Context, request Request, delta func(string)) (Turn, error) {
	turn, err := provider.summaryProvider.Next(ctx, request, delta)
	if provider.calls <= provider.loops {
		return Turn{}, &LimitError{Kind: LimitLoop, Message: "repeated"}
	}
	return turn, err
}

// TestTokenLoopInSummaryIsAFailedSummary protects the retry rule of summaries: one that repeated itself is generated once more, and a second one ends the compaction as a full context window. The conversation gets no notice, because the model does not read its own summary requests again.
func TestTokenLoopInSummaryIsAFailedSummary(t *testing.T) {
	for loops, fails := range map[int]bool{1: false, 2: true} {
		compactor, store := &scriptedCompactor{after: 1000}, &compactStore{}
		loop := compactLoop(compactor, store)
		provider := &loopingSummaryProvider{loops: loops}
		loop.SummaryProvider = provider
		err := loop.compact(context.Background(), &runState{run: Run{Tools: true}, late: newLate()}, nil, 90000, CompactThresholdCause)
		var limit *LimitError
		if provider.calls != 2 || store.loops != 0 || fails != errors.As(err, &limit) || fails && (limit.Kind != LimitContext || !strings.Contains(limit.Message, "compaction failed: repeated")) || !fails && err != nil {
			t.Fatal(loops, provider.calls, store.loops, err)
		}
	}
}

// compactStore is a repository double with a 300000 byte history that counts rejected summary requests.
type compactStore struct {
	budgetStore
	rejected int
	resets   []string
	// loops counts the notices about a response that repeated itself.
	loops int
	// asked is the compaction a command asked for, which is taken once, and skipped the reasons given to the model.
	asked   *CompactionRequest
	skipped []string
}

// TakeCompaction returns the scripted request once.
func (store *compactStore) TakeCompaction(context.Context, Run) (CompactionRequest, bool, error) {
	if store.asked == nil {
		return CompactionRequest{}, false, nil
	}
	request := *store.asked
	store.asked = nil
	return request, true, nil
}

// CompactionSkipped records why a requested compaction was not applied.
func (store *compactStore) CompactionSkipped(_ context.Context, _ Run, reason string) error {
	store.skipped = append(store.skipped, reason)
	return nil
}

// ResponseLoop counts a notice about a response that repeated itself.
func (store *compactStore) ResponseLoop(context.Context, Run) error {
	store.loops++
	return nil
}

// RejectRequest counts a summary request that produced no compaction.
func (store *compactStore) RejectRequest(context.Context, Run, Turn) error {
	store.rejected++
	return nil
}

// ResetProjection records the cause and moves the run to a new epoch.
func (store *compactStore) ResetProjection(_ context.Context, run Run, cause string) (Run, error) {
	store.resets = append(store.resets, cause)
	run.Epoch++
	return run, nil
}

// ContextBase reports that no request has reported its input yet.
func (store *compactStore) ContextBase(context.Context, Run) (ContextBase, error) {
	return ContextBase{}, nil
}

// Projection returns a history far above the window, so every step wants to compact.
func (store *compactStore) Projection(context.Context, Run) ([]Segment, error) {
	return []Segment{{JSON: json.RawMessage(strings.Repeat("x", 300000))}}, nil
}

// scriptedCompactor is a compactor double: its first invalid commits are rejected as invalid summaries, and later ones report after as the estimate after compaction.
type scriptedCompactor struct {
	invalid  int
	after    int64
	commits  int
	requests int
	// first marks a history that holds only the first user message.
	first bool
	// turns and received keep what each commit was given.
	turns    []Turn
	received []Compaction
	// refusal is returned for a compaction the agent asked for; asked keeps the runs that such a compaction was given.
	refusal error
	asked   []Run
}

// Requested accepts the agent's summary, or refuses it with the scripted error, and moves the run to a new epoch.
func (compactor *scriptedCompactor) Requested(_ context.Context, run Run, _ []Segment, _ CompactionRequest, done Compaction) (Run, Compaction, error) {
	compactor.asked = append(compactor.asked, run)
	compactor.received = append(compactor.received, done)
	if compactor.refusal != nil {
		return run, done, compactor.refusal
	}
	run.Epoch++
	return run, done, nil
}

// Reserve reports a small summary instruction size, and an earlier history unless the script marks the first message.
func (compactor *scriptedCompactor) Reserve(context.Context, Run) (int64, bool, error) {
	return 100, !compactor.first, nil
}

// Request asks for a summary of the whole history and counts the request.
func (compactor *scriptedCompactor) Request(_ context.Context, _ Run, segments []Segment, estimate, _ int64) (SummaryRequest, error) {
	compactor.requests++
	instructions := Segment{Role: SegmentUser, JSON: json.RawMessage(`[{"role":"user","content":"summarize"}]`)}
	return SummaryRequest{Segments: append(append([]Segment{}, segments...), instructions), Estimate: estimate}, nil
}

// Commit rejects the first invalid summaries and then accepts, reporting the scripted estimate.
func (compactor *scriptedCompactor) Commit(_ context.Context, run Run, turn Turn, done Compaction) (Run, Compaction, error) {
	compactor.commits++
	compactor.turns, compactor.received = append(compactor.turns, turn), append(compactor.received, done)
	if compactor.commits <= compactor.invalid {
		return run, done, &InvalidSummaryError{Err: errors.New("bad")}
	}
	done.EstimateAfter = compactor.after
	return run, done, nil
}

// summaryProvider answers every summary request with an empty document and one token of usage.
type summaryProvider struct{ calls int }

// Next counts the request and answers.
func (provider *summaryProvider) Next(context.Context, Request, func(string)) (Turn, error) {
	provider.calls++
	return Turn{Text: "{}", Usage: Usage{Input: 1, Output: 1}}, nil
}

// compactLoop builds a loop over a 100000 token window that compacts with the given doubles.
func compactLoop(compactor *scriptedCompactor, store *compactStore) Loop {
	return Loop{Store: store, Provider: &cacheMissProvider{}, SummaryProvider: &summaryProvider{}, Tool: budgetTool{}, Window: 100000, Limits: LoopLimits{MaxOutput: 1000}, Compactor: compactor, Pause: func(context.Context, string) error { return nil }}
}

// TestRequestedCompaction protects a compaction the agent asked for: it sends no summary request, does not count toward the run's cap, names no settled request and moves the run to the new epoch. One that cannot be applied tells the model why and lets the run go on; another failure ends the run.
func TestRequestedCompaction(t *testing.T) {
	ctx := context.Background()
	for _, testCase := range []struct {
		name    string
		window  int64
		refusal error
		epoch   int64
		skipped string
		fails   bool
	}{
		{name: "applied", window: 100000, epoch: 5},
		{name: "too large", window: 100000, refusal: &LimitError{Kind: LimitContext, Message: "too large"}, epoch: 4, skipped: "too large"},
		{name: "store failure", window: 100000, refusal: errors.New("disk"), epoch: 4, fails: true},
		{name: "unknown window", epoch: 4, skipped: "the model's context window is unknown"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			compactor, store := &scriptedCompactor{refusal: testCase.refusal}, &compactStore{asked: &CompactionRequest{Turn: 7, Summary: "notes"}}
			loop := compactLoop(compactor, store)
			loop.Window = testCase.window
			state := &runState{run: Run{Epoch: 4, RequestID: 9}, late: newLate(), base: ContextBase{Input: 10}, previousBytes: 10}
			err := loop.requested(ctx, state)
			if (err != nil) != testCase.fails || state.run.Epoch != testCase.epoch || state.compactions != 0 || state.compactedSinceStep || loop.SummaryProvider.(*summaryProvider).calls != 0 {
				t.Fatal(err, state)
			}
			if strings.Join(store.skipped, ";") != testCase.skipped {
				t.Fatal(store.skipped)
			}
			for index, run := range compactor.asked {
				if run.RequestID != 0 || compactor.received[index].Cause != CompactRequestedCause {
					t.Fatal(run, compactor.received)
				}
			}
			if testCase.epoch == 5 && (state.base != ContextBase{} || state.previousBytes != 0) {
				t.Fatal("the new epoch kept the old input", state)
			}
			// The request was taken, so the next step asks for nothing.
			if err = loop.requested(ctx, state); err != nil || state.run.Epoch != testCase.epoch {
				t.Fatal(err, state.run.Epoch)
			}
		})
	}
}

// TestFirstMessageThatFitsIsNotCompacted protects a fresh conversation: its first message is sent as it is when only the room for a summary request is missing. The same request with an earlier history compacts, and so does a first message that does not fit.
func TestFirstMessageThatFitsIsNotCompacted(t *testing.T) {
	// 85,000 tokens leave room for the next step, but not for a summary.
	const fits, tooLarge = 85000, 92000
	for _, testCase := range []struct {
		name     string
		first    bool
		estimate int64
		want     int
	}{
		{"first message that fits", true, fits, 0},
		{"earlier history", false, fits, 1},
		{"first message that does not fit", true, tooLarge, 1},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			compactor := &scriptedCompactor{first: testCase.first, after: 1000}
			loop := compactLoop(compactor, &compactStore{})
			state := &runState{run: Run{Tools: true}, late: newLate(), density: loop.Density}
			if _, _, _, err := loop.fit(context.Background(), state, []Segment{{}}, 0, testCase.estimate); err != nil {
				t.Fatal(err)
			}
			if compactor.commits != testCase.want {
				t.Fatal("compactions", compactor.commits)
			}
		})
	}
}

// TestCompactionWithoutProgressStops protects against compacting before every step: the projection never shrinks in this script, so a compaction that frees nothing stops the run.
func TestCompactionWithoutProgressStops(t *testing.T) {
	compactor := &scriptedCompactor{after: 90000}
	store := &compactStore{}
	code, err := runCode(withSteps(compactLoop(compactor, store), 5), context.Background(), Run{Tools: true})
	var limit *LimitError
	if code != ExitLimit || !errors.As(err, &limit) || limit.Kind != LimitContext || limit.Message != "compaction made no progress" || compactor.commits != 1 {
		t.Fatal(code, err, compactor.commits)
	}
}

// TestCompactionRetriesInvalidSummaryAndCaps protects that an invalid summary is generated once more within the same compaction, and that every generation counts toward the run's cap.
func TestCompactionRetriesInvalidSummaryAndCaps(t *testing.T) {
	compactor := &scriptedCompactor{invalid: 2, after: 1000}
	store := &compactStore{}
	code, err := runCode(withSteps(compactLoop(compactor, store), 5), context.Background(), Run{Tools: true})
	if code != ExitLimit || err == nil || !strings.Contains(err.Error(), "compaction failed: summary failed validation") || compactor.commits != 2 || store.rejected != 2 {
		t.Fatal(code, err, compactor.commits, store.rejected)
	}
	compactor = &scriptedCompactor{after: 1000}
	loop := compactLoop(compactor, &compactStore{})
	state := &runState{run: Run{Tools: true}, late: newLate(), compactions: MaxCompactions}
	if err := loop.compact(context.Background(), state, nil, 90000, CompactThresholdCause); err == nil || !strings.Contains(err.Error(), "after 4 compactions") || compactor.requests != 0 {
		t.Fatal("cap", err, compactor.requests)
	}
}

// TestCompactionContinuesTheStep protects the state after a compaction: the observer is told, both generations are counted and the step continues on the compacted run.
func TestCompactionContinuesTheStep(t *testing.T) {
	compactor := &scriptedCompactor{invalid: 1, after: 1000}
	store := &compactStore{}
	loop := compactLoop(compactor, store)
	reported := &compactionReport{}
	loop.Observer = reported
	state := &runState{run: Run{Tools: true}, late: newLate()}
	segments, _ := store.Projection(context.Background(), state.run)
	if err := loop.compact(context.Background(), state, segments, 90000, CompactThresholdCause); err != nil {
		t.Fatal(err)
	}
	if len(reported.done) != 1 || reported.done[0].EstimateBefore != 90000 || reported.done[0].EstimateAfter != 1000 || !state.compactedSinceStep || state.compactions != 2 {
		t.Fatal(reported.done, state.compactions)
	}
}

// TestSummaryRetryStopsAfterUnknownUsage checks that a failed summary request is not generated again under a token limit when its stream broke before reporting usage, because the run can no longer tell how much of its limit is left.
func TestSummaryRetryStopsAfterUnknownUsage(t *testing.T) {
	provider := &unknownUsageProvider{status: "awaiting_usage"}
	loop := compactLoop(&scriptedCompactor{after: 1000}, &compactStore{})
	loop.SummaryProvider, loop.Limits.TokenLimit = provider, 10000000
	state := &runState{run: Run{Tools: true}, late: newLate()}
	err := loop.compact(context.Background(), state, nil, 90000, CompactThresholdCause)
	var limit *LimitError
	if !errors.As(err, &limit) || limit.Kind != LimitTokens || provider.requests != 1 {
		t.Fatal(err, provider.requests)
	}
}

// compactionReport keeps every compaction the loop reports.
type compactionReport struct {
	NoObserver
	done []Compaction
}

// Compacted keeps the compaction.
func (report *compactionReport) Compacted(done Compaction) { report.done = append(report.done, done) }

// checkpointProvider answers every checkpoint request with its scripted turn or error, and counts the requests and the segments they sent.
type checkpointProvider struct {
	turn     Turn
	err      error
	calls    int
	segments int
}

// Checkpoint counts the request and answers.
func (provider *checkpointProvider) Checkpoint(_ context.Context, request Request) (Turn, error) {
	provider.calls++
	provider.segments = len(request.Segments)
	return provider.turn, provider.err
}

// TestReadableCheckpointReplacesTheSummary protects the single request of a provider whose compaction is readable: the checkpoint turn is committed as the summary, without the summary instructions in its request and without a second request.
func TestReadableCheckpointReplacesTheSummary(t *testing.T) {
	compactor := &scriptedCompactor{after: 1000}
	loop := compactLoop(compactor, &compactStore{})
	summaries := &summaryProvider{}
	checkpoints := &checkpointProvider{turn: Turn{Text: "The user asked for a parser.", Checkpoint: json.RawMessage(`{"type":"compaction"}`), Usage: Usage{Input: 1, Output: 1}}}
	loop.SummaryProvider, loop.Checkpoints = summaries, checkpoints
	state := &runState{run: Run{Tools: true}, late: newLate()}
	segments := []Segment{{JSON: json.RawMessage(`[1]`)}, {JSON: json.RawMessage(`[2]`)}}
	if err := loop.compact(context.Background(), state, segments, 90000, CompactThresholdCause); err != nil {
		t.Fatal(err)
	}
	if summaries.calls != 0 || checkpoints.calls != 1 || checkpoints.segments != 2 || len(compactor.turns) != 1 || compactor.turns[0].Text != "The user asked for a parser." || string(compactor.received[0].Checkpoint) != `{"type":"compaction"}` {
		t.Fatal(summaries.calls, checkpoints.calls, checkpoints.segments, compactor.turns, compactor.received)
	}
}

// TestEncryptedCheckpointIsTheOnlyRequest protects the single request of a provider whose compaction is encrypted: the checkpoint turn is committed without a summary request.
func TestEncryptedCheckpointIsTheOnlyRequest(t *testing.T) {
	compactor := &scriptedCompactor{after: 1000}
	loop := compactLoop(compactor, &compactStore{})
	summaries := &summaryProvider{}
	loop.SummaryProvider, loop.Checkpoints = summaries, &checkpointProvider{turn: Turn{Checkpoint: json.RawMessage(`[{"type":"compaction"}]`), Usage: Usage{Input: 1, Output: 1}}}
	state := &runState{run: Run{Tools: true}, late: newLate()}
	if err := loop.compact(context.Background(), state, nil, 90000, CompactThresholdCause); err != nil {
		t.Fatal(err)
	}
	if summaries.calls != 0 || len(compactor.turns) != 1 || compactor.turns[0].Text != "" || string(compactor.received[0].Checkpoint) != `[{"type":"compaction"}]` || state.billed != 2 {
		t.Fatal(summaries.calls, compactor.turns, compactor.received, state.billed)
	}
}

// TestCheckpointFailureFallsBack protects the fallback: a failed checkpoint request leaves uio's summary to compact the history, records why, and is not sent again for the rest of the run; an answer without a compaction is rejected with its usage.
func TestCheckpointFailureFallsBack(t *testing.T) {
	for _, testCase := range []struct {
		provider *checkpointProvider
		reason   string
		rejected int
	}{
		{&checkpointProvider{err: errors.New("provider HTTP 400")}, CheckpointFailed, 0},
		{&checkpointProvider{turn: Turn{Text: "a reply", Usage: Usage{Input: 1, Output: 1}}}, CheckpointInvalid, 1},
		{&checkpointProvider{turn: Turn{Checkpoint: json.RawMessage(strings.Repeat("x", MaxCheckpointBytes+1)), Usage: Usage{Input: 1, Output: 1}}}, CheckpointOversized, 1},
	} {
		compactor := &scriptedCompactor{after: 1000}
		store := &compactStore{}
		loop := compactLoop(compactor, store)
		summaries := &summaryProvider{}
		loop.SummaryProvider, loop.Checkpoints = summaries, testCase.provider
		state := &runState{run: Run{Tools: true}, late: newLate()}
		for range 2 {
			if err := loop.compact(context.Background(), state, nil, 90000, CompactThresholdCause); err != nil {
				t.Fatal(err)
			}
		}
		if testCase.provider.calls != 1 || summaries.calls != 2 || store.rejected != testCase.rejected || compactor.received[0].CheckpointReason != testCase.reason || compactor.received[0].Checkpoint != nil || compactor.received[1].CheckpointReason != testCase.reason {
			t.Fatal(testCase.reason, testCase.provider.calls, summaries.calls, store.rejected, compactor.received)
		}
	}
}

// TestInvalidReadableCheckpointFallsBack protects the retry after the provider's readable summary failed validation: the second attempt writes uio's own summary.
func TestInvalidReadableCheckpointFallsBack(t *testing.T) {
	compactor := &scriptedCompactor{invalid: 1, after: 1000}
	store := &compactStore{}
	loop := compactLoop(compactor, store)
	summaries := &summaryProvider{}
	checkpoints := &checkpointProvider{turn: Turn{Text: "summary", Checkpoint: json.RawMessage(`{"type":"compaction"}`), Usage: Usage{Input: 1, Output: 1}}}
	loop.SummaryProvider, loop.Checkpoints = summaries, checkpoints
	state := &runState{run: Run{Tools: true}, late: newLate()}
	if err := loop.compact(context.Background(), state, nil, 90000, CompactThresholdCause); err != nil {
		t.Fatal(err)
	}
	if checkpoints.calls != 1 || summaries.calls != 1 || store.rejected != 1 || compactor.turns[1].Checkpoint != nil {
		t.Fatal(checkpoints.calls, summaries.calls, store.rejected, compactor.turns)
	}
}

// rejectingSummaries rejects the replay of its first rejections requests, as OpenAI does with an encrypted compaction it cannot verify, and then writes a summary.
type rejectingSummaries struct {
	rejections int
	calls      int
}

// Next rejects or answers.
func (provider *rejectingSummaries) Next(context.Context, Request, func(string)) (Turn, error) {
	provider.calls++
	if provider.calls <= provider.rejections {
		return Turn{}, &ReasoningError{}
	}
	return Turn{Text: "summary", Usage: Usage{Input: 1, Output: 1}}, nil
}

// TestCompactionPastARejectedReplay protects the way past a refused encrypted compaction: a summary request whose history the provider rejects drops reasoning first and the checkpoint next, without using up the compaction's attempts, and the run writes uio's summary from then on.
func TestCompactionPastARejectedReplay(t *testing.T) {
	compactor := &scriptedCompactor{after: 1000}
	store := &compactStore{}
	loop := compactLoop(compactor, store)
	summaries := &rejectingSummaries{rejections: 2}
	loop.SummaryProvider = summaries
	state := &runState{run: Run{Tools: true}, late: newLate()}
	if err := loop.compact(context.Background(), state, nil, 90000, CompactManualCause); err != nil {
		t.Fatal(err)
	}
	if summaries.calls != 3 || len(store.resets) != 2 || store.resets[1] != RebuildRejectedCheckpoint || state.checkpointFailed != CheckpointRejected || state.compactions != 1 {
		t.Fatal(summaries.calls, store.resets, state.checkpointFailed, state.compactions)
	}
	// Once both are dropped, a rejection is a failed summary like any other.
	summaries.rejections, summaries.calls = 10, 0
	if err := loop.compact(context.Background(), state, nil, 90000, CompactManualCause); err == nil || len(store.resets) != 2 || summaries.calls != 2 {
		t.Fatal(err, store.resets, summaries.calls)
	}
}
