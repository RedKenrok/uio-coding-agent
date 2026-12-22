package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// TestUsageAbsenceAndZero protects the difference between a counter that was reported as zero and one that was absent, through a JSON round trip.
func TestUsageAbsenceAndZero(t *testing.T) {
	for _, encodedUsage := range []string{`{}`, `{"input_tokens":null,"output_tokens":0}`, `{"input_tokens":0,"output_tokens":0}`} {
		var usage Usage
		if err := json.Unmarshal([]byte(encodedUsage), &usage); err != nil {
			t.Fatal(err)
		}
		known := strings.Contains(encodedUsage, `"input_tokens":0`)
		if usage.Known() != known {
			t.Fatal(encodedUsage, usage)
		}
		encoded, err := json.Marshal(usage)
		if err != nil {
			t.Fatal(err)
		}
		var again Usage
		if err := json.Unmarshal(encoded, &again); err != nil {
			t.Fatal(err)
		}
		if again.Known() != known {
			t.Fatal(string(encoded), again)
		}
	}
}

// unmeteredProvider answers with a tool call but no usage counters.
type unmeteredProvider struct{}

// Next answers with unknown usage and a call the run must not execute.
func (unmeteredProvider) Next(context.Context, Request, func(string)) (Turn, error) {
	return Turn{Usage: ReportedUsage(nil, nil), Calls: []Call{{ID: "unsafe"}}}, nil
}

// TestMissingRequiredUsageStopsBeforeTools protects against running tools for a turn whose cost is unknown, when the run requires usage.
func TestMissingRequiredUsageStopsBeforeTools(t *testing.T) {
	store := &budgetStore{}
	loop := Loop{Store: store, Provider: unmeteredProvider{}, Pause: func(context.Context, string) error { return nil }}
	code, err := runCode(withSteps(loop, 1), context.Background(), Run{})
	if code != ExitFailure || err == nil || !store.finished {
		t.Fatal(code, err, store.finished)
	}
}

// TestMissReason protects the explanation of cache misses: each case names the evidence (counters, previous request, policy) and the reason it must produce.
func TestMissReason(t *testing.T) {
	usage := func(input, read int64) Usage {
		reported := ReportedUsage(&input, &input)
		reported.Cached = &read
		return reported
	}
	policy := CachePolicy{MinTokens: 1024, LifetimeMS: 300000}
	earlier := func(input, gap int64) *PreviousRequest { return &PreviousRequest{Usage: usage(input, 0), GapMS: gap} }
	for _, testCase := range []struct {
		name     string
		usage    Usage
		policy   CachePolicy
		previous *PreviousRequest
		rebuilt  bool
		want     string
	}{
		{"no counters", ReportedUsage(new(int64), nil), policy, nil, false, MissUnknown},
		{"first", usage(2000, 0), policy, nil, false, MissFirst},
		{"first fully cached elsewhere", usage(2000, 1950), policy, nil, false, ""},
		{"rebuilt", usage(2000, 0), policy, nil, true, MissRebuilt},
		{"rebuilt short of its predecessor", usage(3000, 1000), policy, earlier(2000, 0), true, MissRebuilt},
		{"rebuilt with the same bytes", usage(3000, 1990), policy, earlier(2000, 0), true, ""},
		{"hit within tolerance", usage(3000, 1900), policy, earlier(2000, 0), false, ""},
		{"hit one block below the rounded-down predecessor", usage(11140, 10880), CachePolicy{}, earlier(11119, 0), false, ""},
		{"more than two blocks short", usage(11140, 10752), CachePolicy{}, earlier(11119, 0), false, MissUnknown},
		{"previous input unknown", usage(3000, 0), policy, &PreviousRequest{Usage: ReportedUsage(nil, nil)}, false, MissUnknown},
		{"below minimum", usage(1100, 0), policy, earlier(1000, 0), false, MissBelowMinimum},
		{"minimum unknown", usage(3000, 0), CachePolicy{LifetimeMS: 300000}, earlier(2000, 0), false, MissUnknown},
		{"expired", usage(3000, 0), policy, earlier(2000, 300001), false, MissExpired},
		{"lifetime unknown", usage(3000, 0), CachePolicy{MinTokens: 1024}, earlier(2000, 300001), false, MissUnknown},
		{"unexplained", usage(3000, 1000), policy, earlier(2000, 1000), false, MissUnexplained},
	} {
		if got := MissReason(testCase.usage, testCase.policy, testCase.previous, testCase.rebuilt); got != testCase.want {
			t.Errorf("%s: got %q, want %q", testCase.name, got, testCase.want)
		}
	}
}
