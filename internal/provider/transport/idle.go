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

// errIdle is the cancellation cause the idle watch gives an attempt's context, so a failed read can tell a request without output from the run's own cancellation.
var errIdle = errors.New("provider idle")

// idleWatch cancels an attempt's context when the model sent no output for the idle limit. Only output starts the limit again, because a broken connection can keep sending keepalive messages.
type idleWatch struct {
	context context.Context
	limit   time.Duration
	timer   *time.Timer
	once    sync.Once
	cancel  context.CancelCauseFunc
}

// watchIdle starts the idle limit of one attempt, from the moment the request is sent.
func watchIdle(ctx context.Context, cancel context.CancelCauseFunc, limit time.Duration) *idleWatch {
	watch := &idleWatch{context: ctx, limit: limit, cancel: cancel}
	watch.timer = time.AfterFunc(limit, func() { cancel(errIdle) })
	return watch
}

// progress starts the limit again after the model sent output: text, reasoning or a part of a tool call.
func (watch *idleWatch) progress() {
	watch.timer.Reset(watch.limit)
}

// stop ends the watch and releases the attempt's context. It is safe to call more than once.
func (watch *idleWatch) stop() {
	watch.once.Do(func() {
		watch.timer.Stop()
		watch.cancel(context.Canceled)
	})
}

// fired reports whether the attempt ended because the model sent no output.
func (watch *idleWatch) fired() bool {
	return errors.Is(context.Cause(watch.context), errIdle)
}

// err is the provider failure of an attempt without output. A stalled connection is the provider's or the network's fault, so it carries the cause that scripts retry.
func (watch *idleWatch) err() error {
	return &core.ProviderError{Cause: core.CauseProviderUnavailable, Err: fmt.Errorf("provider sent no output for %s", watch.limit)}
}

// idleBody gives a failed read its cause. A read that the idle limit interrupted, or that failed because the connection broke, is reported as a provider failure, so a dropped connection is not mistaken for a fault in uio.
type idleBody struct {
	io.ReadCloser
	watch *idleWatch
}

// Read reads from the response body and types the error of a read that failed.
func (body *idleBody) Read(buffer []byte) (int, error) {
	count, err := body.ReadCloser.Read(buffer)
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
