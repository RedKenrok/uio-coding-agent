package textutil

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Escape-sequence states of Filter. The sequence shapes follow ECMA-48: a CSI sequence ends at a final byte, and an OSC, DCS, APC or PM string ends at BEL or ESC followed by a backslash.
const (
	filterPlain        = iota // outside any escape sequence
	filterEscape              // after ESC, before the sequence type is known
	filterControl             // inside a CSI sequence such as ESC [ 31 m
	filterString              // inside an OSC, DCS, APC or PM string
	filterStringEscape        // after ESC inside a string, which ends it when a backslash follows
)

// Filter removes escape sequences and control characters from text that arrives in pieces, such as a streamed answer. It carries the escape and UTF-8 state across pieces, so an OSC sequence split between two pieces cannot reach the terminal. Clean is the same filter for a whole text.
type Filter struct {
	state        int
	pending      string
	preserveCRLF bool
}

// Text returns the delta with escape sequences and control characters removed. Newlines and tabs stay because they are layout. An incomplete UTF-8 sequence at the end is held back and prepended to the next delta, so a character split across deltas is decoded whole.
func (filter *Filter) Text(delta string) string {
	delta = filter.pending + delta
	filter.pending = ""
	var builder strings.Builder
	for len(delta) > 0 {
		if !utf8.FullRuneInString(delta) {
			filter.pending = delta
			break
		}
		character, size := utf8.DecodeRuneInString(delta)
		delta = delta[size:]
		switch filter.state {
		case filterEscape:
			switch character {
			case '[':
				filter.state = filterControl
			case ']', 'P', '_', '^':
				filter.state = filterString
			default:
				filter.state = filterPlain
			}
			continue
		case filterControl:
			if character >= 0x40 && character <= 0x7e {
				filter.state = filterPlain
			}
			continue
		case filterString:
			switch character {
			case 7:
				filter.state = filterPlain
			case 27:
				filter.state = filterStringEscape
			}
			continue
		case filterStringEscape:
			// Only ESC followed by a backslash ends the string. Any other character continues it, and a BEL or another ESC there keeps its meaning inside the string.
			switch character {
			case '\\', 7:
				filter.state = filterPlain
			case 27:
			default:
				filter.state = filterString
			}
			continue
		}
		if character == 27 {
			filter.state = filterEscape
			continue
		}
		if (filter.preserveCRLF && character == '\r' && strings.HasPrefix(delta, "\n")) || character == '\n' || character == '\t' || !unicode.IsControl(character) {
			builder.WriteRune(character)
		}
	}
	return builder.String()
}

// CleanExcerpt keeps Windows line endings in validated file excerpts without allowing standalone carriage returns.
func CleanExcerpt(text string) string {
	filter := Filter{preserveCRLF: true}
	return filter.Text(text)
}
