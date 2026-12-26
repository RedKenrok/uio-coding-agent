// Package search matches the query of "uio search" against the text of stored messages and cuts the excerpt that shows where it matched.
package search

import (
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// Query is a parsed search: terms that must all appear in one message, compared without case. A term is a single word, or a quoted phrase whose words must appear together in that order.
type Query struct {
	terms []string
}

// Parse reads a query. Words are separated by white space, and a pair of double quotes keeps a phrase together, so 'rate limit' needs both words somewhere while '"rate limit"' needs them side by side.
func Parse(text string) (Query, error) {
	var query Query
	var current strings.Builder
	quoted := false
	add := func() {
		// White space inside a phrase is collapsed. A space in a term matches any run of white space in a message.
		term := strings.ToLower(strings.Join(strings.Fields(current.String()), " "))
		if term != "" {
			query.terms = append(query.terms, term)
		}
		current.Reset()
	}
	for _, character := range text {
		switch {
		case character == '"':
			add()
			quoted = !quoted
		case unicode.IsSpace(character) && !quoted:
			add()
		default:
			current.WriteRune(character)
		}
	}
	if quoted {
		return Query{}, errors.New("the query has an unclosed quote")
	}
	add()
	if len(query.terms) == 0 {
		return Query{}, errors.New("search needs at least one word")
	}
	return query, nil
}

// Find reports whether every term appears in text, and where the earliest occurrence of any term is, as byte offsets into text. The earliest occurrence is what the excerpt shows, because it is where a reader starts reading.
func (query Query) Find(text string) (start, end int, found bool) {
	lower := strings.ToLower(text)
	// Lowering keeps the byte length of almost all text, and then an offset in lower is the same offset in text. A few characters, such as the Kelvin sign, lower to a different length, and only then is the slower rune by rune search needed.
	sameLength := len(lower) == len(text)
	start = -1
	for _, term := range query.terms {
		var termStart, termEnd int
		if word, _, phrase := strings.Cut(term, " "); sameLength && phrase {
			termStart, termEnd = indexPhrase(text, lower, word, term)
		} else if sameLength {
			termStart = strings.Index(lower, term)
			termEnd = termStart + len(term)
		} else {
			termStart, termEnd = indexFold(text, term)
		}
		if termStart < 0 {
			return 0, 0, false
		}
		if start < 0 || termStart < start {
			start, end = termStart, termEnd
		}
	}
	return start, end, true
}

// indexPhrase finds a term of several words in text. lower is text in lower case with the same offsets, in which the first word of the term is found quickly. It returns the byte range in text, or -1 when term does not appear.
func indexPhrase(text, lower, word, term string) (int, int) {
	for offset := 0; ; {
		found := strings.Index(lower[offset:], word)
		if found < 0 {
			return -1, -1
		}
		start := offset + found
		if length, ok := prefixFold(text[start:], term); ok {
			return start, start + length
		}
		offset = start + 1
	}
}

// indexFold finds term, which is already lower case, in text without regard to case. It returns the byte range in text, or -1 when term does not appear.
func indexFold(text, term string) (int, int) {
	for start := 0; start < len(text); {
		if end, ok := prefixFold(text[start:], term); ok {
			return start, start + end
		}
		_, size := utf8.DecodeRuneInString(text[start:])
		start += size
	}
	return -1, -1
}

// prefixFold reports whether text starts with term without regard to case, and how many bytes of text the match covers. A space in term covers a whole run of white space.
func prefixFold(text, term string) (int, bool) {
	position := 0
	for _, want := range term {
		if position >= len(text) {
			return 0, false
		}
		got, size := utf8.DecodeRuneInString(text[position:])
		if want == ' ' {
			rest := strings.TrimLeftFunc(text[position:], unicode.IsSpace)
			if len(rest) == len(text)-position {
				return 0, false
			}
			position = len(text) - len(rest)
			continue
		}
		if unicode.ToLower(got) != want {
			return 0, false
		}
		position += size
	}
	return position, true
}

// Excerpt is one line of a message around a match: the text before it, the matched text and the text after it. Line breaks and runs of white space are shown as single spaces, and an ellipsis marks text that was cut off.
type Excerpt struct {
	Before string `json:"before"`
	Match  string `json:"match"`
	After  string `json:"after"`
}

// excerptBefore is how many terminal cells of context the excerpt keeps before the match, so the match stays near the start of the line where the eye finds it.
const excerptBefore = 30

// Cut makes the excerpt of text around the byte range start to end that fits in width terminal cells.
func Cut(text string, start, end, width int) Excerpt {
	before := flatten(text[:start])
	after := flatten(text[end:])
	// The match keeps the space next to it when the message has one, so the words do not run together after flattening.
	if before != "" && unicode.IsSpace(lastRune(text[:start])) {
		before += " "
	}
	if after != "" && unicode.IsSpace(firstRune(text[end:])) {
		after = " " + after
	}
	match := truncateEnd(flatten(text[start:end]), width)
	remaining := max(width-uniseg.StringWidth(match), 0)
	before = truncateStart(before, min(excerptBefore, remaining))
	after = truncateEnd(after, remaining-uniseg.StringWidth(before))
	return Excerpt{Before: before, Match: match, After: after}
}

// flatten turns line breaks and runs of white space into single spaces and trims both ends.
func flatten(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// firstRune returns the first character of text, or 0 when text is empty.
func firstRune(text string) rune {
	character, _ := utf8.DecodeRuneInString(text)
	return character
}

// lastRune returns the last character of text, or 0 when text is empty.
func lastRune(text string) rune {
	character, _ := utf8.DecodeLastRuneInString(text)
	return character
}

// truncateEnd keeps the start of text within width cells, with an ellipsis in the last cell when it cuts.
func truncateEnd(text string, width int) string {
	if uniseg.StringWidth(text) <= width {
		return text
	}
	if width <= 0 {
		return ""
	}
	clusters := graphemes(text)
	kept := 0
	used := 0
	for kept < len(clusters) {
		clusterWidth := uniseg.StringWidth(clusters[kept])
		if used+clusterWidth > width-1 {
			break
		}
		used += clusterWidth
		kept++
	}
	// A cut inside a word moves back to the space before it, so the excerpt does not end in half a word.
	if kept > 0 && kept < len(clusters) && clusters[kept] != " " {
		if space := lastIndex(clusters[:kept], " "); space > 0 {
			kept = space
		}
	}
	return strings.TrimRight(strings.Join(clusters[:kept], ""), " ") + "…"
}

// truncateStart keeps the end of text within width cells, with an ellipsis in the first cell when it cuts.
func truncateStart(text string, width int) string {
	if uniseg.StringWidth(text) <= width {
		return text
	}
	if width <= 0 {
		return ""
	}
	clusters := graphemes(text)
	kept := len(clusters)
	used := 0
	for kept > 0 {
		clusterWidth := uniseg.StringWidth(clusters[kept-1])
		if used+clusterWidth > width-1 {
			break
		}
		used += clusterWidth
		kept--
	}
	// A cut inside a word moves forward past the next space, so the excerpt does not start with half a word.
	if kept > 0 && kept < len(clusters) && clusters[kept-1] != " " {
		if space := slices.Index(clusters[kept:], " "); space >= 0 && kept+space+1 < len(clusters) {
			kept += space + 1
		}
	}
	return "…" + strings.Join(clusters[kept:], "")
}

// lastIndex returns the position of the last element of list that equals value, or -1.
func lastIndex(list []string, value string) int {
	for index := len(list) - 1; index >= 0; index-- {
		if list[index] == value {
			return index
		}
	}
	return -1
}

// graphemes splits text into the user-perceived characters that a terminal draws, so a cut never splits an emoji or an accented letter.
func graphemes(text string) []string {
	var clusters []string
	state := -1
	for text != "" {
		var cluster string
		cluster, text, _, state = uniseg.FirstGraphemeClusterInString(text, state)
		clusters = append(clusters, cluster)
	}
	return clusters
}
