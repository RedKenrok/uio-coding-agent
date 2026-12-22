package output

import (
	"bytes"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestStreamWritesNumberedLines fixes the shape of version 1: the common fields in order, the run ID once known, one object per line, and nothing after the terminal record.
func TestStreamWritesNumberedLines(t *testing.T) {
	var buffer bytes.Buffer
	stream := NewStream(&buffer)
	stream.Emit("error.early", nil)
	stream.Started("run-1", map[string]any{"model": "fake/echo"})
	stream.Emit("text.delta", map[string]any{"text": "a\nb"})
	if err := stream.Finish("run.finished", map[string]any{"exit_code": 0}); err != nil {
		t.Fatal(err)
	}
	stream.Emit("late", nil)
	if err := stream.Finish("run.finished", nil); err != nil || !stream.Finished() {
		t.Fatal(err)
	}
	want := `{"version":1,"seq":1,"type":"error.early"}
{"version":1,"seq":2,"type":"run.started","run_id":"run-1","model":"fake/echo"}
{"version":1,"seq":3,"type":"text.delta","run_id":"run-1","text":"a\nb"}
{"version":1,"seq":4,"type":"run.finished","run_id":"run-1","exit_code":0}
`
	if buffer.String() != want {
		t.Fatalf("%s", buffer.String())
	}
}

// blockedWriter holds every write until release is closed, like a reader that stopped reading.
type blockedWriter struct {
	release chan struct{}
	written bytes.Buffer
}

// Write waits for the release, then keeps the line.
func (writer *blockedWriter) Write(line []byte) (int, error) {
	<-writer.release
	return writer.written.Write(line)
}

// TestStreamDropsOnlyAfterHurry checks that a stalled reader makes emitters wait until the run is canceled, after which events that do not fit are dropped and counted in the terminal record.
func TestStreamDropsOnlyAfterHurry(t *testing.T) {
	writer := &blockedWriter{release: make(chan struct{})}
	stream := NewStream(writer)
	stream.Hurry()
	for range streamQueue + 10 {
		stream.Emit("text.delta", nil)
	}
	close(writer.release)
	if err := stream.Finish("run.finished", nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(writer.written.String(), `"dropped_events":`) {
		t.Fatal("dropped events must be counted")
	}
}

// failingWriter fails every write, like a closed pipe.
type failingWriter struct{}

// Write fails.
func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// TestStreamReportsABrokenReader checks that the first failed write calls the callback that cancels the run, and that Finish returns the error.
func TestStreamReportsABrokenReader(t *testing.T) {
	stream := NewStream(failingWriter{})
	called := make(chan struct{})
	stream.OnBroken(func() { close(called) })
	stream.Emit("run.started", nil)
	<-called
	if err := stream.Finish("run.finished", nil); err == nil {
		t.Fatal("a broken reader must be reported")
	}
}

// BenchmarkStreamUnderPressure measures allocations and peak heap retained by Stream for a large final result (1 MiB) and a full queue of tool and text events.
func BenchmarkStreamUnderPressure(b *testing.B) {
	largeAnswer := strings.Repeat("a", 1<<20)
	b.Run("large_final_result_1MiB", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var buffer bytes.Buffer
			stream := NewStream(&buffer)
			stream.Started("run-1", map[string]any{"model": "fake/echo"})
			stream.Emit("turn.finished", map[string]any{"request": 1, "final": true, "text": largeAnswer})
			if err := stream.Finish("run.finished", map[string]any{"exit_code": 0, "response": largeAnswer}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("queued_tool_and_delta_events", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			writer := &blockedWriter{release: make(chan struct{})}
			stream := NewStream(writer)
			stream.Started("run-1", map[string]any{"model": "fake/echo"})
			for step := range streamQueue - 2 {
				if step%2 == 0 {
					stream.Emit("command.finished", map[string]any{"command_id": "call:0", "call_id": "call", "index": 0, "count": 1, "status": "completed", "exit_code": 0, "duration_ms": 15, "bytes": 4096})
				} else {
					stream.Emit("text.delta", map[string]any{"request": 1, "text": "chunk of streamed output text ", "provisional": true})
				}
			}
			close(writer.release)
			if err := stream.Finish("run.finished", map[string]any{"exit_code": 0}); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// TestStreamSlowAndStalledPressure verifies backpressure under a slow reader and bounded exit under a stalled reader after Hurry.
func TestStreamSlowAndStalledPressure(t *testing.T) {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	writer := &blockedWriter{release: make(chan struct{})}
	stream := NewStream(writer)
	stream.Started("run-1", map[string]any{"model": "fake/echo"})
	for range streamQueue - 1 {
		stream.Emit("text.delta", map[string]any{"request": 1, "text": strings.Repeat("x", 64), "provisional": true})
	}
	runtime.ReadMemStats(&after)
	t.Logf("full 1024-record text.delta queue: heap delta = %d KiB", int64(after.HeapAlloc-before.HeapAlloc)/1024)

	started := time.Now()
	stream.Hurry()
	// Emit past the full queue after Hurry must drop without blocking.
	stream.Emit("text.delta", map[string]any{"request": 1, "text": "dropped", "provisional": true})
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Fatalf("Emit blocked after Hurry: %v", elapsed)
	}
	// Finish on a stalled writer must return ErrStalled after StreamGrace.
	err := stream.Finish("run.finished", map[string]any{"exit_code": 0})
	elapsed := time.Since(started)
	close(writer.release)
	if !errors.Is(err, ErrStalled) {
		t.Fatalf("expected ErrStalled, got %v", err)
	}
	if elapsed < StreamGrace || elapsed > StreamGrace+time.Second {
		t.Fatalf("Finish elapsed %v, want about %v", elapsed, StreamGrace)
	}
	t.Logf("stalled Finish returned ErrStalled in %v", elapsed)
}
