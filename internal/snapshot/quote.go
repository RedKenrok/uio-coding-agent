package snapshot

import (
	"fmt"
	"strings"
)

// QuoteName writes a file name the way Git's plumbing output does with its default core.quotePath: unchanged when it holds only printable ASCII without a quote or backslash, and otherwise in double quotes with C-style escapes and octal bytes. A name list then matches the names Git prints in a patch.
func QuoteName(name string) string {
	escapes := map[byte]string{'\a': "\\a", '\b': "\\b", '\t': "\\t", '\n': "\\n", '\v': "\\v", '\f': "\\f", '\r': "\\r", '"': "\\\"", '\\': "\\\\"}
	var quoted strings.Builder
	changed := false
	for index := range len(name) {
		character := name[index]
		if escape, ok := escapes[character]; ok {
			quoted.WriteString(escape)
			changed = true
			continue
		}
		if character < 0x20 || character >= 0x7f {
			fmt.Fprintf(&quoted, "\\%03o", character)
			changed = true
			continue
		}
		quoted.WriteByte(character)
	}
	if !changed {
		return name
	}
	return "\"" + quoted.String() + "\""
}
