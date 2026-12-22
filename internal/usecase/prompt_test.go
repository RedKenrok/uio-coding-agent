package usecase

import (
	"context"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/creack/pty"
)

// TestStatusLineOnlyForTopLevelRuns protects the rule that a subagent's output, which the parent run reads, never gets the live status line, even when it was given a terminal that would otherwise qualify.
func TestStatusLineOnlyForTopLevelRuns(t *testing.T) {
	t.Setenv("TERM", "xterm")
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = master.Close(); _ = slave.Close() }()
	if err = pty.Setsize(master, &pty.Winsize{Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	for _, parent := range []*store.Parent{nil, {}} {
		dependencies := Dependencies{Presentation: output.NewPresentation("plain", slave, slave, true), Parent: parent}
		answer := dependencies.Presentation.NewAnswer(context.Background(), answerOptions(dependencies, config.Defaults()))
		live := dependencies.Presentation.LiveActivity()
		answer.Close()
		if live != (parent == nil) {
			t.Fatalf("subagent=%v live status line=%v", parent != nil, live)
		}
	}
}

// TestSchemaCacheLoss protects when a native --schema run sends its schema in the message instead: only when the history it would make the provider read again is still cached, was cached without the same schema field, and costs clearly more than the schema text.
func TestSchemaCacheLoss(t *testing.T) {
	policy := core.CachePolicy{MinTokens: 1024, LifetimeMS: 300000}
	input, cacheRead := 2.0, 2.0
	noDiscount := config.Capability{InputPrice: &input, CachePrice: &cacheRead}
	warm := func(tokens, startedAtMS int64, outputSchema string) *store.WarmHistory {
		return &store.WarmHistory{Input: tokens, StartedAtMS: startedAtMS, OutputSchema: outputSchema}
	}
	for _, testCase := range []struct {
		name       string
		warm       *store.WarmHistory
		capability config.Capability
		want       int64
	}{
		{"no earlier request", nil, config.Capability{}, 0},
		{"warm long history", warm(50000, 0, ""), config.Capability{}, 50000},
		{"same schema field", warm(50000, 0, "hash"), config.Capability{}, 0},
		{"expired cache", warm(50000, -policy.LifetimeMS-1, ""), config.Capability{}, 0},
		{"below the cache minimum", warm(1000, 0, ""), config.Capability{}, 0},
		{"small next to the schema", warm(1500, 0, ""), config.Capability{}, 0},
		{"no cache discount", warm(50000, 0, ""), noDiscount, 0},
	} {
		if got := schemaCacheLoss(testCase.warm, testCase.capability, policy, "hash", 200, 0); got != testCase.want {
			t.Errorf("%s: got %d, want %d", testCase.name, got, testCase.want)
		}
	}
	// A record without a lifetime, such as the ChatGPT subscription's, counts its cache as gone after the shortest documented lifetime.
	unknown := core.CachePolicy{}
	if got := schemaCacheLoss(warm(50000, -unknownCacheLifetimeMS+1000, ""), config.Capability{}, unknown, "hash", 200, 0); got != 50000 {
		t.Error("recent history without a known lifetime", got)
	}
	if got := schemaCacheLoss(warm(50000, -unknownCacheLifetimeMS-1, ""), config.Capability{}, unknown, "hash", 200, 0); got != 0 {
		t.Error("old history without a known lifetime", got)
	}
}
