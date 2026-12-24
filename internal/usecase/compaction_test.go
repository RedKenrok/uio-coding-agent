package usecase

import (
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestCompactionNotice protects the exact wording of the stderr line, which people and scripts read.
func TestCompactionNotice(t *testing.T) {
	got := compactionNotice(core.Compaction{EstimateBefore: 220500, Window: 272000, SummaryTokens: 3100, KeptSteps: 2})
	if got != "uio: context 81% of 272k; compacted (summary 3.1k tokens, kept the last 2 steps)" {
		t.Fatal(got)
	}
	got = compactionNotice(core.Compaction{EstimateBefore: 53740, Window: 65536, WindowAssumed: true, SummaryTokens: 900, KeptSteps: 1})
	if got != "uio: context 82% of 66k (assumed; set the model's context_window if it differs); compacted (summary 900 tokens, kept the last step)" {
		t.Fatal(got)
	}
}
