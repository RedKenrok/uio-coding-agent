package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// errIdle is the cancellation cause the idle watch gives an attempt's context, so a failed read can tell silence from the run's own cancellation.
var errIdle = errors.New("provider idle")

// errStalled is the cancellation cause for an attempt whose connection stayed alive without any output from the model.
var errStalled = errors.New("provider stalled")

// idleWatch cancels an attempt's context when no byte arrived for the idle limit, or no output for the stall limit. Every read that returns bytes starts the idle limit again. Only output starts the stall limit again, because a broken connection can keep sending keepalive messages.
type idleWatch struct {
	context    context.Context
	limit      time.Duration
	timer      *time.Timer
	stallLimit time.Duration
	stallTimer *time.Timer
	once       sync.Once
	cancel     context.CancelCauseFunc
}

// watchIdle starts the idle and the stall limit of one attempt, from the moment the request is sent.
func watchIdle(ctx context.Context, cancel context.CancelCauseFunc, limit, stallLimit time.Duration) *idleWatch {
	watch := &idleWatch{context: ctx, limit: limit, stallLimit: stallLimit, cancel: cancel}
	watch.timer = time.AfterFunc(limit, func() { cancel(errIdle) })
	watch.stallTimer = time.AfterFunc(stallLimit, func() { cancel(errStalled) })
	return watch
}

// progress starts the stall limit again after the model sent output: text, reasoning or a part of a tool call.
func (watch *idleWatch) progress() {
	watch.stallTimer.Reset(watch.stallLimit)
}

// reset starts the idle limit again after the provider sent bytes.
func (watch *idleWatch) reset() {
	watch.timer.Reset(watch.limit)
}

// stop ends the watch and releases the attempt's context. It is safe to call more than once.
func (watch *idleWatch) stop() {
	watch.once.Do(func() {
		watch.timer.Stop()
		watch.stallTimer.Stop()
		watch.cancel(context.Canceled)
	})
}

// fired reports whether the attempt ended because the provider stayed silent or stalled.
func (watch *idleWatch) fired() bool {
	cause := context.Cause(watch.context)
	return errors.Is(cause, errIdle) || errors.Is(cause, errStalled)
}

// err is the provider failure of a silent or stalled attempt. A stalled connection is the provider's or the network's fault, so it carries the cause that scripts retry.
func (watch *idleWatch) err() error {
	if errors.Is(context.Cause(watch.context), errStalled) {
		return &core.ProviderError{Cause: core.CauseProviderUnavailable, Err: fmt.Errorf("provider kept the connection open but sent no output for %s", watch.stallLimit)}
	}
	return &core.ProviderError{Cause: core.CauseProviderUnavailable, Err: fmt.Errorf("provider sent nothing for %s", watch.limit)}
}

// idleBody restarts the idle limit on every read that returns bytes. A read that the limit interrupted, or that failed because the connection broke, is reported as a provider failure, so a dropped connection is not mistaken for a fault in uio.
type idleBody struct {
	io.ReadCloser
	watch *idleWatch
}

// Read reads from the response body and restarts the idle limit when bytes arrived.
func (body *idleBody) Read(buffer []byte) (int, error) {
	count, err := body.ReadCloser.Read(buffer)
	if count > 0 {
		body.watch.reset()
	}
	if err == nil || err == io.EOF {
		return count, err
	}
	if body.watch.fired() {
		return count, body.watch.err()
	}
	// A canceled run or a closed body has a cause; only a read that failed on its own is the connection's fault.
	if context.Cause(body.watch.context) == nil {
		return count, &core.ProviderError{Cause: core.CauseProviderUnavailable, Err: fmt.Errorf("provider stream broke: %w", err)}
	}
	return count, err
}

// Close closes the body and ends the watch.
func (body *idleBody) Close() error {
	err := body.ReadCloser.Close()
	body.watch.stop()
	return err
}
