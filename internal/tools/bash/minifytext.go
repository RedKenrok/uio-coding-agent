package bash

import (
	"fmt"
	"regexp"
	"strings"
)

// collapseBlankLines removes trailing spaces and tabs and keeps one blank line of each run. Output the model may edit never reaches it (see exactBytes), because a diff or Markdown can depend on exactly those bytes.
func collapseBlankLines(text string) string {
	lines := strings.Split(text, "\n")
	kept := lines[:0]
	blank := false
	for index, line := range lines {
		line = strings.TrimRight(line, " \t")
		// The element after a final newline is not a line, so it never counts as blank.
		if line == "" && index < len(lines)-1 {
			if blank {
				continue
			}
			blank = true
		} else {
			blank = false
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// Runs shorter than these stay as they are: folding two identical lines or a handful of similar ones saves less than the marker and the lost detail cost.
const (
	minIdenticalRun = 3
	minFamilyRun    = 6
)

// variable matches the parts of a line that change between otherwise identical progress or status lines: counters, durations, timestamps and hex identifiers. Each match must contain a digit, so ordinary words such as "added" or "face" are never treated as variable.
var variable = regexp.MustCompile(`[0-9A-Fa-f]*[0-9][0-9A-Fa-f]*`)

// foldRepeats shortens runs of identical lines and of lines that differ only in numbers. Identical lines lose nothing, so they fold even when they report errors. A family of similar lines keeps its first two and last two lines, because the last line usually holds the result. A line that mentions an error never joins a family, so a failure in the middle of a long run of progress lines always stays visible.
func foldRepeats(text string) string {
	lines := strings.Split(text, "\n")
	// The element after a final newline is not a line and must not join a run.
	last := len(lines)
	if lines[last-1] == "" {
		last--
	}
	var folded []string
	for runStart := 0; runStart < last; {
		identicalEnd := runStart + 1
		for identicalEnd < last && lines[identicalEnd] == lines[runStart] {
			identicalEnd++
		}
		if identicalEnd-runStart >= minIdenticalRun {
			folded = append(folded, lines[runStart], fmt.Sprintf("[repeated %d more times]", identicalEnd-runStart-1))
			runStart = identicalEnd
			continue
		}
		familyEnd := runStart
		if !alarming(lines[runStart]) {
			shape := variable.ReplaceAllString(lines[runStart], "0")
			for familyEnd < last && !alarming(lines[familyEnd]) && variable.ReplaceAllString(lines[familyEnd], "0") == shape {
				familyEnd++
			}
		}
		if familyEnd-runStart >= minFamilyRun {
			folded = append(folded, lines[runStart], lines[runStart+1], fmt.Sprintf("[%d similar lines]", familyEnd-runStart-4), lines[familyEnd-2], lines[familyEnd-1])
			runStart = familyEnd
			continue
		}
		folded = append(folded, lines[runStart])
		runStart++
	}
	return strings.Join(append(folded, lines[last:]...), "\n")
}

// alarming reports whether a line mentions a problem, so folding never hides it inside a family of similar lines.
func alarming(line string) bool {
	lower := strings.ToLower(line)
	for _, word := range []string{"error", "fail", "panic", "warning", "fatal"} {
		if strings.Contains(lower, word) {
			return true
		}
	}
	return false
}
