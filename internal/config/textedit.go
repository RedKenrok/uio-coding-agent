package config

import (
	"reflect"
	"regexp"
	"slices"
	"strings"

	toml "github.com/pelletier/go-toml/v2"
)

// tomlEntry is one key and value of a settings file, located in its text. Parts is the full key path, with the parts of the table header it sits under. The value runs from valueStart to valueEnd, and the whole line, with its comment and newline, from start to end.
type tomlEntry struct {
	parts                       []string
	start, valueStart, valueEnd int
	end                         int
}

// tomlHeader is one table header of a settings file, such as [providers.local], located in its text. Array marks a header of an array of tables, whose keys this editor does not address.
type tomlHeader struct {
	parts      []string
	start, end int
	array      bool
}

// tomlLayout is where every header and key of a settings file sits in its text.
type tomlLayout struct {
	headers []tomlHeader
	entries []tomlEntry
}

// bareKey matches a key part that TOML accepts without quotes.
var bareKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// editText applies the changes to the text of a settings file line by line, so comments, blank lines and the order of keys and tables stay as the person wrote them. It reports false when the result does not decode to want, the tree that the same changes give, because the file uses a layout this editor does not handle, such as a key inside an inline table. The caller then writes want in full instead.
func editText(content []byte, changes []textChange, want map[string]any) ([]byte, bool) {
	text := string(content)
	for _, change := range changes {
		var ok bool
		if text, ok = applyChange(text, change); !ok {
			return nil, false
		}
	}
	text = dropEmptyTables(text, want)
	var got map[string]any
	if err := toml.Unmarshal([]byte(text), &got); err != nil {
		return nil, false
	}
	if got == nil {
		got = map[string]any{}
	}
	if !reflect.DeepEqual(got, want) {
		return nil, false
	}
	return []byte(text), true
}

// textChange is one key to set to a literal, or to remove when unset is true.
type textChange struct {
	parts   []string
	literal string
	unset   bool
}

// applyChange sets or removes one key in the text. A key that is not in the file is added at the end of its table, or in a new table at the end of the file.
func applyChange(text string, change textChange) (string, bool) {
	layout, ok := scanLayout(text)
	if !ok {
		return "", false
	}
	for _, entry := range layout.entries {
		if !slices.Equal(entry.parts, change.parts) {
			continue
		}
		if change.unset {
			return text[:entry.start] + text[entry.end:], true
		}
		return text[:entry.valueStart] + change.literal + text[entry.valueEnd:], true
	}
	if change.unset {
		return text, true
	}
	parent, leaf := change.parts[:len(change.parts)-1], change.parts[len(change.parts)-1]
	line := quoteKey(leaf) + " = " + change.literal + "\n"
	// The keys of the root table come before the first header.
	if len(parent) == 0 {
		position := 0
		for _, entry := range layout.entries {
			if len(layout.headers) == 0 || entry.start < layout.headers[0].start {
				position = entry.end
			}
		}
		if len(layout.headers) > 0 && position == 0 {
			position = layout.headers[0].start
		}
		return insertLine(text, position, line), true
	}
	for index, header := range layout.headers {
		if header.array || !slices.Equal(header.parts, parent) {
			continue
		}
		position := header.end
		limit := len(text)
		if index+1 < len(layout.headers) {
			limit = layout.headers[index+1].start
		}
		for _, entry := range layout.entries {
			if entry.start >= header.end && entry.start < limit {
				position = entry.end
			}
		}
		return insertLine(text, position, line), true
	}
	var header []string
	for _, part := range parent {
		header = append(header, quoteKey(part))
	}
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	if text != "" {
		text += "\n"
	}
	return text + "[" + strings.Join(header, ".") + "]\n" + line, true
}

// insertLine puts line at position, starting a new line first when the text there does not end one.
func insertLine(text string, position int, line string) string {
	if position > 0 && text[position-1] != '\n' {
		line = "\n" + line
	}
	return text[:position] + line + text[position:]
}

// dropEmptyTables removes the header of a table that holds no key and that want no longer has, which is what removing the last key of a record leaves.
func dropEmptyTables(text string, want map[string]any) string {
	for {
		layout, ok := scanLayout(text)
		if !ok {
			return text
		}
		removed := false
		for index, header := range layout.headers {
			if header.array || hasPath(want, header.parts) {
				continue
			}
			limit := len(text)
			if index+1 < len(layout.headers) {
				limit = layout.headers[index+1].start
			}
			empty := true
			for _, entry := range layout.entries {
				if entry.start >= header.end && entry.start < limit {
					empty = false
				}
			}
			if empty {
				text = text[:header.start] + text[header.end:]
				removed = true
				break
			}
		}
		if !removed {
			return text
		}
	}
}

// hasPath reports whether the tree holds a value at the key path.
func hasPath(tree map[string]any, parts []string) bool {
	var current any = tree
	for _, part := range parts {
		table, ok := current.(map[string]any)
		if !ok {
			return false
		}
		if current, ok = table[part]; !ok {
			return false
		}
	}
	return true
}

// quoteKey writes one key part bare when TOML allows it, and quoted otherwise, such as a model name with a slash.
func quoteKey(part string) string {
	if bareKey.MatchString(part) {
		return part
	}
	encoded, _ := toml.Marshal(map[string]string{"v": part})
	return strings.TrimSpace(strings.TrimPrefix(string(encoded), "v = "))
}

// scanLayout finds every header and key of a TOML text. It reports false for text it cannot follow, and the caller then rewrites the whole file.
func scanLayout(text string) (tomlLayout, bool) {
	var layout tomlLayout
	var table []string
	position := 0
	for position < len(text) {
		start := position
		position = skipSpace(text, position)
		if position >= len(text) {
			break
		}
		switch text[position] {
		case '\n':
			position++
			continue
		case '\r':
			position++
			continue
		case '#':
			position = lineEnd(text, position)
			continue
		case '[':
			array := strings.HasPrefix(text[position:], "[[")
			open := 1
			if array {
				open = 2
			}
			parts, after, ok := parseKey(text, position+open)
			if !ok {
				return layout, false
			}
			after = skipSpace(text, after)
			closing := strings.Repeat("]", open)
			if !strings.HasPrefix(text[after:], closing) {
				return layout, false
			}
			end := lineEnd(text, after+open)
			layout.headers = append(layout.headers, tomlHeader{parts: parts, start: start, end: end, array: array})
			table = parts
			if array {
				// Keys under an array of tables belong to one of its elements, which a key path cannot name.
				table = nil
			}
			position = end
			continue
		}
		parts, after, ok := parseKey(text, position)
		if !ok {
			return layout, false
		}
		after = skipSpace(text, after)
		if after >= len(text) || text[after] != '=' {
			return layout, false
		}
		valueStart := skipSpace(text, after+1)
		valueEnd, ok := scanValue(text, valueStart)
		if !ok {
			return layout, false
		}
		end := lineEnd(text, valueEnd)
		if table != nil || len(layout.headers) == 0 || !layout.headers[len(layout.headers)-1].array {
			layout.entries = append(layout.entries, tomlEntry{parts: append(slices.Clone(table), parts...), start: start, valueStart: valueStart, valueEnd: valueEnd, end: end})
		}
		position = end
	}
	return layout, true
}

// skipSpace returns the position of the first character from position on that is not a space or a tab.
func skipSpace(text string, position int) int {
	for position < len(text) && (text[position] == ' ' || text[position] == '\t') {
		position++
	}
	return position
}

// lineEnd returns the position just after the newline that ends the line holding position, or the end of the text.
func lineEnd(text string, position int) int {
	if index := strings.IndexByte(text[position:], '\n'); index >= 0 {
		return position + index + 1
	}
	return len(text)
}

// parseKey reads a dotted key, such as providers."local llm".base_url, and returns its parts and the position after it.
func parseKey(text string, position int) ([]string, int, bool) {
	var parts []string
	for {
		position = skipSpace(text, position)
		if position >= len(text) {
			return nil, position, false
		}
		var part string
		switch text[position] {
		case '"', '\'':
			end, ok := scanString(text, position)
			if !ok {
				return nil, position, false
			}
			var decoded map[string]string
			if err := toml.Unmarshal([]byte("v = "+text[position:end]), &decoded); err != nil {
				return nil, position, false
			}
			part, position = decoded["v"], end
		default:
			end := position
			for end < len(text) && bareKey.MatchString(text[end:end+1]) {
				end++
			}
			if end == position {
				return nil, position, false
			}
			part, position = text[position:end], end
		}
		parts = append(parts, part)
		after := skipSpace(text, position)
		if after < len(text) && text[after] == '.' {
			position = after + 1
			continue
		}
		return parts, position, true
	}
}

// scanString returns the position after the string that starts at position, for each of TOML's four kinds of string.
func scanString(text string, position int) (int, bool) {
	quote := text[position]
	if strings.HasPrefix(text[position:], strings.Repeat(string(quote), 3)) {
		delimiter := strings.Repeat(string(quote), 3)
		index := position + 3
		for index < len(text) {
			if quote == '"' && text[index] == '\\' {
				index += 2
				continue
			}
			if strings.HasPrefix(text[index:], delimiter) {
				// Up to two quotes may end the content just before the closing delimiter.
				index += 3
				for extra := 0; extra < 2 && index < len(text) && text[index] == quote; extra++ {
					index++
				}
				return index, true
			}
			index++
		}
		return 0, false
	}
	for index := position + 1; index < len(text); index++ {
		switch {
		case text[index] == '\n':
			return 0, false
		case quote == '"' && text[index] == '\\':
			index++
		case text[index] == quote:
			return index + 1, true
		}
	}
	return 0, false
}

// scanValue returns the position after the value that starts at position: a string, an array or an inline table with everything nested in it, or a plain value up to the end of the line or a comment.
func scanValue(text string, position int) (int, bool) {
	depth := 0
	end := position
	for end < len(text) {
		character := text[end]
		switch character {
		case '"', '\'':
			after, ok := scanString(text, end)
			if !ok {
				return 0, false
			}
			end = after
			continue
		case '[', '{':
			depth++
		case ']', '}':
			depth--
			if depth < 0 {
				return 0, false
			}
		case '#':
			if depth == 0 {
				return trimEnd(text, position, end), true
			}
			end = lineEnd(text, end)
			continue
		case '\n', '\r':
			if depth == 0 {
				return trimEnd(text, position, end), true
			}
		}
		end++
	}
	if depth != 0 {
		return 0, false
	}
	return trimEnd(text, position, end), true
}

// trimEnd moves end back over the spaces and tabs before it, but not before start.
func trimEnd(text string, start, end int) int {
	for end > start && (text[end-1] == ' ' || text[end-1] == '\t') {
		end--
	}
	return end
}
