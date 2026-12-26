package e2e

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestProviderFailureEndings protects how a provider failure ends a run: the exit code, the --json status and cause, and the stored run row agree, a failure a retry can fix is told apart from refused access, each retry is announced, and refused access names the setting of the key.
func TestProviderFailureEndings(t *testing.T) {
	for _, testCase := range []struct {
		status int
		code   int
		cause  string
	}{
		{401, 10, "provider.auth"},
		{429, 9, "provider.rate_limit"},
	} {
		fixture := setup(t)
		fakeProvider := newRecorder(t, "")
		fakeProvider.status = testCase.status
		fakeProvider.configure(fixture, "")
		stdout, stderr := fixture.runReal(testCase.code, "--tools=off", "--json", "hello")
		var envelope struct {
			Status  string  `json:"status"`
			Cause   string  `json:"cause"`
			Message *string `json:"message"`
		}
		if err := json.Unmarshal([]byte(stdout), &envelope); err != nil || envelope.Status != "failed" || envelope.Cause != testCase.cause || envelope.Message == nil {
			t.Fatal(testCase.status, err, stdout)
		}
		if stored := runStatus(fixture); stored != "failed/"+testCase.cause {
			t.Fatal(testCase.status, stored)
		}
		// A rate limit is retried with a line for each retry; refused access names the setting that chooses the key.
		want := []string{"api_key_env"}
		if testCase.status == 429 {
			want = []string{"rate limited by the provider; retrying in", "(attempt 2 of 3)", "(attempt 3 of 3)"}
		}
		for _, text := range want {
			if !strings.Contains(stderr+*envelope.Message, text) {
				t.Fatal(testCase.status, "missing", text, stderr, *envelope.Message)
			}
		}
	}
}
