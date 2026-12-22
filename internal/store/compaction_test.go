package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// compactRun records one answered step in run, sends a summary request as the loop does and commits the compaction. It returns the run on the compacted epoch and the marker's local number.
func compactRun(t *testing.T, store *Store, run core.Run) (core.Run, int64) {
	t.Helper()
	ctx := context.Background()
	answered := chatTurn("answer", nil)
	answered.Usage = core.Usage{Input: 100, Output: 10}
	if _, err := store.Assistant(ctx, run, answered); err != nil {
		t.Fatal(err)
	}
	compactionHistory, err := store.CompactionHistory(ctx, run, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(compactionHistory.Events) == 0 || len(compactionHistory.Users) == 0 || compactionHistory.Boundary == 0 {
		t.Fatal("compaction history", compactionHistory)
	}
	run.Intent = core.IntentCompaction
	if run.RequestID, _, err = store.BeginRequestAttempt(ctx, run, 1); err != nil {
		t.Fatal(err)
	}
	cached := int64(11000)
	generated := chatTurn(`{"schema_version":1}`, nil)
	generated.Usage = core.Usage{Input: 12000, Output: 30, Cached: &cached}
	document := fmt.Sprintf(`{"schema_version":1,"objective":"keep going","constraints":[],"completed":[],"decisions":[],"pending":[],"uncertainties":[],"references":[%d]}`, compactionHistory.Boundary)
	compacted := Compacted{Text: "compacted start", Document: json.RawMessage(document), Cause: core.CompactThresholdCause, EstimateBefore: 900, EstimateAfter: 100, Window: 1000}
	run, markerKey, err := store.CompactEpoch(ctx, run, compacted, compactionHistory.Boundary, generated)
	if err != nil {
		t.Fatal(err)
	}
	var marker int64
	if err = store.DB.QueryRow(`SELECT id FROM events WHERE key=?`, markerKey).Scan(&marker); err != nil {
		t.Fatal(err)
	}
	return run, marker
}

// TestCompactEpochStartsAtTheMarker checks that a compaction starts a new epoch whose first message is the marker, keeps the cache key, counts the summary request in the run usage and names the compaction as the cause of the next cache miss.
func TestCompactEpochStartsAtTheMarker(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	// A conversation with a project context hash derives its key from that context, which a compaction in the same model keeps.
	if _, err := store.DB.Exec(`UPDATE conversations SET context_hash='shared' WHERE id=?`, conversation.ID); err != nil {
		t.Fatal(err)
	}
	key, err := cacheKey(ctx, store.DB, run.Epoch)
	if err != nil {
		t.Fatal(err)
	}
	run.CacheKey = key
	compactedRun, marker := compactRun(t, store, run)
	segments, err := store.Projection(ctx, compactedRun)
	if err != nil {
		t.Fatal(err)
	}
	// System text, tools and the marker rendered as the user message that starts the epoch.
	if len(segments) != 3 || segments[2].Event != marker || !strings.Contains(string(segments[2].JSON), "compacted start") || strings.Contains(string(segments[2].JSON), "hello") {
		t.Fatal("compacted projection", segments)
	}
	if compactedRun.Epoch == run.Epoch || compactedRun.CacheKey != key {
		t.Fatal("the compacted epoch must be new and keep the cache key", compactedRun.Epoch, run.Epoch, compactedRun.CacheKey, key)
	}
	var intent string
	var event int64
	if err := store.DB.QueryRow(`SELECT intent,event_id FROM provider_requests WHERE status='completed' ORDER BY id DESC LIMIT 1`).Scan(&intent, &event); err != nil || intent != "compaction" || event != marker {
		t.Fatal("summary request record", intent, event, err)
	}
	// The history before the compaction was recorded without a request, so the summary request is the run's only usage.
	usage, err := store.Usage(ctx, conversation.ID, run.ID)
	if err != nil || usage.Input != 12000 || usage.Output != 30 {
		t.Fatal("run usage must include the summary request", usage, err)
	}
	base, err := store.ContextBase(ctx, compactedRun)
	if err != nil || base != (core.ContextBase{}) {
		t.Fatal("a new epoch has no reported input yet", base, err)
	}
	// The first request on the compacted epoch reports why it read less from the cache.
	next := compactedRun
	if next.RequestID, _, err = store.BeginRequestAttempt(ctx, next, 1); err != nil {
		t.Fatal(err)
	}
	cached := int64(0)
	answered := chatTurn("after", nil)
	answered.Usage = core.Usage{Input: 10000, Output: 5, Cached: &cached}
	recorded, err := store.Assistant(ctx, next, answered)
	if err != nil {
		t.Fatal(err)
	}
	if recorded.RebuildCause != core.RebuildCompacted {
		t.Fatal("rebuild cause", recorded.CacheMiss, recorded.RebuildCause)
	}
	if base, err = store.ContextBase(ctx, compactedRun); err != nil || base.Input != 10000 || base.Segments != 3 {
		t.Fatal("context base", base, err)
	}
}

// TestCompactEpochIsAtomic checks that a kill before the commit leaves the old epoch and no marker.
func TestCompactEpochIsAtomic(t *testing.T) {
	store, _, run := setup(t)
	ctx := context.Background()
	store.Pause = func(_ context.Context, name string) error {
		if name == "before_compaction_commit" {
			return errors.New("killed")
		}
		return nil
	}
	answered := chatTurn("answer", nil)
	answered.Usage = core.Usage{Input: 1, Output: 1}
	if _, err := store.Assistant(ctx, run, answered); err != nil {
		t.Fatal(err)
	}
	compactionHistory, err := store.CompactionHistory(ctx, run, true)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = store.CompactEpoch(ctx, run, Compacted{Text: "start"}, compactionHistory.Boundary, answered)
	if err == nil {
		t.Fatal("paused commit succeeded")
	}
	var markers, epochs int
	if err := store.DB.QueryRow(`SELECT (SELECT count(*) FROM events WHERE kind='context_compacted'),(SELECT count(*) FROM projection_epochs)`).Scan(&markers, &epochs); err != nil || markers != 0 || epochs != 1 {
		t.Fatal("partial compaction is visible", markers, epochs, err)
	}
}

// TestCompactEpochRefusesPendingCallsAndStaleHistory checks that a declared call without a result cannot be compacted, and that the history must not change between the summary request and the commit.
func TestCompactEpochRefusesPendingCallsAndStaleHistory(t *testing.T) {
	store, _, run := setup(t)
	ctx := context.Background()
	called, err := store.Assistant(ctx, run, turn("wire"))
	if err != nil {
		t.Fatal(err)
	}
	compactionHistory, err := store.CompactionHistory(ctx, run, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = store.CompactEpoch(ctx, run, Compacted{Text: "start"}, compactionHistory.Boundary, called); !errors.Is(err, errPendingCalls) {
		t.Fatal("pending call compacted", err)
	}
	if err = store.ToolResult(ctx, run, called.Calls[0], core.Result{Status: core.ToolCompleted, Output: "ok"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = store.CompactEpoch(ctx, run, Compacted{Text: "start"}, compactionHistory.Boundary, called); err == nil || !strings.Contains(err.Error(), "history changed") {
		t.Fatal("stale boundary compacted", err)
	}
}

// TestRebuildAndForksRespectTheMarker checks that every rebuild starts at the marker: a model switch renders the compacted history, and a fork inherits the history its boundary saw.
func TestRebuildAndForksRespectTheMarker(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	if err := store.Finish(ctx, run, finish(core.StatusCompleted, "", false, true)); err != nil {
		t.Fatal(err)
	}
	var before string
	if err := store.DB.QueryRow(`SELECT key FROM events WHERE kind='run_finished' ORDER BY id DESC LIMIT 1`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	owner, _ := procinfo.Self()
	next, _, err := store.Acquire(ctx, conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	if next, err = store.Admit(ctx, chat(next), owner, Message{Instruction: "second", Text: "second", Cwd: run.WorkDir}, true); err != nil {
		t.Fatal(err)
	}
	next, _ = compactRun(t, store, next)
	if err = store.Finish(ctx, next, finish(core.StatusCompleted, "", false, true)); err != nil {
		t.Fatal(err)
	}
	// Another model rebuilds the epoch from history, which starts at the marker.
	switched, _, err := store.Acquire(ctx, conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	other := chat(switched)
	other.Model = "other/model"
	if switched, err = store.Admit(ctx, other, owner, Message{Instruction: "third", Text: "third", Cwd: run.WorkDir}, true); err != nil {
		t.Fatal(err)
	}
	text := projectionText(t, store, switched)
	if !strings.Contains(text, "compacted start") || strings.Contains(text, `"hello"`) || strings.Contains(text, `"second"`) || !strings.Contains(text, "third") {
		t.Fatal("rebuild ignored the marker", text)
	}
	if err = store.Finish(ctx, switched, finish(core.StatusCompleted, "", false, true)); err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct {
		forkEvent string
		compact   bool
		original  bool
	}{{before, false, true}, {"", true, false}} {
		lease, _, err := store.Acquire(ctx, conversation.ID, owner)
		if err != nil {
			t.Fatal(err)
		}
		fork, err := store.Fork(ctx, lease, procinfo.Route{Key: "test"}, "", testCase.forkEvent)
		if err != nil {
			t.Fatal(err)
		}
		if err = store.Release(ctx, lease); err != nil {
			t.Fatal(err)
		}
		child, _, err := store.Acquire(ctx, fork.ID, owner)
		if err != nil {
			t.Fatal(err)
		}
		// Another model makes the fork rebuild its own history from what it inherits.
		third := chat(child)
		third.Model = "third/model"
		if child, err = store.Admit(ctx, third, owner, Message{Instruction: "fork", Text: "fork", Cwd: run.WorkDir}, true); err != nil {
			t.Fatal(err)
		}
		text := projectionText(t, store, child)
		if strings.Contains(text, "compacted start") != testCase.compact || strings.Contains(text, `"hello"`) != testCase.original {
			t.Fatal("fork inherited the wrong history", testCase.forkEvent, text)
		}
		if err = store.Finish(ctx, child, finish(core.StatusCompleted, "", false, true)); err != nil {
			t.Fatal(err)
		}
	}
	// The display history keeps every event.
	all, err := store.events(ctx, conversation.ID)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[core.EventKind]int{}
	for _, event := range all {
		kinds[event.Kind]++
	}
	if kinds[core.EventUserMessage] != 3 || kinds[core.EventContextCompacted] != 1 {
		t.Fatal("display history", kinds)
	}
}

// projectionText joins the replay bytes of every segment a request sends, so tests can search the rendered history.
func projectionText(t *testing.T, store *Store, run core.Run) string {
	t.Helper()
	segments, err := store.Projection(context.Background(), run)
	if err != nil {
		t.Fatal(err)
	}
	var builder strings.Builder
	for _, event := range segments {
		builder.Write(event.JSON)
		builder.WriteString("\n")
	}
	return builder.String()
}

// TestCleanupPurgesCompactedConversation checks that a compacted conversation is purged whole, its marker epoch included, while its request journal rows stay without links to the purged rows.
func TestCleanupPurgesCompactedConversation(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	run, _ = compactRun(t, store, run)
	if err := store.Finish(ctx, run, finish(core.StatusCompleted, "", false, true)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DB.Exec(`UPDATE conversations SET deleted_at_ms=1 WHERE id=?`, conversation.ID); err != nil {
		t.Fatal(err)
	}
	purgeAll(t, store, conversation.ID)
	var left int
	if err := store.DB.QueryRow(`SELECT (SELECT count(*) FROM events)+(SELECT count(*) FROM projection_epochs)+(SELECT count(*) FROM provider_requests WHERE conversation_id IS NOT NULL OR run_id IS NOT NULL OR epoch_id IS NOT NULL OR event_id IS NOT NULL)`).Scan(&left); err != nil || left != 0 {
		t.Fatal("compacted conversation left rows", left, err)
	}
}

// TestCompactEpochReplaysTheCheckpoint checks the provider's own compaction: the epoch the compaction starts opens with it, followed by the start written for it; a separately completed checkpoint request counts in the run usage; and a reset after a rejected replay starts with the text start alone.
func TestCompactEpochReplaysTheCheckpoint(t *testing.T) {
	ctx := context.Background()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := Open(ctx, directory, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	conversation, err := store.Select(ctx, procinfo.Route{Key: "test"}, Selection{}, true)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := procinfo.Self()
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := store.Acquire(ctx, conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	// Only the Responses and Messages renderers replay a checkpoint.
	admission := core.Admission{Run: run, Model: "openai/gpt-6-sol"}
	admission.Protocol, admission.ToolsDeclared = core.ProtocolResponses, true
	if run, err = store.Admit(ctx, admission, owner, Message{Cwd: directory, Instruction: "hello", Text: "hello"}, true); err != nil {
		t.Fatal(err)
	}
	compactionHistory, err := store.CompactionHistory(ctx, run, true)
	if err != nil {
		t.Fatal(err)
	}
	run.Intent = core.IntentCompaction
	if run.RequestID, _, err = store.BeginRequestAttempt(ctx, run, 1); err != nil {
		t.Fatal(err)
	}
	checkpointTurn := core.Turn{Usage: core.Usage{Input: 12000, Output: 30}}
	checkpoint := json.RawMessage(`[{"type":"compaction","encrypted_content":"opaque"}]`)
	compacted := Compacted{Document: json.RawMessage(`{}`), Cause: core.CompactThresholdCause, Window: 1000, Checkpoint: checkpoint, CheckpointText: "checkpoint start"}
	compactedRun, marker, err := store.CompactEpoch(ctx, run, compacted, compactionHistory.Boundary, checkpointTurn)
	if err != nil {
		t.Fatal(err)
	}
	var markerID int64
	if err = store.DB.QueryRow(`SELECT id FROM events WHERE key=?`, marker).Scan(&markerID); err != nil {
		t.Fatal(err)
	}
	segments, err := store.Projection(ctx, compactedRun)
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"type":"compaction","encrypted_content":"opaque"},{"content":"checkpoint start","role":"user"}]`
	if len(segments) != 3 || segments[2].Event != markerID || string(segments[2].JSON) != want {
		t.Fatal("checkpoint projection", segments)
	}
	usage, err := store.Usage(ctx, conversation.ID, run.ID)
	if err != nil || usage.Input != 12000 || usage.Output != 30 {
		t.Fatal("run usage must include the checkpoint request", usage, err)
	}
	// A rejected reasoning replay keeps the checkpoint, which the same model can still read.
	reset, err := store.ResetProjection(ctx, compactedRun, core.RebuildRejectedReasoning)
	if err != nil {
		t.Fatal(err)
	}
	if segments, err = store.Projection(ctx, reset); err != nil || len(segments) != 3 || string(segments[2].JSON) != want {
		t.Fatal("a rebuild for the same model must replay the checkpoint", segments, err)
	}
	// Without a readable summary, another model cannot rebuild the history before the model that compacted it writes one.
	other := core.Admission{Run: reset, Model: "openai/gpt-6.1-sol"}
	other.Protocol = core.ProtocolResponses
	if model, err := store.SummaryNeeded(ctx, other); err != nil || model != "openai/gpt-6-sol" {
		t.Fatal(model, err)
	}
	same := other
	same.Model = "openai/gpt-6-sol"
	if model, err := store.SummaryNeeded(ctx, same); err != nil || model != "" {
		t.Fatal(model, err)
	}
	// A rejected encrypted checkpoint has no summary to fall back on, so the history it compacted is replayed in full, in this rebuild and every later one, and another model no longer needs a summary of it.
	full, err := store.ResetProjection(ctx, reset, core.RebuildRejectedCheckpoint)
	if err != nil {
		t.Fatal(err)
	}
	var named string
	if err = store.DB.QueryRow(`SELECT json_extract(payload_json,'$.checkpoint_event') FROM events WHERE kind='projection_reset' ORDER BY id DESC LIMIT 1`).Scan(&named); err != nil || named != marker {
		t.Fatal("the reset must name the rejected marker", named, err)
	}
	// Each rebuilt epoch is read while it is the latest, because a newer epoch deletes the segments of the ones it supersedes.
	fullHistory := func(rebuilt core.Run) {
		t.Helper()
		segments, err := store.Projection(ctx, rebuilt)
		if err != nil || len(segments) != 3 || strings.Contains(string(segments[2].JSON), "opaque") || !strings.Contains(string(segments[2].JSON), "hello") {
			t.Fatal("a rejected encrypted checkpoint must give way to the full history", segments, err)
		}
	}
	fullHistory(full)
	again, err := store.ResetProjection(ctx, full, core.RebuildRejectedReasoning)
	if err != nil {
		t.Fatal(err)
	}
	fullHistory(again)
	if model, err := store.SummaryNeeded(ctx, other); err != nil || model != "" {
		t.Fatal(model, err)
	}
	// With the checkpoint gone, a rejection cannot have been about one, and nothing is reset.
	if _, err = store.ResetProjection(ctx, again, core.RebuildRejectedCheckpoint); !errors.Is(err, core.ErrNoCheckpoint) {
		t.Fatal(err)
	}
	// A readable checkpoint leaves a text start that a rejected checkpoint falls back to.
	if compactionHistory, err = store.CompactionHistory(ctx, again, true); err != nil {
		t.Fatal(err)
	}
	if again.RequestID, _, err = store.BeginRequestAttempt(ctx, again, 1); err != nil {
		t.Fatal(err)
	}
	compacted.Text = "compacted start"
	readable, _, err := store.CompactEpoch(ctx, again, compacted, compactionHistory.Boundary, checkpointTurn)
	if err != nil {
		t.Fatal(err)
	}
	dropped, err := store.ResetProjection(ctx, readable, core.RebuildRejectedCheckpoint)
	if err != nil {
		t.Fatal(err)
	}
	if segments, err = store.Projection(ctx, dropped); err != nil || len(segments) != 3 || strings.Contains(string(segments[2].JSON), "compaction") || !strings.Contains(string(segments[2].JSON), "compacted start") {
		t.Fatal("a rejected checkpoint must not be replayed", segments, err)
	}
	var cause string
	if err = store.DB.QueryRow(`SELECT json_extract(payload_json,'$.cause') FROM events WHERE kind='projection_reset' ORDER BY id DESC LIMIT 1`).Scan(&cause); err != nil || cause != core.RebuildRejectedCheckpoint {
		t.Fatal(cause, err)
	}
}
