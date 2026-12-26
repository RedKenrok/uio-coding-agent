package applypatch

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// document is a file as lines. Each line keeps its own ending, so a file with CRLF or mixed endings is written back as it was, and new lines take the file's first ending.
type document struct {
	lines   []string
	endings []string
	// eol is the ending of new lines.
	eol          string
	finalNewline bool
	// mark is the byte order mark at the start of the file, or empty. It is kept apart from the first line, because nobody sees it there.
	mark string
}

// byteOrderMark is the invisible character with which some editors start a text file, in UTF-8.
const byteOrderMark = "\xef\xbb\xbf"

// parseDocument splits file content into lines and their endings.
func parseDocument(content string) document {
	parsed := document{eol: "\n", finalNewline: true}
	if rest, found := strings.CutPrefix(content, byteOrderMark); found {
		parsed.mark, content = byteOrderMark, rest
	}
	for rest := content; rest != ""; {
		index := strings.IndexByte(rest, '\n')
		if index < 0 {
			parsed.lines = append(parsed.lines, rest)
			parsed.endings = append(parsed.endings, "")
			break
		}
		line, ending := rest[:index], "\n"
		if strings.HasSuffix(line, "\r") {
			line, ending = line[:len(line)-1], "\r\n"
		}
		parsed.lines = append(parsed.lines, line)
		parsed.endings = append(parsed.endings, ending)
		rest = rest[index+1:]
	}
	if len(parsed.lines) > 0 {
		if parsed.endings[0] != "" {
			parsed.eol = parsed.endings[0]
		}
		parsed.finalNewline = parsed.endings[len(parsed.endings)-1] != ""
	}
	return parsed
}

// String joins the lines again. Only the last line may lack an ending, and it has one exactly when the file ends with a newline.
func (file document) String() string {
	var builder strings.Builder
	builder.WriteString(file.mark)
	for index, line := range file.lines {
		builder.WriteString(line)
		ending := file.endings[index]
		if ending == "" {
			ending = file.eol
		}
		if index == len(file.lines)-1 && !file.finalNewline {
			ending = ""
		}
		builder.WriteString(ending)
	}
	return builder.String()
}

// level is a step of the tolerance ladder. A hunk is placed at the first step that finds it, and every step after exact is reported.
type level int

// The steps of the ladder, from strict to tolerant.
const (
	exact level = iota
	trailingSpace
	punctuation
	indentation
	// blankLines also ignores how many blank lines separate two old lines. It is tried last and placed by looseBlankLines, because it changes how old lines line up with the file.
	blankLines
)

// describe is the note for a hunk placed at this step.
func (step level) describe() string {
	switch step {
	case trailingSpace:
		return "matched ignoring trailing whitespace"
	case punctuation:
		return "matched ignoring trailing whitespace and Unicode punctuation and spaces"
	case blankLines:
		return "matched ignoring the number of blank lines between lines"
	}
	return ""
}

// asciiPunctuation maps the Unicode quotes, dashes and spaces that models and editors swap for ASCII ones. Each maps one rune to one rune, so positions in a mapped text equal positions in the original.
var asciiPunctuation = map[rune]rune{
	'\u2018': '\'', '\u2019': '\'', '\u201a': '\'', '\u201b': '\'', '\u2032': '\'',
	'\u201c': '"', '\u201d': '"', '\u201e': '"', '\u201f': '"', '\u2033': '"',
	'\u2010': '-', '\u2011': '-', '\u2012': '-', '\u2013': '-', '\u2014': '-', '\u2015': '-', '\u2212': '-', '\ufe58': '-', '\ufe63': '-', '\uff0d': '-',
	'\u00a0': ' ', '\u2002': ' ', '\u2003': ' ', '\u2004': ' ', '\u2005': ' ', '\u2006': ' ', '\u2007': ' ', '\u2008': ' ', '\u2009': ' ', '\u200a': ' ', '\u202f': ' ', '\u205f': ' ', '\u3000': ' ',
}

// toASCII applies asciiPunctuation.
func toASCII(text string) string {
	return strings.Map(func(character rune) rune {
		if replacement, ok := asciiPunctuation[character]; ok {
			return replacement
		}
		return character
	}, text)
}

// normalize prepares a line for comparison at a step.
func normalize(line string, step level) string {
	if step >= trailingSpace {
		line = strings.TrimRight(line, " \t\f\v")
	}
	if step >= punctuation {
		line = toASCII(line)
	}
	return line
}

// indent is a uniform indentation change: Add is put in front of every non-blank line, or Remove is taken off.
type indent struct {
	Add    string
	Remove string
}

// describe is the note for a hunk placed with an indentation change.
func (change indent) describe() string {
	whitespace := func(text string) string {
		tabs, spaces := strings.Count(text, "\t"), strings.Count(text, " ")
		var parts []string
		if spaces > 0 {
			parts = append(parts, plural(spaces, "space"))
		}
		if tabs > 0 {
			parts = append(parts, plural(tabs, "tab"))
		}
		return strings.Join(parts, " and ")
	}
	if change.Add != "" {
		return "matched with every line indented " + whitespace(change.Add) + " more than in the patch; the new lines got the same indentation"
	}
	return "matched with every line indented " + whitespace(change.Remove) + " less than in the patch; the new lines got the same indentation"
}

// apply changes one new line by the indentation offset. A blank line stays blank.
func (change indent) apply(line string) string {
	if strings.TrimSpace(line) == "" {
		return line
	}
	if change.Add != "" {
		return change.Add + line
	}
	return strings.TrimPrefix(line, change.Remove)
}

// plural writes a count with its noun.
func plural(count int, noun string) string {
	if count == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", count, noun)
}

// matchesAt reports whether old fits file at position at one of the first three steps.
func matchesAt(file document, old []string, position int, step level) bool {
	if position < 0 || position+len(old) > len(file.lines) {
		return false
	}
	for index, line := range old {
		if normalize(file.lines[position+index], step) != normalize(line, step) {
			return false
		}
	}
	return true
}

// indentAt reports whether old fits file at position when one uniform indentation offset is added to or removed from every non-blank line.
func indentAt(file document, old []string, position int) (indent, bool) {
	if position < 0 || position+len(old) > len(file.lines) {
		return indent{}, false
	}
	var found *indent
	for index, line := range old {
		fileLine, patchLine := normalize(file.lines[position+index], punctuation), normalize(line, punctuation)
		if strings.TrimSpace(fileLine) == "" || strings.TrimSpace(patchLine) == "" {
			if strings.TrimSpace(fileLine) != strings.TrimSpace(patchLine) {
				return indent{}, false
			}
			continue
		}
		var change indent
		switch {
		case fileLine == patchLine:
			return indent{}, false
		case strings.HasSuffix(fileLine, patchLine) && strings.TrimSpace(fileLine[:len(fileLine)-len(patchLine)]) == "":
			change.Add = fileLine[:len(fileLine)-len(patchLine)]
		case strings.HasSuffix(patchLine, fileLine) && strings.TrimSpace(patchLine[:len(patchLine)-len(fileLine)]) == "":
			change.Remove = patchLine[:len(patchLine)-len(fileLine)]
		default:
			return indent{}, false
		}
		if found != nil && *found != change {
			return indent{}, false
		}
		found = &change
	}
	if found == nil {
		return indent{}, false
	}
	return *found, true
}

// find lists every position from start where old fits at a step.
func find(file document, old []string, start int, step level) []int {
	var positions []int
	for position := start; position+len(old) <= len(file.lines); position++ {
		if step == indentation {
			if _, ok := indentAt(file, old, position); ok {
				positions = append(positions, position)
			}
		} else if matchesAt(file, old, position, step) {
			positions = append(positions, position)
		}
	}
	return positions
}

// placement is where and how a hunk fits.
type placement struct {
	position int
	step     level
	indent   indent
}

// note describes a placement for the success output, empty for an exact match.
func (found placement) note() string {
	if found.step == indentation {
		return found.indent.describe()
	}
	return found.step.describe()
}

// NotFitError is a readable patch that does not fit the files. It exits 1.
type NotFitError struct{ Message string }

// Error returns the message.
func (err *NotFitError) Error() string { return err.Message }

// sides splits hunk lines into the old lines (context and removed) and the new lines (context and added).
func sides(lines []Line) (old, new []string) {
	for _, line := range lines {
		if line.Kind != '+' {
			old = append(old, line.Text)
		}
		if line.Kind != '-' {
			new = append(new, line.Text)
		}
	}
	return old, new
}

// lineNumbers formats 0-based positions as a list of 1-based line numbers.
func lineNumbers(positions []int) string {
	parts := make([]string, len(positions))
	for index, position := range positions {
		parts[index] = fmt.Sprint(position + 1)
	}
	if len(parts) == 1 {
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

// locate finds the single place where old fits, searching from start. With firstWins, which an @@ line gives, the first match after the anchor is taken; otherwise a hunk that fits at more than one place fails and the positions are returned.
func locate(file document, old []string, start int, firstWins bool) (placement, []int, bool) {
	for step := exact; step <= indentation; step++ {
		positions := find(file, old, start, step)
		if len(positions) == 0 {
			continue
		}
		if len(positions) > 1 && !firstWins {
			return placement{}, positions, false
		}
		found := placement{position: positions[0], step: step}
		if step == indentation {
			found.indent, _ = indentAt(file, old, positions[0])
		}
		return found, nil, true
	}
	return placement{}, nil, false
}

// anchorNumbers matches unified diff line numbers that a model wrote after the name in an @@ line, as in "@@ handleUpdate -10,6 +10,6".
var anchorNumbers = regexp.MustCompile(`(\s+[-+]?\d+(,\d+)?)+(\s+@@)?$`)

// findAnchor finds the first line from start that an @@ line names. The stricter readings are tried first, so a looser one only decides when nothing else matches: a line equal to the anchor when both are trimmed (an @@ line is usually written without the indentation of the line it names), a line that starts with it (a shortened anchor such as "def multiply"), and a line that contains it (a bare name such as "handleUpdate" for "func handleUpdate(...) {"). Each reading tries the anchor as written, then without trailing line numbers.
func findAnchor(file document, anchor string, start int) int {
	wanted := strings.TrimSpace(toASCII(anchor))
	candidates := []string{wanted}
	if stripped := strings.TrimSpace(anchorNumbers.ReplaceAllString(wanted, "")); stripped != "" && stripped != wanted {
		candidates = append(candidates, stripped)
	}
	for _, matches := range []func(line, candidate string) bool{
		func(line, candidate string) bool { return line == candidate },
		strings.HasPrefix,
		strings.Contains,
	} {
		for _, candidate := range candidates {
			for position := start; position < len(file.lines); position++ {
				if matches(strings.TrimSpace(toASCII(file.lines[position])), candidate) {
					return position
				}
			}
		}
	}
	return -1
}

// isBlank reports whether a line holds only whitespace.
func isBlank(line string) bool {
	return strings.TrimSpace(line) == ""
}

// trimBlankContext drops unchanged blank lines before the first and after the last non-blank old line. They only place a hunk, and with blank-line counts ignored they could match any number of file lines.
func trimBlankContext(lines []Line) []Line {
	isOldNonBlank := func(line Line) bool { return line.Kind != '+' && !isBlank(line.Text) }
	first := slices.IndexFunc(lines, isOldNonBlank)
	if first < 0 {
		return nil
	}
	last := len(lines) - 1
	for !isOldNonBlank(lines[last]) {
		last--
	}
	var trimmed []Line
	for index, line := range lines {
		outside := index < first || index > last
		if outside && line.Kind == ' ' && isBlank(line.Text) {
			continue
		}
		trimmed = append(trimmed, line)
	}
	return trimmed
}

// blankLinesAt tries lines at position with the number of blank lines between non-blank old lines ignored. A run of unchanged blank lines matches any run of blank lines in the file, also none, and is rewritten to the file's run, so the file keeps its blank lines. A run that removes a blank line must match the file's run exactly, because removing a different number of lines than the patch shows would be a guess. Non-blank lines are compared ignoring trailing whitespace and Unicode punctuation.
func blankLinesAt(file document, lines []Line, position int) ([]Line, bool) {
	var rewritten, pending []Line
	index, seen := position, false
	// flush places the blank lines and added lines that came before the next non-blank old line.
	flush := func() bool {
		count, removes := 0, false
		for _, line := range pending {
			if line.Kind != '+' {
				count++
				removes = removes || line.Kind == '-'
			}
		}
		fileCount := 0
		for index+fileCount < len(file.lines) && isBlank(file.lines[index+fileCount]) {
			fileCount++
		}
		switch {
		case removes || !seen:
			// Before the first non-blank line, and wherever a blank line is removed, the counts must agree.
			if fileCount < count || (seen && fileCount != count) {
				return false
			}
			rewritten = append(rewritten, pending...)
			index += count
		default:
			// The added lines keep their side of the blank lines.
			before := slices.IndexFunc(pending, func(line Line) bool { return line.Kind == ' ' })
			if before < 0 {
				before = len(pending)
			}
			rewritten = append(rewritten, pending[:before]...)
			for offset := range fileCount {
				rewritten = append(rewritten, Line{Kind: ' ', Text: file.lines[index+offset]})
			}
			for _, line := range pending[before:] {
				if line.Kind == '+' {
					rewritten = append(rewritten, line)
				}
			}
			index += fileCount
		}
		pending = nil
		return true
	}
	for _, line := range lines {
		if line.Kind == '+' || isBlank(line.Text) {
			pending = append(pending, line)
			continue
		}
		if !flush() || index >= len(file.lines) || normalize(file.lines[index], punctuation) != normalize(line.Text, punctuation) {
			return nil, false
		}
		rewritten = append(rewritten, line)
		index++
		seen = true
	}
	// Blank lines after the last non-blank line can only be removed ones, which must be in the file as written.
	count := 0
	for _, line := range pending {
		if line.Kind != '+' {
			if index+count >= len(file.lines) || !isBlank(file.lines[index+count]) {
				return nil, false
			}
			count++
		}
	}
	return append(rewritten, pending...), true
}

// looseBlankLines finds every position from start where lines fit with blank-line counts ignored (see blankLinesAt), and the lines rewritten for each.
func looseBlankLines(file document, lines []Line, start int) ([]int, [][]Line) {
	lines = trimBlankContext(lines)
	if lines == nil {
		return nil, nil
	}
	var positions []int
	var rewrites [][]Line
	for position := max(start, 0); position < len(file.lines); position++ {
		if isBlank(file.lines[position]) {
			continue
		}
		if rewritten, ok := blankLinesAt(file, lines, position); ok {
			positions = append(positions, position)
			rewrites = append(rewrites, rewritten)
		}
	}
	return positions, rewrites
}

// closest describes the lines of the file that look most like old, so the model can repair the hunk without reading the file again. Lines are paired by their non-blank lines, so an extra or missing blank line does not shift every later pair; a difference in blank lines is named on its own.
func closest(file document, old []string) string {
	nonBlank := func(lines []string) []int {
		var indexes []int
		for index, line := range lines {
			if !isBlank(line) {
				indexes = append(indexes, index)
			}
		}
		return indexes
	}
	oldLines, fileLines := nonBlank(old), nonBlank(file.lines)
	if len(old) == 0 || len(file.lines) == 0 {
		return "The file has no lines to compare with."
	}
	key := func(line string) string { return strings.TrimSpace(toASCII(line)) }
	best, bestEqual := 0, 0
	for position := 0; position == 0 || position+len(oldLines) <= len(fileLines); position++ {
		equal := 0
		for index, oldIndex := range oldLines {
			if position+index < len(fileLines) && key(file.lines[fileLines[position+index]]) == key(old[oldIndex]) {
				equal++
			}
		}
		if equal > bestEqual {
			best, bestEqual = position, equal
		}
	}
	if bestEqual == 0 {
		return "No lines of the file resemble the old lines of this hunk."
	}
	paired := min(len(oldLines), len(fileLines)-best)
	var builder strings.Builder
	fmt.Fprintf(&builder, "Closest lines %d-%d (%d of %d equal):", fileLines[best]+1, fileLines[best+paired-1]+1, bestEqual, len(oldLines))
	shown := 0
	for index := range paired {
		var difference string
		line, fileLine := old[oldLines[index]], file.lines[fileLines[best+index]]
		if index > 0 {
			oldBlank := oldLines[index] - oldLines[index-1] - 1
			fileBlank := fileLines[best+index] - fileLines[best+index-1] - 1
			if oldBlank != fileBlank {
				difference = fmt.Sprintf("\n  blank lines before %q: %d in the patch, %d in the file", shorten(key(line)), oldBlank, fileBlank)
			}
		}
		if fileLine != line {
			difference += fmt.Sprintf("\n  patch: %s\n  file:  %s", shorten(line), shorten(fileLine))
		}
		if difference == "" {
			continue
		}
		if shown == 6 {
			builder.WriteString("\n  ...")
			break
		}
		builder.WriteString(difference)
		shown++
	}
	return builder.String()
}

// shorten bounds a quoted line, so a minified file cannot flood the message.
func shorten(line string) string {
	if len(line) <= 200 {
		return line
	}
	cut := 200
	for cut > 0 && !utf8.RuneStart(line[cut]) {
		cut--
	}
	return line[:cut] + "..."
}

// edit is the outcome of placing one hunk: the note to report, and whether the hunk was found already applied.
type edit struct {
	note    string
	skipped bool
}

// state is one file while a patch is planned: its current lines and the position after the last placed hunk.
type state struct {
	file   document
	cursor int
	// ranges are the changed lines in the new file, 0-based and inclusive, kept up to date as later edits shift them. A pure deletion has last = first - 1.
	ranges [][2]int
}

// shift moves recorded ranges that lie after a replacement at position of removed lines by added lines.
func (current *state) shift(position, removed, added int) {
	for index := range current.ranges {
		if current.ranges[index][0] >= position+removed {
			current.ranges[index][0] += added - removed
			current.ranges[index][1] += added - removed
		}
	}
}

// replace swaps removed file lines at position for output lines and records the changed range.
func (current *state) replace(position, removed int, output, endings []string, changed [2]int) {
	current.shift(position, removed, len(output))
	lines := append(append(append([]string{}, current.file.lines[:position]...), output...), current.file.lines[position+removed:]...)
	allEndings := append(append(append([]string{}, current.file.endings[:position]...), endings...), current.file.endings[position+removed:]...)
	// The old last line may have had no ending; once other lines follow it, it needs one.
	for index := 0; index < len(allEndings)-1; index++ {
		if allEndings[index] == "" {
			allEndings[index] = current.file.eol
		}
	}
	current.file.lines, current.file.endings = lines, allEndings
	current.ranges = append(current.ranges, changed)
	current.cursor = position + len(output)
}

// applyLines writes a line-based hunk at a placement. Context lines keep the file's text, so a tolerant match never rewrites a line the hunk does not change.
func (current *state) applyLines(lines []Line, found placement) {
	var output, endings []string
	first, last := -1, -1
	index := found.position
	for _, line := range lines {
		switch line.Kind {
		case ' ':
			output = append(output, current.file.lines[index])
			endings = append(endings, current.file.endings[index])
			index++
		case '-':
			index++
			if first < 0 {
				first = found.position + len(output)
			}
		case '+':
			if first < 0 {
				first = found.position + len(output)
			}
			last = found.position + len(output)
			output = append(output, found.indent.apply(line.Text))
			endings = append(endings, current.file.eol)
		}
	}
	if first < 0 {
		first = found.position
	}
	if last < first {
		last = first - 1
	}
	current.replace(found.position, index-found.position, output, endings, [2]int{first, last})
}

// placeLoose is the last step of the ladder for hunk lines: it places them with blank-line counts ignored and returns the lines rewritten to the file's blank lines. As for exact matches, a hunk with an @@ line takes the first match after it, or one that starts at the anchor line itself.
func placeLoose(file document, lines []Line, start int, anchored bool) (placement, []Line, []int, bool) {
	positions, rewrites := looseBlankLines(file, lines, start)
	if len(positions) == 0 && anchored {
		positions, rewrites = looseBlankLines(file, lines, start-1)
	}
	switch {
	case len(positions) == 0:
		return placement{}, nil, nil, false
	case len(positions) > 1 && !anchored:
		return placement{}, nil, positions, false
	}
	return placement{position: positions[0], step: blankLines}, rewrites[0], nil, true
}

// withoutMark drops the byte order mark from the first old and the first new line of a hunk for a file that starts with one, because git prints it as a part of the line. It reports whether the hunk removes the mark from the file.
func (file document) withoutMark(lines []Line) ([]Line, bool) {
	if file.mark == "" {
		return lines, false
	}
	lines = slices.Clone(lines)
	firstOld := slices.IndexFunc(lines, func(line Line) bool { return line.Kind != '+' })
	firstNew := slices.IndexFunc(lines, func(line Line) bool { return line.Kind != '-' })
	marked := func(index int) bool { return index >= 0 && strings.HasPrefix(lines[index].Text, file.mark) }
	removes := marked(firstOld) && !marked(firstNew)
	for _, index := range []int{firstOld, firstNew} {
		if index >= 0 {
			lines[index].Text = strings.TrimPrefix(lines[index].Text, file.mark)
		}
	}
	return lines, removes
}

// placeHunk places one hunk of an apply_patch or unified diff change, in order after the previous hunk.
func (current *state) placeHunk(path string, hunk Hunk) (edit, error) {
	lines, removesMark := current.file.withoutMark(hunk.Lines)
	hunk.Lines = lines
	result, err := current.placeLines(path, hunk)
	if err == nil && !result.skipped && removesMark {
		current.file.mark = ""
	}
	return result, err
}

// placeLines is placeHunk for lines without a byte order mark.
func (current *state) placeLines(path string, hunk Hunk) (edit, error) {
	old, new := sides(hunk.Lines)
	start, anchored := current.cursor, len(hunk.Anchors) > 0
	for _, anchor := range hunk.Anchors {
		position := findAnchor(current.file, anchor, start)
		if position < 0 {
			return edit{}, &NotFitError{Message: fmt.Sprintf("%s hunk %d: the @@ line %q was not found after the previous hunk", path, hunk.Number, anchor)}
		}
		start = position + 1
	}
	if len(old) == 0 {
		// A hunk without old lines can only mean "add at the end", as in Codex.
		current.applyLines(hunk.Lines, placement{position: len(current.file.lines)})
		return edit{}, nil
	}
	if hunk.EndOfFile {
		if position := len(current.file.lines) - len(old); position >= start {
			for step := exact; step <= punctuation; step++ {
				if matchesAt(current.file, old, position, step) {
					found := placement{position: position, step: step}
					current.applyLines(hunk.Lines, found)
					return edit{note: found.note()}, nil
				}
			}
			if change, ok := indentAt(current.file, old, position); ok {
				found := placement{position: position, step: indentation, indent: change}
				current.applyLines(hunk.Lines, found)
				return edit{note: found.note()}, nil
			}
		}
	}
	found, ambiguous, ok := locate(current.file, old, start, anchored)
	if !ok && len(ambiguous) == 0 && anchored {
		// Models often repeat the line they named in the @@ line as the hunk's first old line, so the hunk may also start at the anchor line itself.
		found, ambiguous, ok = locate(current.file, old, start-1, anchored)
	}
	lines := hunk.Lines
	if !ok && len(ambiguous) == 0 {
		found, lines, ambiguous, ok = placeLoose(current.file, hunk.Lines, start, anchored)
	}
	if len(ambiguous) > 0 {
		return edit{}, &NotFitError{Message: fmt.Sprintf("%s hunk %d fits at lines %s.\nAdd unchanged lines around the change, or an @@ line with the enclosing function or class, so it fits at one place.", path, hunk.Number, lineNumbers(ambiguous))}
	}
	if ok {
		current.applyLines(lines, found)
		return edit{note: found.note()}, nil
	}
	if done, ok := current.alreadyApplied(old, new, start); ok {
		return done, nil
	}
	if strippedLines, position, ok := stripGutterHunk(current.file, hunk.Lines, start); ok {
		current.applyLines(strippedLines, placement{position: position, step: exact})
		return edit{note: "stripped pasted line-number gutter"}, nil
	}
	if !anchored && start > 0 {
		if _, _, earlier := locate(current.file, old, 0, true); earlier {
			return edit{}, &NotFitError{Message: fmt.Sprintf("%s hunk %d fits only before the previous hunk; write the hunks of a file in the order of the file", path, hunk.Number)}
		}
	}
	return edit{}, &NotFitError{Message: fmt.Sprintf("%s hunk %d does not fit.\n%s", path, hunk.Number, closest(current.file, old))}
}

// alreadyApplied reports a hunk whose new lines are present exactly once while its old lines are not, so resending a patch after a partial success applies nothing twice.
func (current *state) alreadyApplied(old, new []string, start int) (edit, bool) {
	if len(new) == 0 || strings.Join(old, "\n") == strings.Join(new, "\n") {
		return edit{}, false
	}
	// Old lines that are still in the file, even outside the part searched, mean the hunk is in the wrong place, not that it is done. Claiming it was applied would make the model stop with the edit missing.
	if _, _, present := locate(current.file, old, 0, true); present {
		return edit{}, false
	}
	for step := exact; step <= punctuation; step++ {
		positions := find(current.file, new, start, step)
		if len(positions) == 1 {
			current.cursor = positions[0] + len(new)
			return edit{note: "already applied; skipped", skipped: true}, true
		}
		if len(positions) > 1 {
			return edit{}, false
		}
	}
	return edit{}, false
}

// diffLines aligns old and new lines with a longest common subsequence, so the unchanged lines of a search_replace block keep the file's text like the context lines of a diff. A very large block falls back to removing every old line and adding every new one.
func diffLines(old, new []string) []Line {
	var result []Line
	if len(old)*len(new) > 4_000_000 {
		for _, line := range old {
			result = append(result, Line{Kind: '-', Text: line})
		}
		for _, line := range new {
			result = append(result, Line{Kind: '+', Text: line})
		}
		return result
	}
	table := make([][]int, len(old)+1)
	for index := range table {
		table[index] = make([]int, len(new)+1)
	}
	for oldIndex := len(old) - 1; oldIndex >= 0; oldIndex-- {
		for newIndex := len(new) - 1; newIndex >= 0; newIndex-- {
			if old[oldIndex] == new[newIndex] {
				table[oldIndex][newIndex] = table[oldIndex+1][newIndex+1] + 1
			} else {
				table[oldIndex][newIndex] = max(table[oldIndex+1][newIndex], table[oldIndex][newIndex+1])
			}
		}
	}
	oldIndex, newIndex := 0, 0
	for oldIndex < len(old) && newIndex < len(new) {
		switch {
		case old[oldIndex] == new[newIndex]:
			result = append(result, Line{Kind: ' ', Text: old[oldIndex]})
			oldIndex++
			newIndex++
		case table[oldIndex+1][newIndex] >= table[oldIndex][newIndex+1]:
			result = append(result, Line{Kind: '-', Text: old[oldIndex]})
			oldIndex++
		default:
			result = append(result, Line{Kind: '+', Text: new[newIndex]})
			newIndex++
		}
	}
	for ; oldIndex < len(old); oldIndex++ {
		result = append(result, Line{Kind: '-', Text: old[oldIndex]})
	}
	for ; newIndex < len(new); newIndex++ {
		result = append(result, Line{Kind: '+', Text: new[newIndex]})
	}
	return result
}

// blockResult is how one split of a search_replace block fits.
type blockResult struct {
	split     Split
	found     placement
	substring []int
	// lines are the block as hunk lines when the blank-line step placed it, rewritten to the file's blank lines.
	lines     []Line
	ambiguous []int
	fits      bool
}

// tryBlock looks for one split in the whole file: whole lines at every step first, then a unique part of the text, and last whole lines with blank-line counts ignored.
func (current *state) tryBlock(split Split) blockResult {
	result := blockResult{split: split}
	found, ambiguous, ok := locate(current.file, split.Search, 0, false)
	if ok {
		result.found, result.fits = found, true
		return result
	}
	if len(ambiguous) > 0 {
		result.ambiguous = ambiguous
		return result
	}
	span, lines := current.findSubstring(strings.Join(split.Search, "\n"))
	result.substring, result.ambiguous, result.fits = span, lines, span != nil
	if result.fits || len(result.ambiguous) > 0 {
		return result
	}
	found, rewritten, ambiguous, ok := placeLoose(current.file, diffLines(split.Search, split.Replace), 0, false)
	result.found, result.lines, result.ambiguous, result.fits = found, rewritten, ambiguous, ok
	return result
}

// findSubstring finds search as part of the file's text, exactly or after mapping Unicode punctuation. It returns the byte span in the file's text, or the 0-based lines of every match when there is more than one.
func (current *state) findSubstring(search string) ([]int, []int) {
	if search == "" {
		return nil, nil
	}
	content := current.file.String()
	if current.file.eol == "\r\n" {
		search = strings.ReplaceAll(search, "\n", "\r\n")
	}
	for _, mapped := range []bool{false, true} {
		haystack, needle := content, search
		if mapped {
			haystack, needle = toASCII(content), toASCII(search)
		}
		var starts []int
		for offset := 0; ; {
			index := strings.Index(haystack[offset:], needle)
			if index < 0 {
				break
			}
			starts = append(starts, offset+index)
			offset += index + 1
		}
		if len(starts) == 0 {
			continue
		}
		if len(starts) > 1 {
			lines := make([]int, len(starts))
			for index, start := range starts {
				lines[index] = strings.Count(haystack[:start], "\n")
			}
			return nil, lines
		}
		start, end := starts[0], starts[0]+len(needle)
		if mapped {
			// The mapping keeps the rune count, so the span is moved back to the original text by counting runes.
			start = byteOffset(content, utf8.RuneCountInString(haystack[:start]))
			end = byteOffset(content, utf8.RuneCountInString(haystack[:end]))
		}
		return []int{start, end}, nil
	}
	return nil, nil
}

// byteOffset returns the byte offset of the rune at index runes in text.
func byteOffset(text string, runes int) int {
	offset := 0
	for count := 0; count < runes && offset < len(text); count++ {
		_, size := utf8.DecodeRuneInString(text[offset:])
		offset += size
	}
	return offset
}

// placeBlock places a search_replace block. A block with several ======= lines is read once per candidate separator, from the last to the first, and the first reading whose SEARCH part fits the file applies: the longest SEARCH part that fits explains the most of the file, so the ======= lines it contains are the file's own.
func (current *state) placeBlock(path string, hunk Hunk, blockNumber int) (edit, error) {
	var result blockResult
	if len(hunk.Splits) == 1 {
		result = current.tryBlock(hunk.Splits[0])
	} else {
		found := false
		for index := len(hunk.Splits) - 1; index >= 0 && !found; index-- {
			result = current.tryBlock(hunk.Splits[index])
			found = result.fits
		}
		if !found {
			lines := make([]string, len(hunk.Separators))
			for index, line := range hunk.Separators {
				lines[index] = fmt.Sprint(line)
			}
			return edit{}, &MalformedError{Message: fmt.Sprintf("%s block %d has several ======= lines (patch lines %s), and no way to read them fits the file. Use the apply_patch format, which has no separator line, for text that contains =======.", path, blockNumber, strings.Join(lines, ", "))}
		}
	}
	switch {
	case result.fits && result.lines != nil:
		current.applyLines(result.lines, result.found)
		return edit{note: result.found.note()}, nil
	case result.fits && result.substring == nil:
		current.applyLines(diffLines(result.split.Search, result.split.Replace), result.found)
		return edit{note: result.found.note()}, nil
	case result.fits:
		current.applySubstring(result.substring, strings.Join(result.split.Replace, "\n"))
		return edit{note: "matched part of a line"}, nil
	case len(result.ambiguous) > 0:
		return edit{}, &NotFitError{Message: fmt.Sprintf("%s block %d fits at lines %s.\nAdd unchanged lines to both the SEARCH and the REPLACE part, so it fits at one place.", path, blockNumber, lineNumbers(result.ambiguous))}
	}
	old, new := result.split.Search, result.split.Replace
	if done, ok := current.alreadyApplied(old, new, 0); ok {
		return done, nil
	}
	// A short replacement may occur by chance, so only a distinctive one counts as already applied.
	replacement := strings.Join(new, "\n")
	if span, _ := current.findSubstring(replacement); span != nil && len(strings.TrimSpace(replacement)) >= 12 {
		return edit{note: "already applied; skipped", skipped: true}, nil
	}
	if strippedSearch, strippedReplace, position, ok := stripGutterBlock(current.file, old, new); ok {
		current.applyLines(diffLines(strippedSearch, strippedReplace), placement{position: position, step: exact})
		return edit{note: "stripped pasted line-number gutter"}, nil
	}
	return edit{}, &NotFitError{Message: fmt.Sprintf("%s block %d does not fit; the SEARCH part must match the file exactly once.\n%s", path, blockNumber, closest(current.file, old))}
}

// lineGutterPattern matches a pasted cat -n or nl -ba line-number prefix: optional leading spaces, a 1-based line number, and either a tab, two or more spaces before text, or trailing whitespace on a blank line.
var lineGutterPattern = regexp.MustCompile(`^[ ]*([1-9][0-9]*)(?:\t(.*)|[ ]{2,}(.*)|[ ]*)$`)

// parseGutterLine extracts a 1-based line number and the remaining line text from a line copied from cat -n or nl -ba.
func parseGutterLine(line string) (int, string, bool) {
	match := lineGutterPattern.FindStringSubmatch(line)
	if match == nil {
		return 0, "", false
	}
	number, err := strconv.Atoi(match[1])
	if err != nil || number < 1 {
		return 0, "", false
	}
	rest := match[2]
	if rest == "" {
		rest = match[3]
	}
	return number, rest, true
}

// stripGutterOld checks whether every line in old starts with a consecutive 1-based line-number gutter that matches file at those exact line numbers (at or after minPosition). It returns the stripped lines and 0-based start position.
func stripGutterOld(file document, old []string, minPosition int) ([]string, int, bool) {
	if len(old) == 0 {
		return nil, 0, false
	}
	stripped := make([]string, len(old))
	firstNumber := 0
	for index, line := range old {
		number, text, ok := parseGutterLine(line)
		if !ok {
			return nil, 0, false
		}
		if index == 0 {
			firstNumber = number
		} else if number != firstNumber+index {
			return nil, 0, false
		}
		stripped[index] = text
	}
	position := firstNumber - 1
	if position < minPosition || position+len(stripped) > len(file.lines) {
		return nil, 0, false
	}
	for step := exact; step <= punctuation; step++ {
		if matchesAt(file, stripped, position, step) {
			return stripped, position, true
		}
	}
	return nil, 0, false
}

// stripGutterOptional strips a line-number gutter from lines only when every line carries one; otherwise it returns lines unchanged.
func stripGutterOptional(lines []string) []string {
	if len(lines) == 0 {
		return lines
	}
	stripped := make([]string, len(lines))
	for index, line := range lines {
		_, text, ok := parseGutterLine(line)
		if !ok {
			return lines
		}
		stripped[index] = text
	}
	return stripped
}

// stripGutterHunk checks whether a failed hunk's old lines carry a consecutive line-number gutter matching file at those line numbers. When they do, it returns a copy of lines with the gutter stripped from the old lines (and from added lines if every added line also carries a gutter) and the 0-based start position.
func stripGutterHunk(file document, lines []Line, minPosition int) ([]Line, int, bool) {
	var oldLines []string
	var addedLines []string
	for _, line := range lines {
		if line.Kind != '+' {
			oldLines = append(oldLines, line.Text)
		} else {
			addedLines = append(addedLines, line.Text)
		}
	}
	strippedOld, position, ok := stripGutterOld(file, oldLines, minPosition)
	if !ok {
		return nil, 0, false
	}
	strippedAdded := stripGutterOptional(addedLines)
	rewritten := make([]Line, len(lines))
	oldIndex, addIndex := 0, 0
	for index, line := range lines {
		if line.Kind != '+' {
			rewritten[index] = Line{Kind: line.Kind, Text: strippedOld[oldIndex]}
			oldIndex++
		} else {
			rewritten[index] = Line{Kind: line.Kind, Text: strippedAdded[addIndex]}
			addIndex++
		}
	}
	return rewritten, position, true
}

// stripGutterBlock checks whether a failed SEARCH/REPLACE block's search lines carry a consecutive line-number gutter matching file at those exact line numbers. When they do, it returns the stripped search and replace lines (stripping replace only when every replace line also has a gutter) and the 0-based start position.
func stripGutterBlock(file document, search, replace []string) ([]string, []string, int, bool) {
	strippedSearch, position, ok := stripGutterOld(file, search, 0)
	if !ok {
		return nil, nil, 0, false
	}
	return strippedSearch, stripGutterOptional(replace), position, true
}

// applySubstring replaces a byte span of the file's text and records the lines it touched.
func (current *state) applySubstring(span []int, replacement string) {
	content := current.file.String()
	if current.file.eol == "\r\n" {
		replacement = strings.ReplaceAll(replacement, "\n", "\r\n")
	}
	firstLine := strings.Count(content[:span[0]], "\n")
	removed := strings.Count(content[span[0]:span[1]], "\n")
	added := strings.Count(replacement, "\n")
	current.shift(firstLine, removed+1, added+1)
	eol, finalNewline := current.file.eol, current.file.finalNewline
	current.file = parseDocument(content[:span[0]] + replacement + content[span[1]:])
	current.file.eol, current.file.finalNewline = eol, finalNewline
	current.ranges = append(current.ranges, [2]int{firstLine, firstLine + added})
}

// rangesText formats the changed ranges of a file in file order, such as "lines 4-5, 9".
func rangesText(ranges [][2]int) string {
	sorted := append([][2]int{}, ranges...)
	sort.Slice(sorted, func(left, right int) bool { return sorted[left][0] < sorted[right][0] })
	var parts []string
	for _, span := range sorted {
		switch {
		case span[1] < span[0]:
			parts = append(parts, fmt.Sprintf("removed at line %d", span[0]+1))
		case span[0] == span[1]:
			parts = append(parts, fmt.Sprintf("line %d", span[0]+1))
		default:
			parts = append(parts, fmt.Sprintf("lines %d-%d", span[0]+1, span[1]+1))
		}
	}
	return strings.Join(parts, ", ")
}
