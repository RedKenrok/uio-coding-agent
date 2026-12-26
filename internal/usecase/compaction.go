package usecase

import (
	"fmt"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
)

// compactionNotice is the stderr line that reports a compaction, such as "uio: context 81% of 272k; compacted (summary 3.1k tokens, kept the last 2 steps)".
func compactionNotice(compaction core.Compaction) string {
	kept := "kept no steps"
	switch compaction.KeptSteps {
	case 0:
	case 1:
		kept = "kept the last step"
	default:
		kept = fmt.Sprintf("kept the last %d steps", compaction.KeptSteps)
	}
	fill := "context"
	if compaction.Window > 0 {
		fill = fmt.Sprintf("context %d%% of %s", compaction.EstimateBefore*100/compaction.Window, output.CompactTokens(compaction.Window))
		if compaction.WindowAssumed {
			// The user can only correct a wrong assumption when the notice names it.
			fill += " (assumed; set the model's context_window if it differs)"
		}
	}
	if compaction.Cause == core.CompactSwitchCause {
		// The context fill is not why this compaction ran, so the notice names the reason the user can act on instead.
		fill = "another model cannot read the provider's encrypted compaction"
	}
	if compaction.Cause == core.CompactRequestedCause {
		// The agent wrote the summary in its own turn, so there are no summary tokens to report.
		return fmt.Sprintf("uio: %s; compacted at the agent's request (%s)", fill, kept)
	}
	return fmt.Sprintf("uio: %s; compacted (summary %s tokens, %s%s)", fill, output.CompactTokens(compaction.SummaryTokens), kept, checkpointNote(compaction.CheckpointBytes > 0, compaction.CheckpointReason))
}

// checkpointNote names what happened to the provider's own compaction, for a model that enables native compaction, or is empty for any other model.
func checkpointNote(present bool, reason string) string {
	switch {
	case present:
		return ", with the provider's compaction"
	case reason != "":
		return ", without the provider's compaction: " + reason
	}
	return ""
}
