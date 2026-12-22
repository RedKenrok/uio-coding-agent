package output

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"
)

// StreamVersion is the version of the event lines --json-stream writes. A consumer must accept new fields and event types within a version; a change that breaks a consumer needs a new version.
const StreamVersion = 1

// streamQueue bounds the events waiting for a slow reader. A full queue makes the run wait, which keeps memory bounded, until the run is canceled; after that, events that do not fit are dropped and counted, so a reader that stopped reading cannot hold a canceled run.
const streamQueue = 1024

// Stream writes one JSON object per line to stdout for --json-stream. Every event passes through one writer goroutine in the order it was emitted, so lines never interleave and each line is flushed as it is written.
type Stream struct {
	// order serializes emitters across a wait for room, so the sequence numbers match the order of the lines; mutex guards the fields the writer goroutine shares.
	order    sync.Mutex
	mutex    sync.Mutex
	sequence int64
	run      string
	// terminal is set once the record that ends the stream is queued, so a later failure cannot add a second one.
	terminal bool
	dropped  int64
	queue    chan []byte
	// hurry is closed when the run is canceled, after which emit never waits for the reader.
	hurry     chan struct{}
	hurryOnce sync.Once
	written   chan struct{}
	// broken is the first write error; onBroken is called once with it, so the run can stop instead of working for a reader that has gone.
	broken   error
	onBroken func()
}

// NewStream starts the writer goroutine on writer.
func NewStream(writer io.Writer) *Stream {
	stream := &Stream{queue: make(chan []byte, streamQueue), hurry: make(chan struct{}), written: make(chan struct{})}
	go stream.write(writer)
	return stream
}

// write sends queued lines until the queue closes. After a failed write it keeps draining the queue without writing, so emitters never block on a reader that has gone.
func (stream *Stream) write(writer io.Writer) {
	defer close(stream.written)
	for line := range stream.queue {
		stream.mutex.Lock()
		broken := stream.broken
		stream.mutex.Unlock()
		if broken != nil {
			continue
		}
		if _, err := writer.Write(line); err != nil {
			stream.mutex.Lock()
			stream.broken = err
			callback := stream.onBroken
			stream.mutex.Unlock()
			if callback != nil {
				callback()
			}
		}
	}
}

// OnBroken sets what happens when the reader goes away, such as canceling the run.
func (stream *Stream) OnBroken(callback func()) {
	stream.mutex.Lock()
	defer stream.mutex.Unlock()
	stream.onBroken = callback
	if stream.broken != nil {
		go callback()
	}
}

// Hurry stops emit from waiting for a slow reader. The run calls it when it is canceled, so a stalled reader cannot delay finalization.
func (stream *Stream) Hurry() {
	stream.hurryOnce.Do(func() { close(stream.hurry) })
}

// Started records the run every later event belongs to and emits run.started.
func (stream *Stream) Started(run string, fields map[string]any) {
	stream.mutex.Lock()
	stream.run = run
	stream.mutex.Unlock()
	stream.Emit("run.started", fields)
}

// Emit queues one event. The common fields come first: version, sequence number, type and the run ID once the run is known.
func (stream *Stream) Emit(kind string, fields map[string]any) {
	stream.order.Lock()
	defer stream.order.Unlock()
	stream.mutex.Lock()
	if stream.terminal {
		stream.mutex.Unlock()
		return
	}
	line := stream.encode(kind, fields)
	stream.mutex.Unlock()
	// A select with two ready cases picks one at random, so room in the queue is tried first and an event is only dropped when there is none.
	select {
	case stream.queue <- line:
		return
	default:
	}
	select {
	case stream.queue <- line:
	case <-stream.hurry:
		stream.mutex.Lock()
		stream.dropped++
		stream.mutex.Unlock()
	}
}

// encode builds one line and advances the sequence number. It is called with the mutex held.
func (stream *Stream) encode(kind string, fields map[string]any) []byte {
	stream.sequence++
	var line bytes.Buffer
	line.WriteString(`{"version":`)
	line.WriteString(jsonText(StreamVersion))
	line.WriteString(`,"seq":`)
	line.WriteString(jsonText(stream.sequence))
	line.WriteString(`,"type":`)
	line.WriteString(jsonText(kind))
	if stream.run != "" {
		line.WriteString(`,"run_id":`)
		line.WriteString(jsonText(stream.run))
	}
	if len(fields) > 0 {
		// The fields are a JSON object; its opening brace is replaced by a comma to continue the common fields.
		encoded, err := json.Marshal(fields)
		if err == nil && len(encoded) > 2 {
			line.WriteByte(',')
			line.Write(encoded[1:])
		} else {
			line.WriteByte('}')
		}
	} else {
		line.WriteByte('}')
	}
	line.WriteByte('\n')
	return line.Bytes()
}

// jsonText encodes a value that cannot fail to encode.
func jsonText(value any) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// Finish queues the terminal record and waits until every line is written or the reader has gone. It returns the write error, if any. Only the first call writes; the stream then accepts nothing more.
func (stream *Stream) Finish(kind string, fields map[string]any) error {
	stream.order.Lock()
	defer stream.order.Unlock()
	stream.mutex.Lock()
	if stream.terminal {
		stream.mutex.Unlock()
		return nil
	}
	if stream.dropped > 0 {
		if fields == nil {
			fields = map[string]any{}
		}
		fields["dropped_events"] = stream.dropped
	}
	line := stream.encode(kind, fields)
	stream.terminal = true
	stream.mutex.Unlock()
	// The terminal record waits for room, because it is the one line a consumer needs to know the stream is complete. Once the run is canceled, a reader that holds the pipe without reading gets a short grace period, so it cannot keep the process alive.
	delivered := stream.untilGrace(func(timeout <-chan time.Time) bool {
		select {
		case stream.queue <- line:
			return true
		case <-timeout:
			return false
		}
	})
	close(stream.queue)
	if !delivered || !stream.untilGrace(func(timeout <-chan time.Time) bool {
		select {
		case <-stream.written:
			return true
		case <-timeout:
			return false
		}
	}) {
		return ErrStalled
	}
	stream.mutex.Lock()
	defer stream.mutex.Unlock()
	return stream.broken
}

// ErrStalled reports a reader that kept the pipe open but stopped reading, so the terminal record could not be written within the grace period.
var ErrStalled = errors.New("the reader stopped reading")

// StreamGrace is how long a canceled run still waits for a stalled reader to take the last lines. Writing a line to a reader that reads takes microseconds, so two seconds only matter to a reader that has stopped.
const StreamGrace = 2 * time.Second

// untilGrace runs wait, which reports whether its operation finished before its timeout fires. Until the run is canceled the timeout never fires; after that it fires StreamGrace later.
func (stream *Stream) untilGrace(wait func(timeout <-chan time.Time) bool) bool {
	hurried := make(chan time.Time)
	done := make(chan bool, 1)
	go func() { done <- wait(hurried) }()
	select {
	case finished := <-done:
		return finished
	case <-stream.hurry:
	}
	timer := time.NewTimer(StreamGrace)
	defer timer.Stop()
	select {
	case finished := <-done:
		return finished
	case <-timer.C:
		close(hurried)
		return <-done
	}
}

// Finished reports whether the terminal record has been queued.
func (stream *Stream) Finished() bool {
	stream.mutex.Lock()
	defer stream.mutex.Unlock()
	return stream.terminal
}

// HasRun reports whether a run ID has been recorded via Started.
func (stream *Stream) HasRun() bool {
	stream.mutex.Lock()
	defer stream.mutex.Unlock()
	return stream.run != ""
}
