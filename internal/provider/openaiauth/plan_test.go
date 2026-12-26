package openaiauth

import (
	"errors"
	"strings"
	"testing"
)

// TestPlanFailure protects the mapping of plan usage error codes: codes that need the user stop with their own cause and identifiers, codes a retry can fix return nil so the shared retry handles them, and a request ID that is not an identifier is left out of the message.
func TestPlanFailure(t *testing.T) {
	for code, cause := range map[string]error{
		"subscription_sharing_usage_limit_exceeded": ErrPlanUsageLimit,
		"subscription_sharing_user_not_eligible":    ErrPlanNotEligible,
		"subscription_sharing_invalid_user":         ErrNotSignedIn,
	} {
		if err := PlanFailure(400, code, "req_1", ""); !errors.Is(err, cause) || !strings.Contains(err.Error(), code) {
			t.Errorf("%s: %v", code, err)
		}
	}
	for _, code := range []string{"subscription_sharing_usage_unavailable", "subscription_sharing_user_unavailable", "rate_limit_exceeded", ""} {
		if err := PlanFailure(503, code, "", ""); err != nil {
			t.Errorf("%s: %v", code, err)
		}
	}
	err := PlanFailure(400, "subscription_sharing_unsupported_capability", "bad id\n", "Remove unsupported\n input items.")
	if redacted := PlanFailure(400, "subscription_sharing_unsupported_capability", "", "Refused sk-proj-abcdefghijklmnopqrstuvwxyz0123456789 and current-access-token", "current-access-token"); strings.Contains(redacted.Error(), "abcdefghij") || strings.Contains(redacted.Error(), "current-access-token") {
		t.Fatal("the message repeats a credential:", redacted)
	}
	if err == nil || !strings.Contains(err.Error(), "Remove unsupported input items.") || strings.Contains(err.Error(), "bad id") {
		t.Fatal(err)
	}
}
