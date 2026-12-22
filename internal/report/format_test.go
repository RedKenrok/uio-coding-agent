package report

import (
	"testing"
	"time"
)

// TestCompactCountAndDigits protects the number formats of the tables: compact counts for context windows and grouped digits for token totals.
func TestCompactCountAndDigits(t *testing.T) {
	for count, want := range map[int64]string{999: "999", 262144: "262K", 1000000: "1M", 1050000: "1.05M", 1500000: "1.5M"} {
		if got := CompactCount(count); got != want {
			t.Errorf("%d: %s", count, got)
		}
	}
	for number, want := range map[int64]string{0: "0", 999: "999", 1234: "1,234", 1234567: "1,234,567"} {
		if got := groupDigits(number); got != want {
			t.Errorf("%d: %s", number, got)
		}
	}
}

// TestShortIDsStayUnambiguous protects the rule that a short ID is at least 6 characters and grows only as far as needed to tell similar IDs apart.
func TestShortIDsStayUnambiguous(t *testing.T) {
	ids := []string{"k3v9qa2bxw7d", "k3v9qa2bzz1p", "m8c2txr4h0ne"}
	short := shortIDs(ids)
	if short[ids[0]] != "k3v9qa2bx" || short[ids[1]] != "k3v9qa2bz" || short[ids[2]] != "m8c2tx" {
		t.Fatal(short)
	}
}

// TestAgo protects the wording of relative times in listings.
func TestAgo(t *testing.T) {
	now := time.UnixMilli(10_000_000_000)
	for offset, want := range map[time.Duration]string{10 * time.Second: "just now", 5 * time.Minute: "5 min ago", 3 * time.Hour: "3 h ago", 30 * time.Hour: "yesterday", 72 * time.Hour: "3 days ago"} {
		if got := Ago(now.Add(-offset).UnixMilli(), now); got != want {
			t.Errorf("%v: %s", offset, got)
		}
	}
}

// TestTableAlignsWideText protects column alignment by display width, so wide characters do not shift the columns.
func TestTableAlignsWideText(t *testing.T) {
	lines := Table([][]string{{"界界", "a"}, {"b", "c"}})
	if lines[0] != "界界  a" || lines[1] != "b     c" {
		t.Fatalf("%q", lines)
	}
}
