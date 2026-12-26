package openaiauth

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// UsageURL is the ChatGPT settings page where a user sees how much of their plan apps have used and sets each app's limit. OpenAI asks apps to send users there when a plan limit stops a request.
const UsageURL = "https://chatgpt.com/settings/usage"

// ErrPlanUsageLimit reports that the ChatGPT plan, or the limit the user set for uio in ChatGPT settings, has no usage left. The caller adds the remedy, because a person can open the usage page but an agent can only tell the user.
var ErrPlanUsageLimit = errors.New("ChatGPT plan usage limit reached")

// ErrPlanNotEligible reports that the signed-in ChatGPT account may not use its plan in other apps, which no retry or new sign-in changes.
var ErrPlanNotEligible = errors.New("this ChatGPT account cannot use its plan in other apps")

// ErrPlanNotGranted reports a sign-in whose user declined ChatGPT plan usage on OpenAI's consent page. uio can only run models with plan usage, so it keeps no such sign-in.
var ErrPlanNotGranted = errors.New("ChatGPT plan usage was not allowed at sign-in")

// PlanError is a ChatGPT plan usage failure with the identifiers OpenAI support asks for: the HTTP status, the error code and the request ID. Cause is one of the sentinel errors above or ErrNotSignedIn, so the caller can add its remedy with errors.Is.
type PlanError struct {
	Cause     error
	Status    int
	Code      string
	RequestID string
	// Detail is the provider's own explanation, kept only for codes whose message names what the request did wrong.
	Detail string
}

// Error is the cause, the provider detail when there is one, and the identifiers in parentheses.
func (planError *PlanError) Error() string {
	var identifiers []string
	if planError.Status != 0 {
		identifiers = append(identifiers, fmt.Sprintf("HTTP %d", planError.Status))
	}
	identifiers = append(identifiers, planError.Code)
	if planError.RequestID != "" {
		identifiers = append(identifiers, "request "+planError.RequestID)
	}
	message := planError.Cause.Error()
	if planError.Detail != "" {
		message += ": " + planError.Detail
	}
	return message + " (" + strings.Join(identifiers, ", ") + ")"
}

// Unwrap exposes the cause, so the remedy table can match it.
func (planError *PlanError) Unwrap() error { return planError.Cause }

// SetRequestID adds the request ID of a failure that arrived inside an event stream, where the error event itself holds none.
func (planError *PlanError) SetRequestID(id string) {
	if planError.RequestID == "" && requestIDPattern.MatchString(id) {
		planError.RequestID = id
	}
}

// errUnsupportedRequest is the cause for a request that plan usage does not accept. The provider's detail says which input it refused.
var errUnsupportedRequest = errors.New("ChatGPT plan usage does not support this request")

// errSignInInvalid is the text for a sign-in that OpenAI no longer accepts. It wraps ErrNotSignedIn, because the remedy is the same: sign in again.
var errSignInInvalid = fmt.Errorf("ChatGPT sign-in is no longer valid: %w", ErrNotSignedIn)

// requestIDPattern accepts the short request identifiers OpenAI returns. Anything else is left out of messages, because only an identifier is safe to repeat.
var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// PlanFailure maps an error code of ChatGPT plan usage to the error a run stops with, or returns nil for codes that are not plan usage errors or that a later retry can fix, such as a temporarily unavailable plan. OpenAI's errors and recovery guide names the action for each code: a usage limit must pause requests and point to the usage page instead of retrying, and an ineligible account must not be retried or sent through sign-in again. Status is zero for a failure that arrived inside an event stream. The message is redacted, also of the given secrets, because the provider can repeat a credential in it.
func PlanFailure(status int, code, requestID, message string, secrets ...string) error {
	planError := &PlanError{Status: status, Code: code}
	if requestIDPattern.MatchString(requestID) {
		planError.RequestID = requestID
	}
	cause := core.CauseProviderAuth
	switch code {
	case "subscription_sharing_usage_limit_exceeded":
		planError.Cause, cause = ErrPlanUsageLimit, core.CauseProviderQuota
	case "subscription_sharing_user_not_eligible":
		planError.Cause = ErrPlanNotEligible
	case "subscription_sharing_invalid_user":
		planError.Cause = errSignInInvalid
	case "subscription_sharing_unsupported_capability":
		planError.Cause, cause = errUnsupportedRequest, core.CauseProviderRejected
		// OpenAI's message lists the input kinds plan usage accepts, which is the only way to learn what to remove. It is redacted, cut and kept on one line like other provider messages, in that order, so a cut cannot leave a part of a secret.
		planError.Detail = strings.Join(strings.Fields(textutil.Redact(message, secrets...)), " ")
		if len(planError.Detail) > 300 {
			planError.Detail = strings.ToValidUTF8(planError.Detail[:300], "") + "..."
		}
	default:
		return nil
	}
	return &core.ProviderError{Cause: cause, HTTPStatus: status, Type: code, Err: planError}
}
