package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// transportTraceEnabled reports whether raw HTTP transport traces are opted into with UIO_TRACE_TRANSPORT=1 (or true) alongside -v.
func transportTraceEnabled() bool {
	value := strings.ToLower(strings.TrimSpace(os.Getenv("UIO_TRACE_TRANSPORT")))
	return value == "1" || value == "true"
}

// printTransportTraces writes the transport attempts that verbose output collected.
func printTransportTraces(presentation *output.Presentation, traces []transport.TraceAttempt) {
	if len(traces) > 0 {
		encoded, err := textutil.EncodeJSON(traces)
		if err == nil {
			_ = presentation.Line(output.Metadata, "uio: transport trace: "+string(encoded))
		}
	}
}

// answerObserver shows a prompt run's progress on its answer, which handles every event except a completed compaction, and passes compactions to the run's notices.
type answerObserver struct {
	*output.Answer
	notices *compactionNotices
	// checks is the run's check runner, or nil; its progress lines follow the answer they checked.
	checks *checkRunner
}

// Turn shows the turn, then the lines of the checks that ran after it.
func (observer answerObserver) Turn(text string, final bool) error {
	err := observer.Answer.Turn(text, final)
	observer.checks.report()
	return err
}

// Compacted reports the compaction through the run's notices.
func (observer answerObserver) Compacted(compaction core.Compaction) {
	observer.notices.Compacted(compaction)
}

// answerOptions decides how the answer is shown. A subagent's output is read by its parent run, so it never gets the interactive status line.
func answerOptions(dependencies Dependencies, settings config.Settings) output.AnswerOptions {
	return output.AnswerOptions{Level: settings.Output.Verbosity, Interactive: dependencies.Parent == nil && !dependencies.JSON, TTY: dependencies.Parent == nil && dependencies.Presentation.Terminal(), JSON: dependencies.JSON, Quiet: settings.Quiet(), Secrets: keyVariables(settings)}
}

// subagentCommandLookup returns a callback that queries the store for commands currently running inside child subagents of rootRunID so the parent's status line can display them on redraw ticks.
func subagentCommandLookup(dependencies Dependencies, rootRunID string) func() []output.SubagentCommand {
	if dependencies.Parent != nil || dependencies.Store == nil {
		return nil
	}
	conversationStore := dependencies.Store
	return func() []output.SubagentCommand {
		queryCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		running, lookupErr := conversationStore.RunningSubagentCommands(queryCtx, rootRunID)
		if lookupErr != nil || len(running) == 0 {
			return nil
		}
		commands := make([]output.SubagentCommand, 0, len(running))
		for _, item := range running {
			commands = append(commands, output.SubagentCommand{
				Name:         item.Name,
				ParentCallID: item.ParentCallID,
				CallName:     item.CallName,
				Command:      item.Command,
			})
		}
		return commands
	}
}

// readyNotice reports, with -v, how long local preparation took before the first request.
func readyNotice(presentation *output.Presentation, started time.Time, settings config.Settings) func() {
	ready := false
	return func() {
		if !ready && settings.Verbose() {
			_ = presentation.Line(output.Metadata, fmt.Sprintf("uio: local preparation: %.3fms (request ready)", float64(time.Since(started).Microseconds())/1000))
		}
		ready = true
	}
}

// connectionNotice reports, with -v, how long each connection to the provider took to set up.
func connectionNotice(presentation *output.Presentation, settings config.Settings) func(time.Duration) {
	return func(elapsed time.Duration) {
		if settings.Verbose() {
			_ = presentation.Line(output.Metadata, fmt.Sprintf("uio: connection setup: %.3fms", float64(elapsed.Microseconds())/1000))
		}
	}
}

// contextLimit explains a full context window. A person is offered a fork boundary whose history fits the same model, when one exists; an agent cannot fork or clear, so it is told to hand the work to a new subagent instead.
func contextLimit(conversationStore *store.Store, run core.Run, plan models.RunPlan, limit *core.LimitError, agent bool) error {
	if agent {
		return &core.LimitError{Kind: core.LimitContext, Message: limit.Message + "; " + AgentContextFull}
	}
	suggestContext, cancel := context.WithTimeout(context.Background(), time.Second)
	boundary, suggestErr := suggestFork(suggestContext, conversationStore, run.Conversation, plan.Capability.Context, plan.MaxOutput)
	cancel()
	message := limit.Message + "; " + HumanClear
	if suggestErr == nil && boundary != "" {
		message += fmt.Sprintf(" or continue a smaller history with: uio continue %s && uio fork shorter --at %s", run.Conversation, boundary)
	}
	return &core.LimitError{Kind: core.LimitContext, Message: message}
}

// runResult is how an admitted run ended, which its summary and JSON envelope report.
type runResult struct {
	// ending is how the loop ended the run, as stored; err is the error to show, which can carry more advice than the stored message.
	ending      core.Ending
	err         error
	started     time.Time
	response    string
	steps       int
	compactions []core.Compaction
	// value is the answer of a run with a schema, as compact JSON, or nil when the run has no schema or its answer did not match.
	value []byte
	// limitCheck is the result of the checks that ran after a limit stopped the run, or nil.
	limitCheck *core.CheckReport
	// hooks are the hooks that ran during and after the run; nil for a run that has none, such as a compaction.
	hooks []core.CheckResult
}

// endingLabel is how the run summary names the ending: the status, with the cause when there is one, because "stopped" alone does not say which limit was reached.
func endingLabel(ending core.Ending) string {
	if ending.Cause == "" {
		return string(ending.Status)
	}
	return string(ending.Status) + " (" + string(ending.Cause) + ")"
}

// runEnvelope is the --json result of a prompt or compact run. Status is a fixed list; cause is a dotted code that can grow, and cause and message are null when the run completed. Effort is null when the provider's default applies.
type runEnvelope struct {
	Conversation string            `json:"conversation_id"`
	Run          string            `json:"run_id"`
	Status       core.RunStatus    `json:"status"`
	Cause        *core.Cause       `json:"cause"`
	Message      *string           `json:"message"`
	Model        string            `json:"model"`
	Effort       *string           `json:"effort"`
	Response     string            `json:"response"`
	Steps        int               `json:"steps"`
	Usage        core.UsageReport  `json:"usage"`
	DurationMS   int64             `json:"duration_ms"`
	Compactions  []compactionView  `json:"compactions"`
	LimitCheck   *core.CheckReport `json:"limit_check"`
	// Hooks are the hooks that ran, with their last outcome; an empty list when none ran.
	Hooks []core.CheckResult `json:"hooks"`
	// Output is the validated answer of a run with a schema, or null without a schema or without a matching answer.
	Output json.RawMessage `json:"output"`
	// RetryOf is the run whose prompt uio retry sent again, or null for a new prompt.
	RetryOf *string `json:"retry_of"`
}

// reportRun prints the run summary and, with --json, the result envelope.
func reportRun(dependencies Dependencies, currentTurn turn, run core.Run, result runResult) error {
	conversationStore, catalog := dependencies.Store, currentTurn.catalog
	usage, err := conversationStore.Usage(context.Background(), run.Conversation, run.ID)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	cost, err := conversationStore.Cost(context.Background(), run.Conversation, run.ID)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	status := result.ending.Status
	if catalog.Output.Verbosity != "quiet" {
		completed, err := conversationStore.CompletedTurns(context.Background(), run.Conversation, run.ID)
		if err != nil {
			return exitcode.With(core.ExitFailure, err)
		}
		last, err := conversationStore.LastRequestSize(context.Background(), run.Conversation, run.ID)
		if err != nil {
			return exitcode.With(core.ExitFailure, err)
		}
		plan := currentTurn.prepared.plan
		footer := output.Footer{Model: plan.Model, Effort: catalog.Effort, Usage: usage, Cost: cost, Window: plan.Capability.Context, Last: last, Compactions: len(result.compactions),
			Subscription: plan.Subscription}
		if footer.Subscription {
			footer.Plan = "ChatGPT plan"
			// Only the verbose list shows the cost, so other runs do not read and price every request for it.
			if catalog.Verbose() {
				footer.Equivalent = apiEquivalent(conversationStore, catalog, run, plan.Model)
			}
		}
		// The usage line is progress on stderr; a failed write must not lose the result that follows on stdout.
		_ = dependencies.Presentation.Summary(catalog.Output.Verbosity, completed, time.Since(result.started), time.Now(), footer, endingLabel(result.ending))
	}
	warnLongContext(dependencies, run, currentTurn.prepared.plan)
	requests, err := conversationStore.Ledger(context.Background(), run.Conversation, run.ID)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	envelope := runEnvelope{
		Conversation: run.Conversation,
		Run:          run.ID,
		Status:       status,
		Model:        currentTurn.catalog.Model,
		Response:     result.response,
		Steps:        result.steps,
		Usage:        store.Report(requests, catalog.Subscription),
		DurationMS:   time.Since(result.started).Milliseconds(),
		Compactions:  compactionsJSON(result.compactions),
		LimitCheck:   result.limitCheck,
		Hooks:        result.hooks,
		Output:       json.RawMessage("null"),
	}
	if effort := currentTurn.catalog.Effort; effort != "" {
		envelope.Effort = &effort
	}
	if source := currentTurn.message.RetryOf; source != "" {
		envelope.RetryOf = &source
	}
	if result.ending.Cause != "" {
		envelope.Cause = &result.ending.Cause
	}
	if envelope.Hooks == nil {
		envelope.Hooks = []core.CheckResult{}
	}
	if result.err != nil {
		message := result.err.Error()
		envelope.Message = &message
	}
	if currentTurn.schema != nil {
		// A script reads the parsed value without decoding response a second time; null means the answer did not match.
		if result.value != nil {
			envelope.Output = json.RawMessage(result.value)
		}
	}
	returnedError := result.err
	if returnedError != nil && catalog.Verbose() {
		var providerError *core.ProviderError
		if errors.As(returnedError, &providerError) && providerError.ProviderMessage != "" && !strings.Contains(returnedError.Error(), providerError.ProviderMessage) {
			returnedError = fmt.Errorf("%w: %s", returnedError, textutil.Redact(providerError.ProviderMessage))
		}
		if requestID := failedRequestID(conversationStore, run.ID, returnedError); requestID != "" && !strings.Contains(returnedError.Error(), requestID) {
			returnedError = fmt.Errorf("%w (provider request %s)", returnedError, textutil.Redact(requestID))
		}
	}
	if dependencies.Stream != nil {
		// The exit code is the run's own, chosen before the terminal record. When the record could not be written, stderr says so and how to read the stored outcome, and names the outcome as stored: a reader that went away after the run completed does not make it canceled.
		if err := finishStream(dependencies.Stream, result.ending.Code, envelope); err != nil {
			_ = dependencies.Presentation.Line(output.Warning, fmt.Sprintf("uio: --json-stream could not write its last record (%s); the run is %s, and uio last --run %s shows its answer", err.Error(), status, run.ID))
		}
		return exitcode.With(result.ending.Code, returnedError)
	}
	// The text form is the answer the run already printed.
	if err := dependencies.reporter().Write(envelope, func() error { return nil }); err != nil {
		return err
	}
	return exitcode.With(result.ending.Code, returnedError)
}

// failedRequestID returns the provider request ID of the failed run, preferring the ID on the provider error itself and falling back to the latest stored attempt ID of the run.
func failedRequestID(conversationStore *store.Store, runID string, err error) string {
	var providerError *core.ProviderError
	if errors.As(err, &providerError) && providerError.RequestID != "" {
		return providerError.RequestID
	}
	timings, readErr := conversationStore.Timings(context.Background(), []string{runID})
	if readErr != nil {
		return ""
	}
	ids := timings.ProviderRequestIDs[runID]
	if len(ids) == 0 {
		return ""
	}
	return ids[len(ids)-1]
}

// warnLongContext says when a request of the run had more input than the model's long-context threshold, above which the provider bills every token at a higher price. A raised limits.max_context_tokens, or a model whose threshold is below the default, lets a history grow past it, so without the warning a user would only see the higher bill.
func warnLongContext(dependencies Dependencies, run core.Run, plan models.RunPlan) {
	threshold := plan.Capability.LongContextThreshold
	if threshold <= 0 {
		return
	}
	usages, err := dependencies.Store.RequestUsages(context.Background(), run.Conversation, run.ID)
	if err != nil {
		return
	}
	for _, usage := range usages {
		if usage.Input > threshold {
			_ = dependencies.Presentation.Line(output.Warning, fmt.Sprintf("uio: a request of this run had more than %d input tokens, which %s bills at its long-context price; set limits.max_context_tokens to %d to compact before that", threshold, plan.Model, threshold))
			return
		}
	}
}

// equivalentPrice returns the function that prices one request of a subscription model at the public API prices of the same model, or nil for a model that is billed per token or has no API record with prices.
func equivalentPrice(catalog models.Catalog, plan models.RunPlan) func(core.Usage) *float64 {
	if config.ProfileKind(plan.Provider, catalog.Providers[plan.Provider]) != "subscription" {
		return nil
	}
	record, ok, err := catalog.APIEquivalent(plan.Model)
	if err != nil || !ok {
		return nil
	}
	return func(usage core.Usage) *float64 { return models.Estimate(record, usage) }
}

// apiEquivalent prices a subscription run's requests at the public API prices of the same model, with the same per-request estimate that priced profiles store. The result is only shown in the footer: the subscription is not billed per token, so stored costs, budgets and the JSON envelope keep reporting the cost as unknown. Any failure, including a request whose estimate is unknown, yields nil so the footer leaves the segment out rather than failing a run that already finished.
func apiEquivalent(conversationStore *store.Store, catalog models.Catalog, run core.Run, model string) *float64 {
	record, ok, err := catalog.APIEquivalent(model)
	if err != nil || !ok {
		return nil
	}
	usages, err := conversationStore.RequestUsages(context.Background(), run.Conversation, run.ID)
	if err != nil {
		return nil
	}
	total := 0.0
	for _, usage := range usages {
		cost := models.Estimate(record, usage)
		if cost == nil {
			return nil
		}
		total += *cost
	}
	return &total
}

// suggestFork picks a fork boundary that removes context and fits the same model with room for the next short prompt. It estimates tokens as three tenths of the replay bytes, rounded up, and adds the reserve for the next step and fixed headroom for that prompt.
func suggestFork(ctx context.Context, conversationStore *store.Store, id string, window int64, outputCeiling int) (string, error) {
	return conversationStore.ForkBoundary(ctx, id, func(current, size int64) bool {
		return size < current && (size*3+9)/10+core.StepReserve(window, int64(outputCeiling), true)+4096+256 < window
	})
}
