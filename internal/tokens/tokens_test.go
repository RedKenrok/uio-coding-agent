package tokens

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// corpus returns every captured fixture of tools/tokencount as the Bash tool cleans it, by file name.
func corpus(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob("../../tools/tokencount/testdata/corpus/*.out")
	if err != nil || len(files) == 0 {
		t.Fatal("no corpus fixtures", err)
	}
	texts := map[string]string{}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		texts[filepath.Base(file)] = textutil.Clean(string(raw))
	}
	return texts
}

// TestClaudeEstimateOnCorpus protects the documented error bound of the estimate: within a fifth of the count Anthropic's endpoint returned for every corpus fixture. The counts come from the cache tools/tokencount keeps, so the test needs no network.
func TestClaudeEstimateOnCorpus(t *testing.T) {
	content, err := os.ReadFile("../../tools/tokencount/testdata/claude-counts.json")
	if err != nil {
		t.Fatal(err)
	}
	cached := map[string]int{}
	if err = json.Unmarshal(content, &cached); err != nil {
		t.Fatal(err)
	}
	lookup := func(text string) (int, bool) {
		sum := sha256.Sum256([]byte(text))
		count, ok := cached["claude-sonnet-5-5:"+hex.EncodeToString(sum[:])]
		return count, ok
	}
	// The endpoint counts a whole request; a one-character message measures the wrapper around the text.
	overhead, ok := lookup(".")
	if !ok {
		t.Fatal("no cached count of the request wrapper")
	}
	checked := 0
	for name, text := range corpus(t) {
		exact, ok := lookup(text)
		if !ok {
			continue
		}
		exact -= overhead
		checked++
		for _, family := range []Family{Claude, Generic} {
			if got := Count(family, text); got < exact*4/5 || got > exact*6/5 {
				t.Errorf("%s %s: estimate %d, count %d", family, name, got, exact)
			}
		}
	}
	if checked < 10 {
		t.Fatal("too few fixtures with a cached Claude count:", checked)
	}
}

// TestO200kIsExact protects that the o200k family counts with the codec itself, and that its profile covers the whole text.
func TestO200kIsExact(t *testing.T) {
	for name, text := range corpus(t) {
		exact, err := encoder().Count(text)
		if err != nil {
			t.Fatal(err)
		}
		profile := Measure(O200k, text)
		if Count(O200k, text) != exact || profile.Total() != exact || profile.Prefix(exact) != len(text) || profile.Suffix(exact) != 0 {
			t.Errorf("%s: count %d, profile %d", name, exact, profile.Total())
		}
	}
	if !Within(O200k, "abc", 3) || Within(O200k, strings.Repeat("word ", 100), 50) {
		t.Fatal("Within disagrees with the count")
	}
}

// TestPrefixAndSuffix protects the cut positions: the prefix and suffix each cost at most the budget, and one more piece would exceed it.
func TestPrefixAndSuffix(t *testing.T) {
	text := strings.Repeat("go test ./internal/... 1234567 passed\nERROR é漢 😀\n", 200)
	for _, family := range []Family{O200k, Claude} {
		profile := Measure(family, text)
		for _, budget := range []int{0, 1, 10, 100, 1000} {
			head, tail := profile.Prefix(budget), profile.Suffix(budget)
			if Count(family, text[:head]) > budget+1 || Count(family, text[tail:]) > budget+1 {
				t.Errorf("%s %d: prefix %d tokens, suffix %d tokens", family, budget, Count(family, text[:head]), Count(family, text[tail:]))
			}
			// The positions must be as far as the budget allows, give or take the token where pieces join.
			if budget >= 10 && (Count(family, text[:head]) < budget-4 || Count(family, text[tail:]) < budget-4) {
				t.Errorf("%s %d: prefix %d tokens, suffix %d tokens leave budget unused", family, budget, Count(family, text[:head]), Count(family, text[tail:]))
			}
		}
		if between := profile.Between(0, len(text)); between != profile.Total() {
			t.Error(family, between, profile.Total())
		}
	}
	if Count(Claude, "") != 0 || Measure(Claude, "").Total() != 0 || Measure(O200k, "").Suffix(5) != 0 {
		t.Fatal("empty text must cost nothing")
	}
}
