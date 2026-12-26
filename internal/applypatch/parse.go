// Package applypatch applies edits that a model writes as text: the Codex envelope (apply_patch), Aider's SEARCH/REPLACE blocks (search_replace) and unified diffs. Every format becomes the same list of file changes, so placing, checking and writing are shared, and a patch either fits every file or changes nothing.
package applypatch

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Format names an input format. The first two are also the values of the edit_format model setting.
type Format string

// The formats the command accepts. FormatUnified is accepted from every model but shown to none.
const (
	FormatApplyPatch    Format = "apply_patch"
	FormatSearchReplace Format = "search_replace"
	FormatUnified       Format = "unified_diff"
	// FormatNone stands in for the edit format of a run whose model does not get apply_patch (tools.apply_patch is false). It is not empty, because an empty format in an older conversation means that none was recorded.
	FormatNone Format = "none"
)

// Kind is what a change does to its file.
type Kind int

// The kinds of change. An update can also move the file.
const (
	Add Kind = iota
	Delete
	Update
)

// Change is one operation on one file. A patch may hold several changes for the same path; they apply in order, each to the result of the previous one.
type Change struct {
	Kind Kind
	Path string
	// MoveTo is the new path of an update that renames its file, empty otherwise.
	MoveTo string
	// Content is the full text of an added file.
	Content string
	// Executable is set for an added file that git marks as a program.
	Executable bool
	Hunks      []Hunk
}

// Line is one line of a hunk. Kind is ' ' for an unchanged context line, '-' for a removed line and '+' for an added line.
type Line struct {
	Kind byte
	Text string
	// bare marks an empty line written without its leading space. At the start or end of a hunk it is usually a separator the model added between parts, so trimHunks drops it there.
	bare bool
}

// Hunk is one edit inside a file: old lines that become new lines.
type Hunk struct {
	// Number counts the hunks of one change from 1, so messages can name the hunk the model wrote.
	Number int
	// Anchors are @@ lines, such as a function signature, that are found in order before the hunk is searched after them.
	Anchors []string
	Lines   []Line
	// EndOfFile is set by *** End of File: the hunk is tried at the end of the file first.
	EndOfFile bool
	// FinalNewline is set by a unified diff's "\ No newline at end of file" marker: false when the new file ends without a newline.
	FinalNewline *bool
	// Splits holds the old and new text of a search_replace block, one pair per way to read its ======= lines. A block is searched in the whole file and may match part of a line.
	Splits []Split
	// Separators are the patch line numbers of a block's ======= lines, named when no single split fits.
	Separators []int
}

// Split is one reading of a search_replace block. The parts are kept as lines, because joined text cannot tell a part with no lines from a part with one empty line.
type Split struct {
	Search  []string
	Replace []string
}

// block reports whether the hunk came from a search_replace block.
func (hunk Hunk) block() bool { return len(hunk.Splits) > 0 }

// MalformedError is a patch that cannot be read. It exits 2, unlike a readable patch that does not fit the files.
type MalformedError struct{ Message string }

// Error returns the message.
func (err *MalformedError) Error() string { return err.Message }

// malformed builds a MalformedError at a 1-based line of the patch.
func malformed(line int, format string, arguments ...any) error {
	return &MalformedError{Message: fmt.Sprintf("line %d: ", line) + fmt.Sprintf(format, arguments...)}
}

// formatHelp is the end of every message about a patch that matches no format, so the model sees the three shapes it may write.
const formatHelp = "start the patch with \"*** Begin Patch\", with a path line followed by \"<<<<<<< SEARCH\", or with a unified diff header \"--- a/PATH\". Run apply_patch --help for the formats"

// heredocPattern matches a heredoc opening that a model sometimes puts inside the patch itself, with or without the command name.
var heredocPattern = regexp.MustCompile(`^\s*(?:apply_?patch\s+)?<<-?\s*['"]?([A-Za-z_][A-Za-z0-9_]*)['"]?\s*$`)

// unifiedHeader matches the line numbers of a unified diff hunk header, which models sometimes write after @@ in the apply_patch format.
var unifiedHeader = regexp.MustCompile(`^-\d+(,\d+)? \+\d+(,\d+)? @@`)

// trimBlank moves first and last past blank lines at both ends. At the end only fully empty lines go, because a last line of one space is a unified diff's context line for an empty line in the file.
func trimBlank(lines []string, first, last int) (int, int) {
	for first <= last && strings.TrimSpace(lines[first]) == "" {
		first++
	}
	for last >= first && lines[last] == "" {
		last--
	}
	return first, last
}

// unwrap removes what models put around a patch: a heredoc opening and its delimiter, as Codex accepts, and a Markdown code fence. Both may nest, so the loop runs until neither applies.
func unwrap(lines []string, first, last int) (int, int) {
	for {
		first, last = trimBlank(lines, first, last)
		if first >= last {
			return first, last
		}
		opening, closing := strings.TrimSpace(lines[first]), strings.TrimSpace(lines[last])
		if match := heredocPattern.FindStringSubmatch(opening); match != nil && closing == match[1] {
			first, last = first+1, last-1
			continue
		}
		if strings.HasPrefix(opening, "```") && closing == "```" {
			first, last = first+1, last-1
			continue
		}
		return first, last
	}
}

// Parse reads a patch in any accepted format and reports which one it was. It accepts what models commonly wrap around or get slightly wrong in a patch, as long as the meaning stays certain.
func Parse(text string) ([]Change, Format, error) {
	text = strings.ReplaceAll(strings.TrimPrefix(text, "\ufeff"), "\r\n", "\n")
	// A patch passed as one quoted argument sometimes arrives with \n written as two characters. Without a single real newline there is no other way to read it.
	if !strings.Contains(strings.TrimSpace(text), "\n") && strings.Contains(text, `\n`) {
		text = strings.NewReplacer(`\n`, "\n", `\t`, "\t").Replace(text)
	}
	lines := strings.Split(text, "\n")
	first, last := unwrap(lines, 0, len(lines)-1)
	if first > last {
		return nil, "", &MalformedError{Message: "the patch is empty; " + formatHelp}
	}
	body := lines[first : last+1]
	opening := strings.TrimSpace(body[0])
	var changes []Change
	var format Format
	var err error
	switch {
	case opening == "*** Begin Patch":
		format = FormatApplyPatch
		changes, err = parseEnvelope(body, first)
	// A patch that starts with its first file marker lacks only the opening line, which carries no information.
	case strings.HasPrefix(opening, "*** Update File:") || strings.HasPrefix(opening, "*** Add File:") || strings.HasPrefix(opening, "*** Delete File:"):
		format = FormatApplyPatch
		changes, err = parseEnvelope(append([]string{"*** Begin Patch"}, body...), first-1)
	case strings.HasPrefix(body[0], "diff --git ") || strings.HasPrefix(body[0], "--- "):
		format = FormatUnified
		changes, err = parseUnified(body, first)
	case hasSearchMarker(body):
		format = FormatSearchReplace
		changes, err = parseBlocks(body, first)
	default:
		return nil, "", &MalformedError{Message: "unrecognized patch; " + formatHelp}
	}
	if err != nil {
		return nil, format, err
	}
	trimHunks(changes)
	return changes, format, nil
}

// cleanPath checks a path from the patch. Paths are relative to the working directory or absolute, as in any shell command.
func cleanPath(path string, line int) (string, error) {
	// Models sometimes quote a path or mark it as code; no real path starts and ends with those characters.
	path = strings.Trim(strings.TrimSpace(path), "\"'`")
	if path == "" {
		return "", malformed(line, "the file path is missing")
	}
	return filepath.Clean(path), nil
}

// envelopeMarker returns the value after a "*** NAME:" marker, ignoring surrounding whitespace as Codex does.
func envelopeMarker(line, name string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "*** "+name+":") {
		return "", false
	}
	return strings.TrimSpace(strings.TrimPrefix(trimmed, "*** "+name+":")), true
}

// parseEnvelope reads the Codex format. offset is the index of the first line within the original text, for line numbers in messages.
func parseEnvelope(lines []string, offset int) ([]Change, error) {
	parser := envelope{}
	for index := 1; index < len(lines); index++ {
		raw, number := lines[index], offset+index+1
		if strings.TrimSpace(raw) == "*** End Patch" {
			if err := parser.finish(); err != nil {
				return nil, err
			}
			for _, rest := range lines[index+1:] {
				if strings.TrimSpace(rest) != "" {
					return nil, malformed(number, "text after *** End Patch")
				}
			}
			return parser.changes, nil
		}
		handled, err := parser.marker(raw, number)
		if err != nil {
			return nil, err
		}
		if !handled {
			if err = parser.body(raw, number); err != nil {
				return nil, err
			}
		}
	}
	// A patch cut off before its end marker may be missing hunks, so applying the part that arrived could leave a half-made change.
	return nil, &MalformedError{Message: "the patch does not end with *** End Patch"}
}

// envelope holds the state of parseEnvelope: the finished changes, the change being read and its open hunk.
type envelope struct {
	changes []Change
	current *Change
	hunk    *Hunk
}

// finish checks the change being read and adds it to the finished ones.
func (parser *envelope) finish() error {
	current := parser.current
	if current == nil {
		return nil
	}
	if current.Kind == Update && len(current.Hunks) == 0 && current.MoveTo == "" {
		return &MalformedError{Message: fmt.Sprintf("*** Update File: %s has no hunks", current.Path)}
	}
	for _, candidate := range current.Hunks {
		if len(candidate.Lines) == 0 {
			return &MalformedError{Message: fmt.Sprintf("%s hunk %d has no lines", current.Path, candidate.Number)}
		}
	}
	parser.changes = append(parser.changes, *current)
	parser.current, parser.hunk = nil, nil
	return nil
}

// start finishes the change being read and begins a new one of kind for path.
func (parser *envelope) start(kind Kind, path string, line int) error {
	if err := parser.finish(); err != nil {
		return err
	}
	cleaned, err := cleanPath(path, line)
	if err != nil {
		return err
	}
	parser.current = &Change{Kind: kind, Path: cleaned}
	return nil
}

// fileMarkers maps the markers that begin a change to the kind of change they begin.
var fileMarkers = []struct {
	name string
	kind Kind
}{{"Add File", Add}, {"Delete File", Delete}, {"Update File", Update}}

// marker handles a "*** " marker line other than the end of the patch, and reports whether raw was one.
func (parser *envelope) marker(raw string, number int) (bool, error) {
	if _, ok := envelopeMarker(raw, "Environment ID"); ok {
		return true, nil
	}
	for _, marker := range fileMarkers {
		if path, ok := envelopeMarker(raw, marker.name); ok {
			return true, parser.start(marker.kind, path, number)
		}
	}
	if path, ok := envelopeMarker(raw, "Move to"); ok {
		current := parser.current
		if current == nil || current.Kind != Update || len(current.Hunks) > 0 {
			return true, malformed(number, "*** Move to: must follow *** Update File: directly")
		}
		cleaned, err := cleanPath(path, number)
		current.MoveTo = cleaned
		return true, err
	}
	if strings.TrimSpace(raw) == "*** End of File" {
		if parser.hunk == nil || len(parser.hunk.Lines) == 0 {
			return true, malformed(number, "*** End of File must close a hunk")
		}
		parser.hunk.EndOfFile = true
		parser.hunk = nil
		return true, nil
	}
	return false, nil
}

// body handles a line inside a change: the content of an added file, nothing for a deleted one, and hunk headers and lines for an update.
func (parser *envelope) body(raw string, number int) error {
	trimmed := strings.TrimSpace(raw)
	if parser.current == nil {
		if trimmed == "" {
			return nil
		}
		return malformed(number, "expected *** Add File:, *** Update File: or *** Delete File:, got %q", trimmed)
	}
	switch parser.current.Kind {
	case Add:
		// A model often leaves the + off a blank line of a new file; there is nothing else it could mean.
		if raw == "" {
			parser.current.Content += "\n"
			return nil
		}
		if raw[0] != '+' {
			return malformed(number, "every line of an added file starts with +")
		}
		parser.current.Content += raw[1:] + "\n"
	case Delete:
		if trimmed != "" {
			return malformed(number, "*** Delete File: takes no lines")
		}
	case Update:
		return parser.update(raw, number)
	}
	return nil
}

// update handles a line of an updated file: an @@ header that opens a hunk or narrows its search, or a line of the open hunk.
func (parser *envelope) update(raw string, number int) error {
	current := parser.current
	if strings.HasPrefix(raw, "@@") {
		// Consecutive @@ lines narrow the search step by step, for example a class and then a method.
		if parser.hunk == nil || len(parser.hunk.Lines) > 0 {
			current.Hunks = append(current.Hunks, Hunk{Number: len(current.Hunks) + 1})
			parser.hunk = &current.Hunks[len(current.Hunks)-1]
		}
		anchor := strings.TrimSpace(raw[2:])
		// Unified diff line numbers say nothing about where the hunk goes, since hunks are placed by content.
		if anchor != "" && !unifiedHeader.MatchString(anchor) {
			parser.hunk.Anchors = append(parser.hunk.Anchors, anchor)
		}
		return nil
	}
	if parser.hunk == nil {
		if len(current.Hunks) > 0 && current.Hunks[len(current.Hunks)-1].EndOfFile {
			return malformed(number, "no lines may follow *** End of File in the same hunk; start a new hunk with @@")
		}
		// Codex accepts a first hunk without an @@ line.
		current.Hunks = append(current.Hunks, Hunk{Number: len(current.Hunks) + 1})
		parser.hunk = &current.Hunks[len(current.Hunks)-1]
	}
	line, err := hunkLine(raw, number)
	if err != nil {
		return err
	}
	parser.hunk.Lines = append(parser.hunk.Lines, line)
	return nil
}

// hunkLine reads one line of an update hunk. An empty line counts as an empty context line, because models often drop the leading space of a blank line.
func hunkLine(raw string, number int) (Line, error) {
	if raw == "" {
		return Line{Kind: ' ', bare: true}, nil
	}
	switch raw[0] {
	case ' ', '-', '+':
		return Line{Kind: raw[0], Text: raw[1:]}, nil
	}
	return Line{}, malformed(number, "a hunk line starts with a space (unchanged), - (removed) or + (added), got %q", raw)
}

// trimHunks drops bare empty lines at the start and end of every hunk. They are context lines at most, and context only helps to place a hunk, so dropping them never changes what the hunk writes; keeping them would make a hunk fail on the blank line a model put before the next marker.
func trimHunks(changes []Change) {
	for changeIndex := range changes {
		for hunkIndex := range changes[changeIndex].Hunks {
			lines := changes[changeIndex].Hunks[hunkIndex].Lines
			for len(lines) > 0 && lines[0].bare {
				lines = lines[1:]
			}
			for len(lines) > 0 && lines[len(lines)-1].bare {
				lines = lines[:len(lines)-1]
			}
			changes[changeIndex].Hunks[hunkIndex].Lines = lines
		}
	}
}

// The search_replace markers, with the 5 to 9 characters Aider accepts.
var (
	searchMarker  = regexp.MustCompile(`^<{5,9} ?SEARCH>?\s*$`)
	dividerMarker = regexp.MustCompile(`^={5,9}\s*$`)
	replaceMarker = regexp.MustCompile(`^>{5,9} ?REPLACE\s*$`)
)

// hasSearchMarker reports whether any line opens a search_replace block.
func hasSearchMarker(lines []string) bool {
	for _, line := range lines {
		if searchMarker.MatchString(line) {
			return true
		}
	}
	return false
}

// parseBlocks reads search_replace blocks. Each block becomes its own change, so several blocks for one file apply one after another, as in Aider.
func parseBlocks(lines []string, offset int) ([]Change, error) {
	var changes []Change
	path := ""
	for index := 0; index < len(lines); index++ {
		raw, number := lines[index], offset+index+1
		trimmed := strings.TrimSpace(raw)
		if !searchMarker.MatchString(raw) {
			// Fences and blank lines may surround a block; any other line names the file of the next block.
			if trimmed != "" && !strings.HasPrefix(trimmed, "```") {
				if replaceMarker.MatchString(raw) || dividerMarker.MatchString(raw) {
					return nil, malformed(number, "%q outside a block; every block starts with <<<<<<< SEARCH", trimmed)
				}
				// A Markdown heading or emphasis around the path is decoration, as in "### src/a.py" or "**a.py**:".
				path = strings.TrimSuffix(strings.Trim(strings.TrimSuffix(strings.TrimLeft(trimmed, "# "), ":"), "`*"), ":")
			}
			continue
		}
		if path == "" {
			return nil, malformed(number, "name the file on the line before <<<<<<< SEARCH")
		}
		cleaned, err := cleanPath(path, number)
		if err != nil {
			return nil, err
		}
		end := index + 1
		for end < len(lines) && !replaceMarker.MatchString(lines[end]) {
			if searchMarker.MatchString(lines[end]) {
				return nil, malformed(offset+end+1, "a new <<<<<<< SEARCH before the >>>>>>> REPLACE of the block at line %d", number)
			}
			end++
		}
		if end == len(lines) {
			return nil, malformed(number, "the block has no >>>>>>> REPLACE line")
		}
		body := lines[index+1 : end]
		hunk := Hunk{Number: 1}
		for position, line := range body {
			if dividerMarker.MatchString(line) {
				hunk.Separators = append(hunk.Separators, offset+index+2+position)
				hunk.Splits = append(hunk.Splits, Split{Search: body[:position], Replace: body[position+1:]})
			}
		}
		if len(hunk.Splits) == 0 {
			return nil, malformed(number, "the block has no ======= line between the old and the new text")
		}
		// Only a SEARCH with no lines creates a file. One empty line joins to the same empty text, but it is an edit that searches for a blank line.
		if len(hunk.Splits) == 1 && dividerMarker.MatchString(body[0]) {
			content := ""
			if replace := hunk.Splits[0].Replace; len(replace) > 0 {
				content = strings.Join(replace, "\n") + "\n"
			}
			changes = append(changes, Change{Kind: Add, Path: cleaned, Content: content})
		} else {
			changes = append(changes, Change{Kind: Update, Path: cleaned, Hunks: []Hunk{hunk}})
		}
		index = end
	}
	return changes, nil
}

// withoutSide drops the a/ and b/ prefixes that git writes before the old and the new name of a file.
func withoutSide(path string) string {
	if strings.HasPrefix(path, "a/") || strings.HasPrefix(path, "b/") {
		return path[2:]
	}
	return path
}

// unifiedPath reads the path of a --- or +++ line, or of a header line of git when sides is false: only the first kind has a/ and b/ prefixes. A tab-separated timestamp is dropped. Git puts a name with special characters in double quotes and writes those characters as codes, as in a C string.
func unifiedPath(value string, sides bool, line int) (string, error) {
	drop := func(path string) string {
		if sides {
			return withoutSide(path)
		}
		return path
	}
	if quoted, err := strconv.QuotedPrefix(value); err == nil && value[0] == '"' {
		if path, err := strconv.Unquote(quoted); err == nil && path != "" && !strings.ContainsRune(path, 0) {
			return filepath.Clean(drop(path)), nil
		}
	}
	value, _, _ = strings.Cut(value, "\t")
	value = strings.Trim(strings.TrimSpace(value), "\"")
	if value == "/dev/null" {
		return value, nil
	}
	return cleanPath(drop(value), line)
}

// headerPath returns the name in a "diff --git" line when both sides name the same file, still quoted when git quoted it, or empty. Git does not quote spaces, so the line is split in the middle.
func headerPath(names string) string {
	names = strings.TrimSpace(names)
	if quoted, err := strconv.QuotedPrefix(names); err == nil && names[0] == '"' {
		return quoted
	}
	middle := len(names) / 2
	if len(names)%2 == 0 || names[middle] != ' ' || withoutSide(names[:middle]) != withoutSide(names[middle+1:]) {
		return ""
	}
	return names[:middle]
}

// gitHeader is what git says about one file before its --- and +++ lines. Git leaves those lines out when no text changed, as for a rename without edits or an empty file.
type gitHeader struct {
	line       int
	path       string
	from, to   string
	added      bool
	deleted    bool
	executable bool
}

// unified holds the state of parseUnified: the finished changes, the header of git and the change being read, and its open hunk.
type unified struct {
	changes []Change
	header  *gitHeader
	current *Change
	hunk    *Hunk
}

// finish adds the change being read to the finished ones. A header without --- and +++ lines is a change by itself when it adds, deletes or renames a file.
func (parser *unified) finish() error {
	header, current := parser.header, parser.current
	parser.header, parser.current, parser.hunk = nil, nil, nil
	if current == nil {
		if header == nil || (!header.added && !header.deleted && (header.from == "" || header.to == "")) {
			return nil
		}
		if header.from != "" {
			parser.changes = append(parser.changes, Change{Kind: Update, Path: header.from, MoveTo: header.to})
			return nil
		}
		path, err := unifiedPath(header.path, true, header.line)
		if err != nil {
			return err
		}
		change := Change{Kind: Delete, Path: path}
		if header.added {
			change.Kind, change.Executable = Add, header.executable
		}
		parser.changes = append(parser.changes, change)
		return nil
	}
	if current.Kind == Add {
		for _, candidate := range current.Hunks {
			for _, line := range candidate.Lines {
				current.Content += line.Text + "\n"
			}
			if candidate.FinalNewline != nil && !*candidate.FinalNewline {
				current.Content = strings.TrimSuffix(current.Content, "\n")
			}
		}
		current.Hunks = nil
	}
	parser.changes = append(parser.changes, *current)
	return nil
}

// start begins the change that a --- and a +++ line name.
func (parser *unified) start(oldLine, newLine string, number int) error {
	if parser.current != nil {
		if err := parser.finish(); err != nil {
			return err
		}
	}
	header := parser.header
	if header == nil {
		header = &gitHeader{}
	}
	parser.header = nil
	oldPath, err := unifiedPath(oldLine[4:], true, number)
	if err != nil {
		return err
	}
	newPath, err := unifiedPath(newLine[4:], true, number+1)
	if err != nil {
		return err
	}
	if header.from != "" && header.to != "" {
		oldPath, newPath = header.from, header.to
	}
	switch {
	case oldPath == "/dev/null" && newPath == "/dev/null":
		return malformed(number, "both sides are /dev/null")
	case oldPath == "/dev/null":
		parser.current = &Change{Kind: Add, Path: newPath, Executable: header.executable}
	case newPath == "/dev/null":
		parser.current = &Change{Kind: Delete, Path: oldPath}
	default:
		parser.current = &Change{Kind: Update, Path: oldPath}
		if newPath != oldPath {
			parser.current.MoveTo = newPath
		}
	}
	return nil
}

// extended reads one of git's header lines. A change that a patch of text cannot make is refused, because leaving it out would report success for a part of the diff.
func (parser *unified) extended(raw string, number int) error {
	header := parser.header
	name, value := "", ""
	for _, candidate := range []string{"rename from", "rename to", "copy from", "new file mode", "deleted file mode", "old mode"} {
		if rest, found := strings.CutPrefix(raw, candidate+" "); found {
			name, value = candidate, strings.TrimSpace(rest)
		}
	}
	// Git writes 120000 for a symbolic link and 160000 for a submodule.
	special := value == "120000" || value == "160000"
	var err error
	switch {
	case name == "rename from":
		header.from, err = unifiedPath(value, false, number)
	case name == "rename to":
		header.to, err = unifiedPath(value, false, number)
	case name == "copy from":
		return malformed(number, "the diff copies %s, which apply_patch cannot do; copy the file with cp and send only its changes", value)
	case name == "old mode":
		return malformed(number, "the diff changes the permissions of a file, which apply_patch cannot do; use chmod and leave the \"old mode\" and \"new mode\" lines out")
	case name == "new file mode" && special, name == "deleted file mode" && value == "160000":
		return malformed(number, "the diff adds or removes a symbolic link or a submodule, which apply_patch cannot do; leave this file out")
	case name == "new file mode":
		header.added, header.executable = true, value == "100755"
	case name == "deleted file mode":
		header.deleted = true
	}
	return err
}

// line reads one line that is not a --- and +++ pair.
func (parser *unified) line(raw string, number int) error {
	if names, found := strings.CutPrefix(raw, "diff --git "); found {
		if err := parser.finish(); err != nil {
			return err
		}
		parser.header = &gitHeader{line: number, path: headerPath(names)}
		return nil
	}
	if strings.HasPrefix(raw, "Binary files ") || strings.HasPrefix(raw, "GIT binary patch") {
		return malformed(number, "the diff changes a binary file; apply_patch edits text only, so leave this file out")
	}
	if strings.HasPrefix(raw, "@@") {
		if parser.current == nil {
			return malformed(number, "a hunk before the --- and +++ lines that name its file")
		}
		parser.current.Hunks = append(parser.current.Hunks, Hunk{Number: len(parser.current.Hunks) + 1})
		parser.hunk = &parser.current.Hunks[len(parser.current.Hunks)-1]
		return nil
	}
	hunk := parser.hunk
	if strings.HasPrefix(raw, "\\") {
		if hunk == nil || len(hunk.Lines) == 0 {
			return malformed(number, "a \\ No newline marker outside a hunk")
		}
		// The marker belongs to the line before it: after an added or context line the new file has no final newline; after a removed line only the old file lacked it.
		final := hunk.Lines[len(hunk.Lines)-1].Kind == '-'
		hunk.FinalNewline = &final
		return nil
	}
	if hunk != nil && (raw == "" || raw[0] == ' ' || raw[0] == '-' || raw[0] == '+') {
		line, err := hunkLine(raw, number)
		if err != nil {
			return err
		}
		hunk.Lines = append(hunk.Lines, line)
		return nil
	}
	parser.hunk = nil
	if parser.header != nil {
		return parser.extended(raw, number)
	}
	return nil
}

// parseUnified reads a unified diff. Hunk header numbers are ignored, because hunks are placed by their content and models often miscount them.
func parseUnified(lines []string, offset int) ([]Change, error) {
	parser := unified{}
	for index := 0; index < len(lines); index++ {
		raw, number := lines[index], offset+index+1
		var err error
		// A removed line whose text starts with "-- " looks like a file header, so a header is only taken when the +++ line follows.
		if strings.HasPrefix(raw, "--- ") && index+1 < len(lines) && strings.HasPrefix(lines[index+1], "+++ ") {
			err = parser.start(raw, lines[index+1], number)
			index++
		} else {
			err = parser.line(raw, number)
		}
		if err != nil {
			return nil, err
		}
	}
	if err := parser.finish(); err != nil {
		return nil, err
	}
	changes := parser.changes
	if len(changes) == 0 {
		return nil, &MalformedError{Message: "the diff names no file; it needs --- a/PATH and +++ b/PATH lines"}
	}
	for _, change := range changes {
		if change.Kind == Update && len(change.Hunks) == 0 && change.MoveTo == "" {
			return nil, &MalformedError{Message: fmt.Sprintf("the diff for %s has no hunks", change.Path)}
		}
		if change.Kind == Delete {
			continue
		}
		for _, candidate := range change.Hunks {
			if len(candidate.Lines) == 0 {
				return nil, &MalformedError{Message: fmt.Sprintf("%s hunk %d has no lines", change.Path, candidate.Number)}
			}
		}
	}
	return changes, nil
}
