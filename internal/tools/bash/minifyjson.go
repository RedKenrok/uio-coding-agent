package bash

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// The functions below work on the output of json.Compact. That text is valid JSON without insignificant whitespace, so a value can be found by scanning brackets and strings without decoding anything, and every key, number and string is copied byte for byte.

// valueEnd returns the index just past the JSON value that starts at start.
func valueEnd(text string, start int) int {
	switch text[start] {
	case '"':
		return stringEnd(text, start)
	case '{', '[':
		depth := 0
		for position := start; position < len(text); position++ {
			switch text[position] {
			case '"':
				// Jump over the string, so brackets inside it are not counted.
				position = stringEnd(text, position) - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return position + 1
				}
			}
		}
		return len(text)
	default:
		position := start
		for position < len(text) && text[position] != ',' && text[position] != ']' && text[position] != '}' {
			position++
		}
		return position
	}
}

// stringEnd returns the index just past the string whose opening quote is at start.
func stringEnd(text string, start int) int {
	for position := start + 1; position < len(text); position++ {
		switch text[position] {
		case '\\':
			position++
		case '"':
			return position + 1
		}
	}
	return len(text)
}

// member is one entry of a container: key is empty for array elements and holds the quoted key with its colon for object members.
type member struct{ key, value string }

// members splits a container into its entries.
func members(container string) []member {
	var entries []member
	object := container[0] == '{'
	for position := 1; position < len(container)-1; {
		var entry member
		if object {
			end := stringEnd(container, position)
			entry.key = container[position : end+1]
			position = end + 1
		}
		end := valueEnd(container, position)
		entry.value = container[position:end]
		entries = append(entries, entry)
		position = end + 1
	}
	return entries
}

// layoutJSON puts each element of an array longer than width on its own line, so a list of records reads, and truncates, as one record per line. Arrays inside objects count too, as in {"total_count":3,"items":[...]}, but elements are written compact, so a record never spreads over several lines. Objects stay on one line and nothing is indented: measured on the corpus, breaking arrays costs almost no tokens, while indentation that shows nesting costs 3 to 5% of them without measurably better answers.
func layoutJSON(compact string, width int) string {
	var builder strings.Builder
	builder.Grow(len(compact) + len(compact)/64)
	layoutValue(&builder, compact, width)
	return builder.String()
}

// layoutValue writes one value, breaking it into lines when it is an array that is longer than width.
func layoutValue(builder *strings.Builder, value string, width int) {
	if len(value) <= width || len(value) == 2 || (value[0] != '{' && value[0] != '[') {
		builder.WriteString(value)
		return
	}
	entries := members(value)
	builder.WriteByte(value[0])
	for index, entry := range entries {
		if value[0] == '[' && len(entries) > 1 {
			builder.WriteByte('\n')
			builder.WriteString(entry.value)
		} else {
			builder.WriteString(entry.key)
			layoutValue(builder, entry.value, width)
		}
		if index < len(entries)-1 {
			builder.WriteByte(',')
		}
	}
	if value[0] == '[' && len(entries) > 1 {
		builder.WriteByte('\n')
	}
	builder.WriteByte(value[len(value)-1])
}

// shortenStrings cuts every string value longer than keep bytes to its first keep bytes and a note of how many it lost. The note sits inside the quotes, so the result is still valid JSON that a model or jq reads as before. Keys stay whole, because a shortened key would no longer name the field. A cut never splits an escape sequence or a UTF-8 character.
func shortenStrings(compact string, keep int) string {
	var builder strings.Builder
	builder.Grow(len(compact))
	for position := 0; position < len(compact); {
		character := compact[position]
		if character != '"' {
			builder.WriteByte(character)
			position++
			continue
		}
		end := stringEnd(compact, position)
		isKey := end < len(compact) && compact[end] == ':'
		// A string only a little longer than keep would grow by the note, so it stays whole.
		if isKey || end-position-2 <= keep+shortenSlack {
			builder.WriteString(compact[position:end])
		} else {
			cut := safeCut(compact, position+1, position+1+keep)
			builder.WriteString(compact[position:cut])
			fmt.Fprintf(&builder, `... [%s omitted]"`, textutil.Size(int64(end-1-cut)))
		}
		position = end
	}
	return builder.String()
}

// safeCut moves a cut inside a JSON string back so it falls between whole escape sequences and whole UTF-8 characters.
func safeCut(text string, start, cut int) int {
	last := start
	for position := start; position < cut; {
		next := position + 1
		if text[position] == '\\' {
			next = position + 2
			// A unicode escape is six bytes long.
			if position+1 < len(text) && text[position+1] == 'u' {
				next = position + 6
			}
		} else if text[position] >= utf8.RuneSelf {
			_, size := utf8.DecodeRuneInString(text[position:])
			next = position + size
		}
		if next > cut {
			break
		}
		last = next
		position = next
	}
	return last
}

// shortenSlack is about the length of the note that replaces a string's end.
const shortenSlack = 32

// dropURLs shortens object members whose value is an http or https URL, at any depth. API responses repeat links that follow from an id (GitHub sends about thirty per issue), and they made up nearly half of a measured page of issues. Members named url or ending in _url are such links and are removed. Any other URL valued member, such as an endpoint or a redirect_uri, keeps its key and gets urlMarker as its value, so the model knows the field exists and can ask for it. Array elements stay, so a list keeps its length, and every other member keeps its place.
func dropURLs(compact string) string {
	var builder strings.Builder
	builder.Grow(len(compact))
	writeWithoutURLs(&builder, compact)
	return builder.String()
}

// urlMarker replaces a URL that is not a well-known link field. It is a JSON string, so the output stays valid JSON.
const urlMarker = `"[URL omitted]"`

// writeWithoutURLs writes one value and, recursively, its members without the URL valued ones.
func writeWithoutURLs(builder *strings.Builder, value string) {
	if len(value) == 2 || (value[0] != '{' && value[0] != '[') {
		builder.WriteString(value)
		return
	}
	builder.WriteByte(value[0])
	first := true
	for _, entry := range members(value) {
		isURL := entry.key != "" && (strings.HasPrefix(entry.value, `"http://`) || strings.HasPrefix(entry.value, `"https://`))
		if isURL && (entry.key == `"url":` || strings.HasSuffix(entry.key, `_url":`)) {
			continue
		}
		if !first {
			builder.WriteByte(',')
		}
		first = false
		builder.WriteString(entry.key)
		if isURL {
			builder.WriteString(urlMarker)
			continue
		}
		writeWithoutURLs(builder, entry.value)
	}
	builder.WriteByte(value[len(value)-1])
}
