package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

// TestProbeReplaysRecordings replays every recorded live check without the network. It fails when a scenario builds a request that differs from its recording, because the recorded answers would then no longer belong to the requests in the report.
func TestProbeReplaysRecordings(t *testing.T) {
	chosen := scenarios()
	sessions := make([]*session, len(chosen))
	failures := make([]error, len(chosen))
	for index, item := range chosen {
		current, err := replaying(item, filepath.Join("testdata", "probe"))
		if err != nil {
			t.Fatal(err)
		}
		sessions[index] = current
		failures[index] = item.run(current, current.recording.Nonce)
	}
	var output bytes.Buffer
	if err := report(&output, chosen, sessions, failures); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "Live check against the simulation") {
		t.Fatalf("report has no comparison:\n%s", output.String())
	}
}
