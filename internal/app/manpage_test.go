package app

import (
	"fmt"
	"strings"
)

// manPage renders the troff manual page man/uio.1 directly from the command table and help topics so "man uio" stays in sync with "uio help".
func manPage(table []command) string {
	var builder strings.Builder
	builder.WriteString(".TH UIO 1 \"2026-01-01\" \"uio\" \"User Commands\"\n")
	builder.WriteString(".SH NAME\n")
	builder.WriteString("uio \\- coding agent CLI with durable shell conversations\n")
	builder.WriteString(".SH SYNOPSIS\n")
	if promptCommand := findCommand(table, "prompt"); promptCommand != nil {
		for _, form := range forms(promptCommand.Help) {
			builder.WriteString(".B " + escapeManText(form) + "\n.br\n")
		}
	}
	builder.WriteString(".B uio COMMAND [OPTIONS] [ARGS]\n")
	builder.WriteString(".SH DESCRIPTION\n")
	builder.WriteString("uio is a coding agent CLI without a full-screen TUI.\n")
	builder.WriteString("Each invocation runs in a short-lived process, stores conversation history\n")
	builder.WriteString("in SQLite, and follows your shell session.\n")
	builder.WriteString(".SH COMMANDS\n")
	for _, candidate := range table {
		if candidate.Hidden {
			continue
		}
		heading := candidate.Name
		if candidate.Name == "prompt" {
			heading = "prompt (default)"
		}
		fmt.Fprintf(&builder, ".SS %s\n", escapeManText(heading))
		builder.WriteString(escapeManText(strings.ToUpper(candidate.Summary[:1])+candidate.Summary[1:]+".") + "\n")
		builder.WriteString(".PP\n.nf\n")
		for line := range strings.Lines(strings.TrimRight(candidate.Help, "\n")) {
			builder.WriteString(escapeManLine(strings.TrimRight(line, "\n")) + "\n")
		}
		builder.WriteString(".fi\n")
	}
	for _, section := range []struct {
		topic string
		title string
	}{
		{"environment", "ENVIRONMENT"},
		{"exit-codes", "EXIT STATUS"},
		{"files", "FILES"},
		{"permissions", "PERMISSIONS"},
		{"providers", "PROVIDERS"},
		{"project", "PROJECT"},
	} {
		topic := findTopic(section.topic)
		if topic == nil {
			continue
		}
		fmt.Fprintf(&builder, ".SH %s\n.nf\n", section.title)
		for line := range strings.Lines(strings.TrimRight(topic.Text, "\n")) {
			builder.WriteString(escapeManLine(strings.TrimRight(line, "\n")) + "\n")
		}
		builder.WriteString(".fi\n")
	}
	builder.WriteString(".SH SEE ALSO\n")
	builder.WriteString(".BR uio (1),\n")
	builder.WriteString("run \\fBuio help\\fR, \\fBuio help COMMAND\\fR,\n")
	builder.WriteString("\\fBuio help TOPIC\\fR, or \\fBuio doctor\\fR.\n")
	return builder.String()
}

// escapeManText escapes troff control characters inside inline manual text. A quote in the argument of a macro such as .B groups words and is not printed, so every quote is written as a named character.
func escapeManText(text string) string {
	escaped := strings.ReplaceAll(text, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, "-", `\-`)
	escaped = strings.ReplaceAll(escaped, `"`, `\(dq`)
	return escaped
}

// escapeManLine escapes a preformatted line so leading dots or single quotes are not interpreted as troff requests.
func escapeManLine(line string) string {
	escaped := escapeManText(line)
	if strings.HasPrefix(escaped, ".") || strings.HasPrefix(escaped, "'") {
		escaped = `\&` + escaped
	}
	return escaped
}
