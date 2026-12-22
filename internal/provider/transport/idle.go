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

// idleWatch cancels an attempt's context when no byte arrived for the idle limit. Every read that returns bytes starts the limit again.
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

// reset starts the limit again after the provider sent bytes.
func (watch *idleWatch) reset() {
	watch.timer.Reset(watch.limit)
}

// stop ends the watch and releases the attempt's context. It is safe to call more than once.
func (watch *idleWatch) stop() {
	watch.once.Do(func() {
		watch.timer.Stop()
		watch.cancel(context.Canceled)
	})
}

// fired reports whether the attempt ended because the provider stayed silent.
func (watch *idleWatch) fired() bool {
	return errors.Is(context.Cause(watch.context), errIdle)
}

// err is the provider failure of a silent attempt. A stalled connection is the provider's or the network's fault, so it carries the cause that scripts retry.
func (watch *idleWatch) err() error {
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
