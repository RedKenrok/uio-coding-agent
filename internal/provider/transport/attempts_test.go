package transport

import "testing"

// TestErrorUsageDoesNotUndercountExcludedCounters protects the rule that usage from an error response is only known when every counter the input total excludes is present and zero, since otherwise the input would undercount metered work.
func TestErrorUsageDoesNotUndercountExcludedCounters(t *testing.T) {
	fields := UsageFields{Input: "input", Output: "output", Excluded: []string{"read", "write"}}
	for _, testCase := range []struct {
		body  string
		known bool
	}{
		{`{"usage":{"input":10,"output":2}}`, false},
		{`{"usage":{"input":10,"output":2,"read":7,"write":0}}`, false},
		{`{"usage":{"input":10,"output":2,"read":0,"write":0}}`, true},
	} {
		usage := errorUsage([]byte(testCase.body), fields)
		if usage.Known() != testCase.known {
			t.Fatal(testCase.body, usage)
		}
		if testCase.known && (usage.Input != 10 || usage.Output != 2) {
			t.Fatal(usage)
		}
	}
	if errorUsage([]byte(`{"usage":{"input":10,"output":2}}`), UsageFields{}).Known() {
		t.Fatal("usage known without field names")
	}
}
