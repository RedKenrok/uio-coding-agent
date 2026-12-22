//go:build uio_profile

package measure

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestProfileWritesAndClearsVariable protects three behaviors of profiling builds: all three output files are written, the variable is cleared so child processes do not inherit it, and a reused prefix never overwrites earlier files.
func TestProfileWritesAndClearsVariable(t *testing.T) {
	prefix := filepath.Join(t.TempDir(), "run")
	t.Setenv("UIO_PROFILE", prefix)
	stop := StartProfile()
	if _, set := os.LookupEnv("UIO_PROFILE"); set {
		t.Fatal("child processes would inherit the profile path")
	}
	sink, err := os.CreateTemp(t.TempDir(), "report")
	if err != nil {
		t.Fatal(err)
	}
	recorder := &Recorder{start: time.Now(), report: Report{Version: 1, Events: []Event{}}, seenStages: map[string]bool{}, sink: sink}
	ctx := WithRecorder(context.Background(), recorder)
	done := Begin(ctx, "settings")
	deadline := time.Now().Add(20 * time.Millisecond)
	for time.Now().Before(deadline) {
	}
	done()
	Mark(ctx, "first_text")
	stop()
	recorder.Close(0)
	for _, suffix := range []string{".cpu.pprof", ".trace", ".process.json"} {
		info, err := os.Stat(prefix + suffix)
		if err != nil || info.Size() == 0 {
			t.Fatal(suffix, info, err)
		}
	}
	raw, err := os.ReadFile(prefix + ".process.json")
	if err != nil {
		t.Fatal(err)
	}
	var process processReport
	if err := json.Unmarshal(raw, &process); err != nil || process.UserNS <= 0 {
		t.Fatal(string(raw), err)
	}
	// A second invocation with the same prefix must not overwrite the first one's files.
	t.Setenv("UIO_PROFILE", prefix)
	StartProfile()()
	if after, _ := os.ReadFile(prefix + ".process.json"); string(after) != string(raw) {
		t.Fatal("profile files were overwritten")
	}
}
