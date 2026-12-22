package measure

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"
)

// TestBoundedContentFreeReport protects the report bound (256 events, the rest counted as dropped), the once-only marks and the exit code.
func TestBoundedContentFreeReport(t *testing.T) {
	sink, err := os.CreateTemp(t.TempDir(), "report")
	if err != nil {
		t.Fatal(err)
	}
	recorder := &Recorder{start: time.Now(), report: Report{Version: 1, Events: []Event{}}, seenStages: map[string]bool{}, sink: sink}
	ctx := WithRecorder(context.Background(), recorder)
	Mark(ctx, "first_text")
	Mark(ctx, "first_text")
	for i := 0; i < 300; i++ {
		Begin(ctx, "projection")()
	}
	recorder.Close(2)
	raw, err := os.ReadFile(sink.Name())
	if err != nil {
		t.Fatal(err)
	}
	var report Report
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Events) != 256 || report.Dropped != 45 || report.Exit != 2 || report.Events[0].DurationNS != nil || report.Events[1].DurationNS == nil {
		t.Fatal(report)
	}
}

// TestDisabledRecorder protects the guarantee that every entry point is a no-op without a recorder.
func TestDisabledRecorder(t *testing.T) {
	ctx := context.Background()
	Begin(ctx, "ignored")()
	Mark(ctx, "ignored")
	var recorder *Recorder
	recorder.Close(0)
}
