package report

import (
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestCompactionLine protects the one-line form of a compaction marker in history, including the event where the kept tail starts.
func TestCompactionLine(t *testing.T) {
	if line, _ := compactionLine(core.Event{Payload: []byte(`{"through":"4800aaaaaaaa","tail_from":"4791bbbbbbbb"}`)}, map[string]string{"4800aaaaaaaa": "4800aa"}); line != "[compacted: summarized through event 4800aa, kept from event 4791bbbbbbbb]" {
		t.Fatal(line)
	}
}
