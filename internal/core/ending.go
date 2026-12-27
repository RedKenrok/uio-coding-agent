package core

import (
	"context"
	"errors"
	"sync/atomic"
)

// Exit codes are shared by the CLI and the loop so shell behavior stays consistent. Each code has one meaning, so a script can act on the code alone; the status and cause in the JSON result say more.
const (
	ExitSuccess = 0
	// ExitFailure is a local failure, such as the database, files or the editor, or a request the provider refused as invalid.
	ExitFailure = 1
	// ExitUsage is a usage error, including an empty prompt.
	ExitUsage = 2
	ExitBusy  = 3
	// ExitLimit is a run stopped by a step, token, time, context, output or parent limit, or because the model repeated itself.
	ExitLimit = 4
	// ExitRefused is a request that agent policy refuses, including a settings write by an agent.
	ExitRefused = 5
	// ExitUntrusted is a project folder that must be trusted first.
	ExitUntrusted = 6
	// ExitUnaccepted is a run that ended with an unaccepted result: an answer that did not match --schema (cause schema.mismatch) or a project check or hook that still failed (cause check.failed or hook.failed).
	ExitUnaccepted = 7
	// ExitProviderRetry is a provider failure that a later retry can fix: a rate limit, an unavailable service or a network failure.
	ExitProviderRetry = 9
	// ExitProviderAccess is a provider that refused access: missing or rejected credentials, or an exhausted quota.
	ExitProviderAccess = 10
	// ExitConflict is a file conflict: undo or redo kept files that changed later, or a later run changed the same files.
	ExitConflict    = 11
	ExitInterrupted = 130
)

// RunStatus is the durable terminal state of a run. It is a fixed list that never grows; Cause carries the detail.
type RunStatus string

const (
	StatusCompleted RunStatus = "completed"
	// StatusStopped is a run that a limit or a failed project check ended before the model finished.
	StatusStopped   RunStatus = "stopped"
	StatusFailed    RunStatus = "failed"
	StatusCancelled RunStatus = "cancelled"
)

// Cause is a dotted code that says why a run ended. Unlike the status, the list can grow, so readers must accept causes they do not know.
type Cause string

const (
	CauseLimitSteps   Cause = "limit.steps"
	CauseLimitTokens  Cause = "limit.tokens"
	CauseLimitTime    Cause = "limit.time"
	CauseLimitContext Cause = "limit.context"
	CauseLimitOutput  Cause = "limit.output"
	// CauseLimitLoop is a response that repeated itself, after the retries the run allows.
	CauseLimitLoop   Cause = "limit.loop"
	CauseLimitParent Cause = "limit.parent"
	CauseCheckFailed Cause = "check.failed"
	// CauseHookFailed is an after_edit hook that kept failing; it ends the run like a failed check.
	CauseHookFailed Cause = "hook.failed"
	// CauseSchemaMismatch is a final answer that did not match the run's schema after one correction.
	CauseSchemaMismatch Cause = "schema.mismatch"
	// CauseProviderAuth is a missing, expired or rejected credential, or an account the provider does not allow.
	CauseProviderAuth Cause = "provider.auth"
	// CauseProviderQuota is an exhausted quota or plan usage limit, which no retry fixes until it resets.
	CauseProviderQuota       Cause = "provider.quota"
	CauseProviderRateLimit   Cause = "provider.rate_limit"
	CauseProviderUnavailable Cause = "provider.unavailable"
	// CauseProviderRejected is a request the provider refused for another reason, such as an invalid request.
	CauseProviderRejected Cause = "provider.rejected"
	CauseLocalFailure     Cause = "local.failure"
	// CauseInterrupted is a run that the user interrupted, or that a later invocation finished after its process stopped.
	CauseInterrupted Cause = "interrupted"
	// CauseParentFinished is a subagent run finished by its parent, which ended first.
	CauseParentFinished Cause = "parent.finished"
)

// Ending is how a run ended: its status, cause and the exit code that follow from them, and a message for people.
type Ending struct {
	Status  RunStatus
	Cause   Cause
	Message string
	Code    int
}

// limitCauses gives the cause of each limit kind.
var limitCauses = map[LimitKind]Cause{LimitSteps: CauseLimitSteps, LimitTokens: CauseLimitTokens, LimitTime: CauseLimitTime, LimitContext: CauseLimitContext, LimitOutput: CauseLimitOutput, LimitLoop: CauseLimitLoop, LimitParent: CauseLimitParent}

// interruptExit is the exit code of an interrupted run: 128 plus the number of the signal, as shells report it, so 130 for Ctrl+C, 143 for SIGTERM and 129 for SIGHUP. The process records the signal when it arrives, before it cancels the run.
var interruptExit atomic.Int32

// Interrupted records the exit code of the signal that interrupts this process.
func Interrupted(code int) { interruptExit.Store(int32(code)) }

// InterruptExit returns the exit code of an interruption: the recorded signal's, or ExitInterrupted when none was recorded.
func InterruptExit() int {
	if code := interruptExit.Load(); code != 0 {
		return int(code)
	}
	return ExitInterrupted
}

// Ended decides the status, cause and exit code of a run from the error that ended it, in one place, so the stored run, the JSON result and the exit code always agree. An expired run deadline and an interruption override the error, because the error is then only a symptom of the canceled context.
func Ended(ctx context.Context, err error) Ending {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return Ending{Status: StatusStopped, Cause: CauseLimitTime, Message: "run timeout reached", Code: ExitLimit}
	}
	if ctx.Err() != nil {
		return Ending{Status: StatusCancelled, Cause: CauseInterrupted, Message: "interrupted", Code: InterruptExit()}
	}
	if err == nil {
		return Ending{Status: StatusCompleted, Code: ExitSuccess}
	}
	var limit *LimitError
	var check *CheckError
	var schema *SchemaError
	var provider *ProviderError
	switch {
	case errors.As(err, &limit):
		cause, ok := limitCauses[limit.Kind]
		if !ok {
			cause = Cause("limit." + string(limit.Kind))
		}
		return Ending{Status: StatusStopped, Cause: cause, Message: limit.Message, Code: ExitLimit}
	case errors.As(err, &check):
		cause := CauseCheckFailed
		if check.Failure.Hook != "" {
			cause = CauseHookFailed
		}
		return Ending{Status: StatusStopped, Cause: cause, Message: err.Error(), Code: ExitUnaccepted}
	case errors.As(err, &schema):
		return Ending{Status: StatusFailed, Cause: CauseSchemaMismatch, Message: err.Error(), Code: ExitUnaccepted}
	case errors.As(err, &provider):
		return Ending{Status: StatusFailed, Cause: provider.Cause, Message: err.Error(), Code: provider.ExitCode()}
	}
	return Ending{Status: StatusFailed, Cause: CauseLocalFailure, Message: err.Error(), Code: ExitFailure}
}

// ProviderError is a failure the provider reported, or a failure to reach it. HTTPStatus is 0 when no response arrived, Type is the provider's own error type or code when it sent one, RequestID is the provider's response request identifier when one was returned, and ProviderMessage is the redacted error message from the provider when one was returned.
type ProviderError struct {
	Cause           Cause
	HTTPStatus      int
	Type            string
	RequestID       string
	ProviderMessage string
	Err             error
}

// SetRequestID attaches the provider's request identifier when the error does not already carry one, and forwards it to any wrapped error that also records one.
func (providerError *ProviderError) SetRequestID(id string) {
	if providerError.RequestID == "" {
		providerError.RequestID = id
	}
	var wrapped interface{ SetRequestID(string) }
	if errors.As(providerError.Err, &wrapped) {
		wrapped.SetRequestID(id)
	}
}

// Error is the message of the wrapped error, which already names the status and type where they are safe to show.
func (providerError *ProviderError) Error() string { return providerError.Err.Error() }

// Unwrap exposes the wrapped error, so callers can still match a provider's own sentinel errors.
func (providerError *ProviderError) Unwrap() error { return providerError.Err }

// Retryable reports whether the same request can succeed later without any change.
func (providerError *ProviderError) Retryable() bool {
	return providerError.Cause == CauseProviderRateLimit || providerError.Cause == CauseProviderUnavailable
}

// ExitCode separates failures a retry can fix from refused access, and both from a request the provider refused as invalid, which needs a change in uio or its settings.
func (providerError *ProviderError) ExitCode() int {
	switch {
	case providerError.Retryable():
		return ExitProviderRetry
	case providerError.Cause == CauseProviderAuth || providerError.Cause == CauseProviderQuota:
		return ExitProviderAccess
	}
	return ExitFailure
}

// ProviderFailure classifies a provider's HTTP error by its status and error code.
func ProviderFailure(status int, code string, err error) *ProviderError {
	cause := CauseProviderRejected
	switch {
	case status == 401 || status == 403:
		cause = CauseProviderAuth
	case status == 402 || code == "insufficient_quota":
		cause = CauseProviderQuota
	case status == 429:
		cause = CauseProviderRateLimit
	case status >= 500:
		cause = CauseProviderUnavailable
	}
	return &ProviderError{Cause: cause, HTTPStatus: status, Type: code, Err: err}
}
