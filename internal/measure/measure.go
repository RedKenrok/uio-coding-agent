// Package measure records bounded, content-free diagnostics only for an explicitly supplied descriptor.
package measure

import (
	"context"
	"encoding/json"
	"os"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// Event is one timed stage (a span with a duration) or one point in time (a mark without a duration) of an invocation.
type Event struct {
	Stage      string `json:"stage"`
	StartNS    int64  `json:"start_ns"`
	DurationNS *int64 `json:"duration_ns,omitempty"`
}

// Report is the content-free document written to the measurement descriptor when the invocation ends.
type Report struct {
	Version int `json:"schema_version"`
	// StartUnixNS is the wall clock when Main created the recorder. The launcher subtracts its own wall clock before exec from it to separate exec, runtime startup and package initialization from the work Main does, which no in-process clock can observe.
	StartUnixNS int64   `json:"start_unix_ns"`
	Events      []Event `json:"events"`
	Dropped     int     `json:"dropped_events"`
	Exit        int     `json:"exit_code"`
	SelfMaxRSS  *int64  `json:"self_maxrss_bytes"`
}

// Recorder collects events behind a mutex because stages can finish on different goroutines. It is bounded so a long invocation cannot grow the report without limit.
type Recorder struct {
	mutex  sync.Mutex
	start  time.Time
	report Report
	// seenStages remembers marks that were already recorded, so a mark that fires repeatedly keeps only its first time.
	seenStages map[string]bool
	sink       *os.File
}

// contextKey is private so no other package can read or replace the recorder stored in a context.
type contextKey struct{}

// maximumEvents bounds the report size; later events only increase the dropped counter.
const maximumEvents = 256

// FromEnvironment opens the descriptor named by UIO_MEASURE_FD and returns a recorder for it, or nil when measuring is off or the value is not a usable descriptor. The variable is removed at once so child processes do not write to the same descriptor, and the descriptor is closed on exec for the same reason.
func FromEnvironment() *Recorder {
	value := os.Getenv("UIO_MEASURE_FD")
	if value == "" {
		return nil
	}
	_ = os.Unsetenv("UIO_MEASURE_FD")
	descriptor, err := strconv.Atoi(value)
	// Descriptors 0 to 2 are the standard streams, and the upper bound rejects garbage values.
	if err != nil || descriptor < 3 || descriptor > 1024 {
		return nil
	}
	syscall.CloseOnExec(descriptor)
	start := time.Now()
	return &Recorder{
		start:      start,
		report:     Report{Version: 1, StartUnixNS: start.UnixNano(), Events: []Event{}},
		seenStages: map[string]bool{},
		sink:       os.NewFile(uintptr(descriptor), "measurement"),
	}
}

// WithRecorder stores the recorder in the context. A nil recorder leaves the context unchanged, so measuring stays off without extra checks at the call sites.
func WithRecorder(ctx context.Context, recorder *Recorder) context.Context {
	if recorder == nil {
		return ctx
	}
	return context.WithValue(ctx, contextKey{}, recorder)
}

// Begin starts a timed stage and returns the function that ends it. Without a recorder the returned function does nothing.
func Begin(ctx context.Context, stage string) func() {
	recorder, _ := ctx.Value(contextKey{}).(*Recorder)
	if recorder == nil {
		return func() {}
	}
	start := time.Now()
	restore := profilePhase(ctx, stage)
	return func() {
		duration := time.Since(start).Nanoseconds()
		restore()
		recorder.append(Event{Stage: stage, StartNS: start.Sub(recorder.start).Nanoseconds(), DurationNS: &duration}, false)
	}
}

// Mark records a point in time for a stage. Only the first mark of each stage is kept, because marks such as the first streamed text only matter once.
func Mark(ctx context.Context, stage string) {
	recorder, _ := ctx.Value(contextKey{}).(*Recorder)
	if recorder != nil {
		profileMark(ctx, stage)
		recorder.append(Event{Stage: stage, StartNS: time.Since(recorder.start).Nanoseconds()}, true)
	}
}

// append adds an event unless it is a repeated once-only mark or the report is full.
func (recorder *Recorder) append(event Event, once bool) {
	recorder.mutex.Lock()
	defer recorder.mutex.Unlock()
	if once && recorder.seenStages[event.Stage] {
		return
	}
	recorder.seenStages[event.Stage] = true
	if len(recorder.report.Events) >= maximumEvents {
		recorder.report.Dropped++
		return
	}
	recorder.report.Events = append(recorder.report.Events, event)
}

// Close writes the report with the exit code to the descriptor and closes it. It is safe to call on a nil recorder, which is the case when measuring is off.
func (recorder *Recorder) Close(code int) {
	if recorder == nil {
		return
	}
	recorder.mutex.Lock()
	defer recorder.mutex.Unlock()
	recorder.report.Exit = code
	// Self usage excludes reaped tools; launcher wait usage can include their larger peaks.
	var usage syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &usage) == nil {
		maximumResidentBytes := usage.Maxrss
		recorder.report.SelfMaxRSS = &maximumResidentBytes
	}
	_ = json.NewEncoder(recorder.sink).Encode(recorder.report)
	_ = recorder.sink.Close()
}
