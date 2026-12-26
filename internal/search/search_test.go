package search

import (
	"slices"
	"strings"
	"testing"
)

// TestParse covers how a query splits into terms: words, quoted phrases, case and the errors a user can make.
func TestParse(t *testing.T) {
	for _, test := range []struct {
		query string
		terms []string
		fails bool
	}{
		{query: "Rate limit", terms: []string{"rate", "limit"}},
		{query: `"rate  limit" retry`, terms: []string{"rate limit", "retry"}},
		{query: `retry"rate limit"`, terms: []string{"retry", "rate limit"}},
		{query: `""`, fails: true},
		{query: "   ", fails: true},
		{query: `"rate limit`, fails: true},
	} {
		query, err := Parse(test.query)
		if (err != nil) != test.fails {
			t.Fatalf("%q: %v", test.query, err)
		}
		if !test.fails && !slices.Equal(query.terms, test.terms) {
			t.Fatalf("%q: %q, want %q", test.query, query.terms, test.terms)
		}
	}
}

// TestFind checks that every term must appear, without case, and that the earliest term is the one reported.
func TestFind(t *testing.T) {
	query, err := Parse(`limit "Rate"`)
	if err != nil {
		t.Fatal(err)
	}
	text := "We hit the RATE LIMIT again"
	start, end, found := query.Find(text)
	if !found || text[start:end] != "RATE" {
		t.Fatal(start, end, found)
	}
	if _, _, found = query.Find("only the rate"); found {
		t.Fatal("a message without every term matched")
	}
	phrase, err := Parse(`"rate limit"`)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, found = phrase.Find("the limit of the rate"); found {
		t.Fatal("a phrase matched words in another order")
	}
	// A line break or an indentation between the words counts as one space, and the range covers it.
	for _, text = range []string{"the Rate\n  Limit is low", "rate of a rate\t\nlimit", string(rune(0x212A)) + ": rate\nlimit"} {
		start, end, found = phrase.Find(text)
		if !found || !strings.EqualFold(strings.Join(strings.Fields(text[start:end]), " "), "rate limit") {
			t.Fatal(text, start, end, found)
		}
	}
	if _, _, found = phrase.Find("ratelimit"); found {
		t.Fatal("a phrase matched words without white space between them")
	}
	// The Kelvin sign lowers to a one-byte k, so offsets in the lowered text would not fit the original.
	kilo, err := Parse("kilo")
	if err != nil {
		t.Fatal(err)
	}
	text = string(rune(0x212A)) + "elvin, then KILO"
	start, end, found = kilo.Find(text)
	if !found || text[start:end] != "KILO" {
		t.Fatal(start, end, found)
	}
}

// TestCut checks the excerpt keeps the match whole, flattens line breaks and marks both cuts.
func TestCut(t *testing.T) {
	text := "First line of a long message that goes on.\nThen the rate limit hit, and the retry loop kept going for a long while after that."
	query, err := Parse("rate")
	if err != nil {
		t.Fatal(err)
	}
	start, end, _ := query.Find(text)
	excerpt := Cut(text, start, end, 60)
	if excerpt.Match != "rate" || excerpt.Before != "…that goes on. Then the " || excerpt.After != " limit hit, and the retry loop…" {
		t.Fatalf("%#v", excerpt)
	}
	if excerpt = Cut("rate", 0, 4, 60); excerpt != (Excerpt{Match: "rate"}) {
		t.Fatalf("%#v", excerpt)
	}
}
