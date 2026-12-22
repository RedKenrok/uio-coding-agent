package compaction

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestSemanticContentOfLateResults protects the summary view of a late results note: one object per call, with the excerpt the model saw and without the full output or the per-command details.
func TestSemanticContentOfLateResults(t *testing.T) {
	note := `{"reason":"late_results","role":"user","text":"[3/3] sleep 31 (exit 3, 31.0 s)\n","calls":[{"call_id":"01a241a9bde276c68db4dd853d78ee82","provider_id":"wire","result":{"status":"completed","output":"full output\n","exit_code":3,"duration_ms":31000,"model_output":"[3/3] sleep 31 (exit 3, 31.0 s)\n"},"commands":[{"index":2,"label":"[3/3] sleep 31","status":"completed","exit_code":3,"duration_ms":31000}]}]}`
	semantics, err := semanticContent(core.EventNotice, json.RawMessage(note))
	if err != nil || !strings.HasPrefix(string(semantics), `{"calls":[{"call_id":"wire",`) || !strings.Contains(string(semantics), `sleep 31 (exit 3, 31.0 s)`) || strings.Contains(string(semantics), "full output") {
		t.Fatal(string(semantics), err)
	}
}
