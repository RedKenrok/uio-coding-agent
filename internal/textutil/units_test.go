package textutil

import (
	"testing"
	"time"
)

// TestSizeAndDuration protects the one size and duration format that every output shares.
func TestSizeAndDuration(t *testing.T) {
	for bytes, want := range map[int64]string{0: "0 bytes", 1: "1 byte", 1023: "1023 bytes", 1536: "1.5 KiB", 500 << 10: "500 KiB", 10 << 20: "10 MiB", 3 << 30: "3.0 GiB"} {
		if got := Size(bytes); got != want {
			t.Errorf("Size(%d) = %q, want %q", bytes, got, want)
		}
	}
	if got := Duration(4200 * time.Millisecond); got != "4.2 s" {
		t.Error(got)
	}
}
