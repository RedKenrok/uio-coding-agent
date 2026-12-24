package report

import (
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// TestStatusLines protects the text form of status: the order of its lines, one fact per line without advice, the context against the whole window, and a sandbox line without the lists of file patterns.
func TestStatusLines(t *testing.T) {
	model, directory, kept := "chatgpt/gpt-6.3-astra", "/project", "attached"
	window, available, equivalent := int64(272_000), int64(127_231), 0.2769
	eligible := time.Date(2027, 1, 23, 19, 37, 0, 0, time.Local).UnixMilli()
	view := statusView{
		conversationView:         viewOf(store.Conversation{ID: "jnhpb4aaaaaa", WorkDir: directory}),
		Model:                    &model,
		Usage:                    core.UsageReport{Usage: core.Usage{Input: 208_725, Output: 5_583}, Equivalent: &equivalent},
		LastRunUsage:             &core.UsageReport{Usage: core.Usage{Input: 33_298, Output: 66}},
		Sandbox:                  sandbox.State{Enabled: true, Network: "off", Hidden: []string{".env"}},
		PinnedSandboxDifferences: []string{"sandbox.network"},
		Instructions:             []InstructionStatus{{Path: "AGENTS.md", State: "unchanged"}},
		Context:                  &ContextReport{Window: &window, Input: 16_769, Reserved: 128_000, Available: &available},
		Undo:                     &undoStatus{RunID: "402ptbsmrygcaaaa", FileCount: 1},
		Cleanup:                  &CleanupStatus{EligibleAtMS: &eligible, KeptBy: &kept},
	}
	want := `Conversation: (unnamed) (jnhpb4)
Directory: /project
Model: chatgpt/gpt-6.3-astra, effort: provider default
Context: ~16,769 of 272,000 tokens (6.2%)
Tokens: 208,725 input, 5,583 output
Last run: 33,298 input, 66 output
API-equivalent cost: ~$0.2769
Undo: run 402ptbsmrygc, 1 file
Instructions: AGENTS.md (unchanged)
Sandbox: on, network off
Sandbox pinned: sandbox.network (differs from the settings file)
Cleanup: from 2027-01-23 19:37 (kept: attached to a running shell)`
	if got := strings.Join(statusLines(view, "jnhpb4"), "\n"); got != want {
		t.Fatal(got)
	}
	view.Undo.Uncertainty = []string{"overlap"}
	view.Context.Window = nil
	got := strings.Join(statusLines(view, "jnhpb4"), "\n")
	if !strings.Contains(got, "\nUndo: run 402ptbsmrygc, 1 file, needs --run and --force\n") || !strings.Contains(got, "\nContext: ~16,769 tokens\n") {
		t.Fatal(got)
	}
}
