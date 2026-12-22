package textutil

import (
	"testing"
)

// TestClean protects the sanitizing rules for invalid UTF-8, CSI and string escape sequences, truncated sequences and control characters, and that cleaning twice gives the same result as cleaning once.
func TestClean(t *testing.T) {
	for _, testCase := range []struct {
		input string
		want  string
	}{{"\xff\xfe\x1b[31mred\x1b[0m", "\ufffdred"}, {"\x1b]0;title\aanswer\r\x00\x7f\n\t", "answer\n\t"}, {"\x1bPpayload\x1b\\safe", "safe"}, {"\x1b[999", ""}} {
		if got := Clean(testCase.input); got != testCase.want {
			t.Errorf("%q want %q", got, testCase.want)
		}
		if Clean(Clean(testCase.input)) != Clean(testCase.input) {
			t.Fatal("not idempotent")
		}
	}
}
