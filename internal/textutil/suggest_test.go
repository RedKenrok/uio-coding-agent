package textutil

import "testing"

// TestNearest protects the typo suggestions: a missing, extra or swapped letter finds the intended word, and an unrelated word finds nothing rather than a misleading guess.
func TestNearest(t *testing.T) {
	candidates := []string{"limits.max_steps", "max_steps", "status", "settings", "exit-codes"}
	for word, want := range map[string]string{
		"max_step":     "max_steps",
		"stauts":       "status",
		"setings":      "settings",
		"exit-code":    "exit-codes",
		"Status":       "status",
		"compaction":   "",
		"x":            "",
		"limits.max_s": "",
	} {
		if got := Nearest(word, candidates); got != want {
			t.Errorf("Nearest(%q) = %q, want %q", word, got, want)
		}
	}
}
