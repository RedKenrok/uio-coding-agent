package core

import "context"

// PhysicalAttempts is how many HTTP attempts a transport makes for one request before giving up; budgets that reserve every retry up front reserve this many.
const PhysicalAttempts = 3

// AttemptResult is how one physical attempt ended: its status, the HTTP status, provider request ID and redacted error message when there was a response, and the usage and prices it reported. EquivalentUSD is the API-equivalent price of a subscription attempt.
type AttemptResult struct {
	Status            string
	HTTPStatus        int
	ProviderRequestID string
	ErrorMessage      string
	Usage             Usage
	CostUSD           *float64
	EquivalentUSD     *float64
}

// AttemptObserver lets the coordinator journal each physical attempt of a request without the transport knowing about persistence. The zero value journals nothing, for a request outside a run.
type AttemptObserver struct {
	Begin func(context.Context, int) (int64, error)
	End   func(context.Context, int64, AttemptResult) error
}

// Started journals the start of an attempt and returns its ID, or zero when the observer journals nothing.
func (observer AttemptObserver) Started(ctx context.Context, ordinal int) (int64, error) {
	if observer.Begin == nil {
		return 0, nil
	}
	return observer.Begin(ctx, ordinal)
}

// Ended journals how an attempt ended. It ignores cancellation of ctx, because an attempt that was canceled still has to be recorded as such.
func (observer AttemptObserver) Ended(ctx context.Context, id int64, result AttemptResult) error {
	if observer.End == nil {
		return nil
	}
	return observer.End(context.WithoutCancel(ctx), id, result)
}
