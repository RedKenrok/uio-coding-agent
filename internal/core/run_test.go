package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// budgetStore is a repository double for loop tests: every write succeeds, and finished records that the run was finalized.
type budgetStore struct {
	Repository
	finished bool
}

// Projection returns one segment of 100 bytes, which makes every request cost 30 estimated tokens.
func (store *budgetStore) Projection(context.Context, Run) ([]Segment, error) {
	return []Segment{{JSON: json.RawMessage(strings.Repeat("x", 100))}}, nil
}

// Assistant stores nothing and returns the turn unchanged.
func (store *budgetStore) Assistant(_ context.Context, _ Run, turn Turn) (Turn, error) {
	return turn, nil
}

// ToolResult accepts the result of a refused call.
func (store *budgetStore) ToolResult(context.Context, Run, Call, Result) error { return nil }

// FinishCommands accepts the results of finished commands.
func (store *budgetStore) FinishCommands(context.Context, Run, []Finished, *Delivery) error {
	return nil
}

// Processes reports that no process needs cleanup.
func (store *budgetStore) Processes(context.Context, Run) ([]Process, error) { return nil, nil }

// Finish records that the run was finalized, which every test of the loop expects to happen.
func (store *budgetStore) Finish(context.Context, Run, Outcome) error {
	store.finished = true
	return nil
}

// BeginRequestAttempt accepts the first attempt of a request.
func (store *budgetStore) BeginRequestAttempt(context.Context, Run, int) (int64, int64, error) {
	return 1, 1, nil
}

// BeginAttempt accepts a retry of a request.
func (store *budgetStore) BeginAttempt(context.Context, Run, int) (int64, error) { return 1, nil }

// EndAttempt accepts the end of an attempt.
func (store *budgetStore) EndAttempt(context.Context, Run, int64, AttemptResult) error {
	return nil
}

// TakeCompaction reports that no command asked for a compaction.
func (store *budgetStore) TakeCompaction(context.Context, Run) (CompactionRequest, bool, error) {
	return CompactionRequest{}, false, nil
}

// FailRequest accepts a request that produced no turn.
func (store *budgetStore) FailRequest(context.Context, Run) error { return nil }

// Children reports that the run has no child runs.
func (store *budgetStore) Children(context.Context, Run) ([]Run, error) { return nil, nil }

// cacheMissProvider answers every request with 50 uncached input tokens and one tool call, as if the provider never hit its cache.
type cacheMissProvider struct{ requests int }

// Next counts the request and answers with a tool call.
func (provider *cacheMissProvider) Next(context.Context, Request, func(string)) (Turn, error) {
	provider.requests++
	return Turn{Usage: Usage{Input: 50}, Calls: []Call{{ID: "tool"}}}, nil
}

// budgetTool is a tool double whose commands exit successfully at once.
type budgetTool struct{ Tool }

// Commands lists one command.
func (budgetTool) Commands(Call) ([]string, error) { return []string{"true"}, nil }

// Read returns the same single command as Commands.
func (budgetTool) Read(Call) []string { return []string{"true"} }

// InOrder lets every command start at once.
func (budgetTool) InOrder(Command) bool { return false }

// Edits lets every command start at once.
func (budgetTool) Edits(Command) bool { return false }

// Launch completes without starting a process.
func (budgetTool) Launch(context.Context, Run, Command, func(Process) error, func(string) error) (Result, error) {
	return Result{Status: "completed"}, nil
}

// TestTokenBudgetAllowsForPrefixCacheMiss protects the token limit against a provider that bills the whole prefix again: after one uncached request the run must stop instead of sending a second one that could exceed the limit.
func TestTokenBudgetAllowsForPrefixCacheMiss(t *testing.T) {
	store := &budgetStore{}
	provider := &cacheMissProvider{}
	loop := Loop{Store: store, Provider: provider, Tool: budgetTool{}, Density: O200kTokens, Limits: LoopLimits{TokenLimit: 60, MaxOutput: 20}, Pause: func(context.Context, string) error { return nil }}
	code, err := runCode(withSteps(loop, 3), context.Background(), Run{Tools: true})
	if code != ExitLimit || err == nil || provider.requests != 1 || !store.finished {
		t.Fatalf("budget allowed a second uncached request or failed to finalize: code=%d err=%v requests=%d finished=%v", code, err, provider.requests, store.finished)
	}
}

// patientProvider calls a tool in each of its first requests and answers in the one after them.
type patientProvider struct{ requests, calls int }

// Next counts the request and answers with a tool call until the calls are used up.
func (provider *patientProvider) Next(context.Context, Request, func(string)) (Turn, error) {
	provider.requests++
	if provider.requests > provider.calls {
		return Turn{Text: "done"}, nil
	}
	return Turn{Calls: []Call{{ID: "tool"}}}, nil
}

// TestZeroStepsMeansNoLimit protects the default of a prompt: without a step limit, a run goes on until the model answers.
func TestZeroStepsMeansNoLimit(t *testing.T) {
	provider := &patientProvider{calls: 200}
	loop := Loop{Store: &budgetStore{}, Provider: provider, Tool: budgetTool{}, Pause: func(context.Context, string) error { return nil }}
	if code, err := runCode(withSteps(loop, 0), context.Background(), Run{Tools: true}); code != ExitSuccess || err != nil || provider.requests != 201 {
		t.Fatal(code, err, provider.requests)
	}
}

// cachedProvider answers every request with a fully cached input, so each request only bills its output.
type cachedProvider struct{ requests int }

// Next counts the request and answers with a cached input and one tool call.
func (provider *cachedProvider) Next(context.Context, Request, func(string)) (Turn, error) {
	provider.requests++
	cached := int64(50)
	return Turn{Usage: Usage{Input: 50, Output: 1, Cached: &cached}, Calls: []Call{{ID: "tool"}}}, nil
}

// TestTokenBudgetReservesOnlyNewInput protects against reserving the cached prefix again for every request, which would stop a run that stays far below its limit.
func TestTokenBudgetReservesOnlyNewInput(t *testing.T) {
	store := &budgetStore{}
	provider := &cachedProvider{}
	loop := Loop{Store: store, Provider: provider, Tool: budgetTool{}, Density: O200kTokens, Limits: LoopLimits{TokenLimit: 60, MaxOutput: 20}, Pause: func(context.Context, string) error { return nil }}
	code, err := runCode(withSteps(loop, 10), context.Background(), Run{Tools: true})
	if code != ExitLimit || err == nil || provider.requests != 10 || !store.finished {
		t.Fatal("cached prefix was repeatedly reserved", code, err, provider.requests, store.finished)
	}
}

// reasoningStore counts projection resets with their causes and partial replies on top of budgetStore.
type reasoningStore struct {
	budgetStore
	resets   int
	causes   []string
	partials int
	// noCheckpoint makes a checkpoint reset report that the history replays none.
	noCheckpoint bool
}

// ResetProjection counts the reset and moves the run to a new epoch.
func (store *reasoningStore) ResetProjection(_ context.Context, run Run, cause string) (Run, error) {
	if store.noCheckpoint && cause == RebuildRejectedCheckpoint {
		return run, ErrNoCheckpoint
	}
	store.resets++
	store.causes = append(store.causes, cause)
	run.Epoch++
	run.CacheKey = fmt.Sprintf("key-%d", run.Epoch)
	return run, nil
}

// Partial counts the partial replies that were kept for the next request.
func (store *reasoningStore) Partial(context.Context, Run, string) error {
	store.partials++
	return nil
}

// reasoningProvider rejects replayed reasoning on its first request, or on every request when always is set, and can stream visible text before it fails.
type reasoningProvider struct {
	requests int
	visible  bool
	always   bool
	cacheKey string
}

// Next records the request's cache key, then fails with a reasoning rejection as configured, and otherwise answers.
func (provider *reasoningProvider) Next(_ context.Context, request Request, delta func(string)) (Turn, error) {
	provider.requests++
	provider.cacheKey = request.CacheKey
	if provider.visible {
		delta("partial")
	}
	if provider.requests == 1 || provider.always {
		return Turn{}, &ReasoningError{}
	}
	return Turn{Text: "done"}, nil
}

// TestReasoningRetryRequiresNoVisibleOutputAndIsBounded protects the retry of a rejected replay: it happens only when no text was shown yet, the provider moves to the new epoch, and a second rejection drops the compaction checkpoint too, because OpenAI reports a rejected encrypted compaction like rejected reasoning. Nothing is left to drop after that, or after the first rejection when the history replays no checkpoint, so the next rejection ends the run.
func TestReasoningRetryRequiresNoVisibleOutputAndIsBounded(t *testing.T) {
	for _, testCase := range []struct {
		visible      bool
		always       bool
		noCheckpoint bool
		requests     int
		resets       int
		partials     int
		code         int
	}{{false, false, false, 2, 1, 0, 0}, {false, true, false, 3, 2, 0, 1}, {false, true, true, 2, 1, 0, 1}, {true, false, false, 1, 0, 1, 1}} {
		store := &reasoningStore{noCheckpoint: testCase.noCheckpoint}
		provider := &reasoningProvider{visible: testCase.visible, always: testCase.always}
		loop := Loop{Store: store, Provider: provider, Pause: func(context.Context, string) error { return nil }}
		code, _ := runCode(withSteps(loop, 1), context.Background(), Run{Epoch: 1})
		if code != testCase.code || provider.requests != testCase.requests || store.resets != testCase.resets || store.partials != testCase.partials || !store.finished {
			t.Fatal(testCase, code, provider.requests, store.resets, store.partials)
		}
		if store.resets > 0 && provider.cacheKey != fmt.Sprintf("key-%d", 1+store.resets) {
			t.Fatal("the request after a reset did not carry the new epoch's cache key", provider.cacheKey)
		}
		if store.resets == 2 && (store.causes[0] != RebuildRejectedReasoning || store.causes[1] != RebuildRejectedCheckpoint) {
			t.Fatal(store.causes)
		}
	}
}

// unknownUsageProvider fails its first request after an attempt whose usage is unknown, then answers, so a test can see whether the run sends a second request. status is how that attempt ends: "failed" for a refused attempt, or "awaiting_usage" for one that got its response headers before the stream broke.
type unknownUsageProvider struct {
	status   string
	requests int
}

// Next records one attempt with unknown usage on the first call and answers after.
func (provider *unknownUsageProvider) Next(ctx context.Context, request Request, _ func(string)) (Turn, error) {
	provider.requests++
	if provider.requests > 1 {
		return Turn{Text: "done"}, nil
	}
	id, err := request.Attempts.Started(ctx, 1)
	if err != nil {
		return Turn{}, err
	}
	if err = request.Attempts.Ended(ctx, id, AttemptResult{Status: provider.status, Usage: ReportedUsage(nil, nil)}); err != nil {
		return Turn{}, err
	}
	return Turn{}, &ReasoningError{}
}

// TestTokenLimitStopsAfterUnknownUsage checks that a run with a token limit sends nothing after a request billed an unknown amount, because what it has left is unknown. A stream that breaks after the headers counts too: the provider may have billed the whole request.
func TestTokenLimitStopsAfterUnknownUsage(t *testing.T) {
	for _, status := range []string{"failed", "awaiting_usage"} {
		for _, limit := range []int64{0, 1000} {
			store := &reasoningStore{}
			provider := &unknownUsageProvider{status: status}
			loop := Loop{Store: store, Provider: provider, Limits: LoopLimits{TokenLimit: limit, MaxOutput: 20}, Pause: func(context.Context, string) error { return nil }}
			code, _ := runCode(withSteps(loop, 1), context.Background(), Run{Epoch: 1})
			// Without a limit nothing depends on the count, so the reasoning retry still runs.
			if limit == 0 && (code != ExitSuccess || provider.requests != 2) || limit > 0 && (code != ExitLimit || provider.requests != 1) {
				t.Fatal(status, limit, code, provider.requests)
			}
		}
	}
}

// TestEndingMapping protects the one place that decides status, cause and exit code together, so the stored run, the JSON result and the exit code of every ending agree.
func TestEndingMapping(t *testing.T) {
	live := context.Background()
	canceled, cancel := context.WithCancel(live)
	cancel()
	expired, stop := context.WithDeadline(live, time.Unix(0, 0))
	defer stop()
	for _, testCase := range []struct {
		ctx  context.Context
		err  error
		want Ending
	}{
		{live, nil, Ending{Status: StatusCompleted, Code: ExitSuccess}},
		{canceled, errors.New("read failed"), Ending{Status: StatusCancelled, Cause: CauseInterrupted, Message: "interrupted", Code: ExitInterrupted}},
		{expired, nil, Ending{Status: StatusStopped, Cause: CauseLimitTime, Message: "run timeout reached", Code: ExitLimit}},
		{live, &LimitError{Kind: LimitSteps, Message: "step limit reached"}, Ending{Status: StatusStopped, Cause: CauseLimitSteps, Message: "step limit reached", Code: ExitLimit}},
		{live, &LimitError{Kind: LimitTokens, Message: "token limit reached"}, Ending{Status: StatusStopped, Cause: CauseLimitTokens, Message: "token limit reached", Code: ExitLimit}},
		{live, &LimitError{Kind: LimitContext, Message: "full"}, Ending{Status: StatusStopped, Cause: CauseLimitContext, Message: "full", Code: ExitLimit}},
		{live, &LimitError{Kind: LimitLoop, Message: "repeated"}, Ending{Status: StatusStopped, Cause: CauseLimitLoop, Message: "repeated", Code: ExitLimit}},
		{live, &CheckError{Failure: CheckFailure{Command: "make", Outcome: "failed with exit 2"}}, Ending{Status: StatusStopped, Cause: CauseCheckFailed, Message: `the check "make" still failed with exit 2 after the model's last attempt`, Code: ExitUnaccepted}},
		{live, &SchemaError{Cause: errors.New("bad")}, Ending{Status: StatusFailed, Cause: CauseSchemaMismatch, Message: "the final answer did not match the schema: bad", Code: ExitUnaccepted}},
		{live, ProviderFailure(429, "", errors.New("provider HTTP 429")), Ending{Status: StatusFailed, Cause: CauseProviderRateLimit, Message: "provider HTTP 429", Code: ExitProviderRetry}},
		{live, ProviderFailure(503, "", errors.New("provider HTTP 503")), Ending{Status: StatusFailed, Cause: CauseProviderUnavailable, Message: "provider HTTP 503", Code: ExitProviderRetry}},
		{live, ProviderFailure(401, "", errors.New("provider HTTP 401")), Ending{Status: StatusFailed, Cause: CauseProviderAuth, Message: "provider HTTP 401", Code: ExitProviderAccess}},
		{live, ProviderFailure(429, "insufficient_quota", errors.New("provider HTTP 429")), Ending{Status: StatusFailed, Cause: CauseProviderQuota, Message: "provider HTTP 429", Code: ExitProviderAccess}},
		{live, ProviderFailure(400, "invalid_request_error", errors.New("provider HTTP 400")), Ending{Status: StatusFailed, Cause: CauseProviderRejected, Message: "provider HTTP 400", Code: ExitFailure}},
		{live, errors.New("disk full"), Ending{Status: StatusFailed, Cause: CauseLocalFailure, Message: "disk full", Code: ExitFailure}},
	} {
		if got := Ended(testCase.ctx, testCase.err); got != testCase.want {
			t.Errorf("%v: got %+v, want %+v", testCase.err, got, testCase.want)
		}
	}
}
