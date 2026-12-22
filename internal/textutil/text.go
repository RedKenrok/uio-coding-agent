// Package textutil sanitizes, redacts and encodes text the same way for storage, providers and the terminal.
package textutil

import (
	"strings"
	"unicode/utf8"
)

// Clean uses one deterministic replacement and escape filter for stored excerpts and terminal output. It replaces invalid UTF-8, removes ANSI escape sequences and drops control characters except newline and tab, so command output cannot move the cursor or smuggle terminal commands into the display.
func Clean(text string) string {
	// After ToValidUTF8 every rune is complete, so the filter holds nothing back.
	var filter Filter
	return filter.Text(strings.ToValidUTF8(text, string(utf8.RuneError)))
}

// ShellQuote quotes a path for a pasted shell command when it holds characters a shell would split or expand.
func ShellQuote(path string) string {
	if strings.Trim(path, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._/-") == "" {
		return path
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}
