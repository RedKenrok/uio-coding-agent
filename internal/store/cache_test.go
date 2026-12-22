package store

import (
	"context"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
)

// fakePolicy matches the cache policy of the scripted fake model.
var fakePolicy = core.CachePolicy{MinTokens: 1024, LifetimeMS: 300000}

// cacheTurn records one completed request of run that reported input tokens, read of them from the prompt cache, and returns the reason and cause the store derived.
func cacheTurn(t *testing.T, store *Store, run core.Run, input, read int64) (string, string) {
	t.Helper()
	ctx := context.Background()
	id, _, err := store.BeginRequestAttempt(ctx, run, 1)
	if err != nil {
		t.Fatal(err)
	}
	run.RequestID = id
	run.Cache = fakePolicy
	turn := chatTurn("answer", nil)
	output := int64(5)
	turn.Usage = core.ReportedUsage(&input, &output)
	if read >= 0 {
		turn.Usage.Cached = &read
	}
	recorded, err := store.Assistant(ctx, run, turn)
	if err != nil {
		t.Fatal(err)
	}
	return recorded.CacheMiss, recorded.RebuildCause
}

// want fails the test unless the derived cache miss reason and cause are the expected ones.
func want(t *testing.T, gotReason, gotCause, reason, cause string) {
	t.Helper()
	if gotReason != reason || gotCause != cause {
		t.Fatalf("got %q (%q), want %q (%q)", gotReason, gotCause, reason, cause)
	}
}

// next finishes run and admits another message to the same conversation, with the given tool access and replay fingerprint.
func next(t *testing.T, store *Store, run core.Run, tools bool, fingerprint string) core.Run {
	t.Helper()
	ctx := context.Background()
	if err := store.Finish(ctx, run, finish(core.StatusCompleted, "", false, true)); err != nil {
		t.Fatal(err)
	}
	owner, _ := procinfo.Self()
	admitted, _, err := store.Acquire(ctx, run.Conversation, owner)
	if err != nil {
		t.Fatal(err)
	}
	admission := chat(admitted)
	admission.ReplayFingerprint = fingerprint
	admitted, err = store.Admit(ctx, admission, owner, Message{Instruction: "next", Text: "next", Cwd: run.WorkDir}, tools)
	if err != nil {
		t.Fatal(err)
	}
	return admitted
}

// TestCacheMissReasonsFromStoredRequests walks one conversation through the cache miss reasons: first request, hit, expiry, unexplained miss, unknown usage, unchanged epoch after revoking tool access, rebuild after an endpoint change, rejected reasoning and an interrupted response, which keeps the epoch.
func TestCacheMissReasonsFromStoredRequests(t *testing.T) {
	clock := int64(1_000_000)
	previous := now
	now = func() int64 { return clock }
	t.Cleanup(func() { now = previous })

	store, _, run := setup(t)
	reason, cause := cacheTurn(t, store, run, 2000, 0)
	want(t, reason, cause, core.MissFirst, "")
	reason, cause = cacheTurn(t, store, run, 2500, 1950)
	want(t, reason, cause, "", "")
	clock += fakePolicy.LifetimeMS + 1
	reason, cause = cacheTurn(t, store, run, 2600, 0)
	want(t, reason, cause, core.MissExpired, "")
	reason, cause = cacheTurn(t, store, run, 2700, 0)
	want(t, reason, cause, core.MissUnexplained, "")
	reason, cause = cacheTurn(t, store, run, 2800, -1)
	want(t, reason, cause, core.MissUnknown, "")

	// Revoking tool access appends a notice to the same epoch, so the cache keeps reading.
	epoch := run.Epoch
	run = next(t, store, run, false, "")
	if run.Epoch != epoch {
		t.Fatal("tool access started a new epoch")
	}
	reason, cause = cacheTurn(t, store, run, 2900, 2800)
	want(t, reason, cause, "", "")

	run = next(t, store, run, true, "other endpoint")
	reason, cause = cacheTurn(t, store, run, 3000, 0)
	want(t, reason, cause, core.MissRebuilt, core.RebuildEndpoint)

	run, err := store.ResetProjection(context.Background(), run, core.RebuildRejectedReasoning)
	if err != nil {
		t.Fatal(err)
	}
	reason, cause = cacheTurn(t, store, run, 3100, 0)
	want(t, reason, cause, core.MissRebuilt, core.RebuildRejectedReasoning)

	// The next prompt appends after an interrupted response, so the cache keeps reading.
	if err = store.Partial(context.Background(), run, "partial"); err != nil {
		t.Fatal(err)
	}
	epoch = run.Epoch
	run = next(t, store, run, false, "other endpoint")
	if run.Epoch != epoch {
		t.Fatal("an interrupted response started a new epoch")
	}
	reason, cause = cacheTurn(t, store, run, 3300, 3100)
	want(t, reason, cause, "", "")
}

// TestCacheMissComparesTheSameSchema protects the schema reason: providers cache the structured output field with the prefix, so a request is compared only with earlier requests that sent the same field, and one without such a request reports the schema as its reason instead of an unexplained miss.
func TestCacheMissComparesTheSameSchema(t *testing.T) {
	store, _, run := setup(t)
	reason, cause := cacheTurn(t, store, run, 2000, 0)
	want(t, reason, cause, core.MissFirst, "")
	run.OutputSchema = "first schema"
	reason, cause = cacheTurn(t, store, run, 2500, 0)
	want(t, reason, cause, core.MissSchema, "")
	reason, cause = cacheTurn(t, store, run, 2600, 2500)
	want(t, reason, cause, "", "")
	// Without a schema, the request reads what the last request without one cached.
	run.OutputSchema = ""
	reason, cause = cacheTurn(t, store, run, 2700, 2000)
	want(t, reason, cause, "", "")
	run.OutputSchema = "second schema"
	reason, cause = cacheTurn(t, store, run, 2800, 0)
	want(t, reason, cause, core.MissSchema, "")
}

// TestWarmHistoryFollowsTheReplayContract protects what a native --schema run weighs before it gives up the cache: the latest completed turn request with its input and schema field, and nothing when the next admission would rebuild the history for another endpoint.
func TestWarmHistoryFollowsTheReplayContract(t *testing.T) {
	store, _, run := setup(t)
	ctx := context.Background()
	admission := chat(run)
	if warm, err := store.WarmHistory(ctx, run.Conversation, admission); err != nil || warm != nil {
		t.Fatal("history without requests", warm, err)
	}
	cacheTurn(t, store, run, 2000, 0)
	run.OutputSchema = "schema"
	cacheTurn(t, store, run, 2500, 0)
	warm, err := store.WarmHistory(ctx, run.Conversation, admission)
	if err != nil || warm == nil || warm.Input != 2500 || warm.OutputSchema != "schema" {
		t.Fatalf("%+v %v", warm, err)
	}
	admission.ReplayFingerprint = "other endpoint"
	if warm, err = store.WarmHistory(ctx, run.Conversation, admission); err != nil || warm != nil {
		t.Fatal("another endpoint reads no cache", warm, err)
	}
}

// TestCacheMissBelowMinimum protects against false alarms: a request shorter than the provider's minimum cacheable size reports that, not an unexplained miss.
func TestCacheMissBelowMinimum(t *testing.T) {
	store, _, run := setup(t)
	reason, cause := cacheTurn(t, store, run, 600, 0)
	want(t, reason, cause, core.MissFirst, "")
	reason, cause = cacheTurn(t, store, run, 900, 0)
	want(t, reason, cause, core.MissBelowMinimum, "")
}

// A fork shares its parent's cache key, so its first request is compared with the parent request at the fork point, not with a longer request the parent sent afterwards.
func TestCacheMissForkComparesSharedPrefix(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	reason, cause := cacheTurn(t, store, run, 2000, 0)
	want(t, reason, cause, core.MissFirst, "")
	if err := store.Finish(ctx, run, finish(core.StatusCompleted, "", false, true)); err != nil {
		t.Fatal(err)
	}
	owner, _ := procinfo.Self()
	parent, _, err := store.Acquire(ctx, conversation.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := store.Fork(ctx, parent, procinfo.Route{Key: "test"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	parent, err = store.Admit(ctx, chat(parent), owner, Message{Instruction: "more", Text: "more", Cwd: run.WorkDir}, true)
	if err != nil {
		t.Fatal(err)
	}
	reason, cause = cacheTurn(t, store, parent, 5000, 2000)
	want(t, reason, cause, "", "")

	child, _, err := store.Acquire(ctx, fork.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	child, err = store.Admit(ctx, chat(child), owner, Message{Instruction: "child", Text: "child", Cwd: run.WorkDir}, true)
	if err != nil {
		t.Fatal(err)
	}
	reason, cause = cacheTurn(t, store, child, 2600, 2000)
	want(t, reason, cause, "", "")
	reason, cause = cacheTurn(t, store, child, 2700, 0)
	want(t, reason, cause, core.MissUnexplained, "")
}

// A fork whose first admission rebuilds its epoch reports the rebuild like any other conversation. It has no request of its own yet, so its first request is compared with the parent request at the fork point: reading that prefix again is a hit, and reading less is a miss caused by the rebuild.
func TestCacheMissForkRebuiltOnFirstAdmission(t *testing.T) {
	store, conversation, run := setup(t)
	ctx := context.Background()
	cacheTurn(t, store, run, 2000, 0)
	if err := store.Finish(ctx, run, finish(core.StatusCompleted, "", false, true)); err != nil {
		t.Fatal(err)
	}
	owner, _ := procinfo.Self()
	for _, test := range []struct {
		read   int64
		reason string
		cause  string
	}{
		{0, core.MissRebuilt, core.RebuildEndpoint},
		{2000, "", ""},
	} {
		parent, _, err := store.Acquire(ctx, conversation.ID, owner)
		if err != nil {
			t.Fatal(err)
		}
		fork, err := store.Fork(ctx, parent, procinfo.Route{Key: "test"}, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if err = store.Release(ctx, parent); err != nil {
			t.Fatal(err)
		}
		child, _, err := store.Acquire(ctx, fork.ID, owner)
		if err != nil {
			t.Fatal(err)
		}
		admission := chat(child)
		admission.ReplayFingerprint = "other endpoint"
		if child, err = store.Admit(ctx, admission, owner, Message{Instruction: "child", Text: "child", Cwd: run.WorkDir}, true); err != nil {
			t.Fatal(err)
		}
		reason, cause := cacheTurn(t, store, child, 2600, test.read)
		want(t, reason, cause, test.reason, test.cause)
	}
}
