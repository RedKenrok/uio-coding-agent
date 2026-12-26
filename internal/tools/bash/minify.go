package bash

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// minifyFloor is the smallest output worth rewriting. Below it the label's minification note costs about as many tokens as any transform saves.
const minifyFloor = 1024

// Minify modes mirror tools.minify_output.
const (
	MinifyAuto     = "auto"
	MinifyLossless = "lossless"
	MinifyOff      = "off"
)

// Minify rewrites a command's captured output for the model's excerpt in auto mode, before the cut to the model limit. Output the model might act on byte for byte, such as a file it is about to patch, stays unchanged; so does output no transform recognizes. The second result is nil whenever the text is returned unchanged.
func Minify(command, text string, fits func(string) bool) (string, *core.Minification) {
	minified, minification, _ := MinifyMode(command, text, MinifyAuto, fits)
	return minified, minification
}

// MinifyMode rewrites a command's captured output according to mode: "off" leaves text unchanged, "lossless" runs only information-preserving Transforms, and "auto" also runs FitTransforms while fits reports the excerpt is still over the model limit. lossy reports that one of those left information out.
func MinifyMode(command, text, mode string, fits func(string) bool) (excerpt string, minification *core.Minification, lossy bool) {
	if mode == "" || mode == MinifyOff || len(text) < minifyFloor || exactBytes(command) {
		return text, nil, false
	}
	minified := text
	var applied []core.AppliedTransform
	for _, transform := range Transforms {
		if next := transform.Apply(minified); next != minified {
			minified = next
			applied = append(applied, core.AppliedTransform{Name: transform.Name, Version: transform.Version})
		}
	}
	if mode != MinifyLossless {
		for _, fitTransform := range FitTransforms {
			if fits(minified) {
				break
			}
			if next := fitTransform.Apply(minified, fits); next != minified {
				minified = next
				applied = append(applied, core.AppliedTransform{Name: fitTransform.Name, Version: fitTransform.Version})
				lossy = true
			}
		}
	}
	if applied == nil {
		return text, nil, false
	}
	return minified, &core.Minification{Transforms: applied, Bytes: len(text), MinifiedBytes: len(minified)}, lossy
}

// viewers print file contents or differences between them. The model often reads a file this way right before editing it with patch or sed, which must match the exact bytes, so their output is never rewritten even when the model did not ask for verbatim output.
var viewers = map[string]bool{
	"cat": true, "tac": true, "head": true, "tail": true, "sed": true, "awk": true, "gawk": true,
	"nl": true, "less": true, "more": true, "bat": true, "batcat": true, "cut": true,
	"grep": true, "egrep": true, "fgrep": true, "rg": true,
	"diff": true, "cmp": true, "od": true, "xxd": true, "hexdump": true,
}

// opaque words hand the rest of the command to another program or start shell syntax the reader below does not follow. What such a command prints cannot be told from its words, so its output stays unchanged.
var opaque = map[string]bool{
	"time": true, "nice": true, "nohup": true, "env": true, "command": true, "builtin": true,
	"exec": true, "sudo": true, "doas": true, "xargs": true, "timeout": true, "watch": true,
	"stdbuf": true, "unbuffer": true, "script": true, "eval": true, "source": true, ".": true,
	"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "fish": true,
	"if": true, "then": true, "else": true, "elif": true, "fi": true, "for": true, "while": true,
	"until": true, "do": true, "done": true, "case": true, "esac": true, "select": true,
	"function": true, "!": true, "[[": true,
}

// gitViewers are the git subcommands that print file contents or patches.
var gitViewers = map[string]bool{
	"diff": true, "show": true, "blame": true, "annotate": true, "format-patch": true,
	"cat-file": true, "grep": true, "difftool": true, "range-diff": true,
}

// assignment matches a leading VARIABLE=value word, which sets an environment variable for the command and is not its name.
var assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// redirection matches a leading redirection operator, with an optional file descriptor number, which is not the command's name either.
var redirection = regexp.MustCompile(`^[0-9]*(>>|>\||>&|&>>|&>|>|<&|<)`)

// exactBytes reports whether a command's output might be bytes the model acts on exactly. It reads the command conservatively instead of parsing Bash: the command is split into pipelines, and the output of a pipeline is what its last stage prints, so every last stage is checked against the viewers. A command the reader cannot follow with confidence counts as exact.
func exactBytes(command string) bool {
	pipelines, ok := split(command)
	if !ok {
		return true
	}
	for _, words := range pipelines {
		words = program(words)
		if len(words) == 0 {
			continue
		}
		name := filepath.Base(words[0])
		if viewers[name] || opaque[name] || (name == "git" && gitPrintsFiles(words[1:])) {
			return true
		}
	}
	return false
}

// program drops the variable assignments and redirections before a command's name.
func program(words []string) []string {
	for len(words) > 0 {
		word := words[0]
		if assignment.MatchString(word) {
			words = words[1:]
			continue
		}
		if operator := redirection.FindString(word); operator != "" {
			// An operator without its target, such as "> out", takes the next word along.
			if operator == word && len(words) > 1 {
				words = words[1:]
			}
			words = words[1:]
			continue
		}
		break
	}
	return words
}

// gitPrintsFiles reports whether git arguments select a subcommand that prints file contents or patches. Global options before the subcommand are skipped, including the ones that take a separate value.
func gitPrintsFiles(arguments []string) bool {
	for index := 0; index < len(arguments); index++ {
		argument := arguments[index]
		switch {
		case argument == "-C" || argument == "-c" || argument == "--git-dir" || argument == "--work-tree" || argument == "--namespace":
			index++
		case strings.HasPrefix(argument, "-"):
		default:
			rest := arguments[index+1:]
			switch argument {
			case "log", "whatchanged", "reflog":
				for _, option := range rest {
					if option == "-p" || option == "-u" || option == "--patch" || strings.HasPrefix(option, "-L") {
						return true
					}
				}
				return false
			case "stash":
				for _, option := range rest {
					if option == "show" {
						return true
					}
				}
				return false
			}
			return gitViewers[argument]
		}
	}
	return false
}

// split cuts a command into the words of the last stage of each pipeline. Quotes and backslashes are followed so separators inside them do not count, and their quoting is removed from the words. It reports false for syntax it does not follow: unbalanced quotes, command substitution, subshells and groups, here-documents and here-strings.
func split(command string) ([][]string, bool) {
	splitter := splitter{runes: []rune(command)}
	for ; splitter.index < len(splitter.runes); splitter.index++ {
		if !splitter.step() {
			return nil, false
		}
	}
	splitter.endPipeline()
	return splitter.pipelines, true
}

// splitter holds the state of split while it walks a command one character at a time.
type splitter struct {
	runes     []rune
	index     int
	pipelines [][]string
	stage     []string
	word      strings.Builder
	inWord    bool
}

// next returns the character after the current one, or 0 at the end of the command.
func (splitter *splitter) next() rune {
	if splitter.index+1 < len(splitter.runes) {
		return splitter.runes[splitter.index+1]
	}
	return 0
}

// add appends text to the current word.
func (splitter *splitter) add(text string) {
	splitter.word.WriteString(text)
	splitter.inWord = true
}

// endWord closes the current word, if there is one, into the current stage.
func (splitter *splitter) endWord() {
	if splitter.inWord {
		splitter.stage = append(splitter.stage, splitter.word.String())
		splitter.word.Reset()
		splitter.inWord = false
	}
}

// endPipeline closes the current stage as the last stage of a pipeline.
func (splitter *splitter) endPipeline() {
	splitter.endWord()
	if len(splitter.stage) > 0 {
		splitter.pipelines = append(splitter.pipelines, splitter.stage)
	}
	splitter.stage = nil
}

// step handles the character at the current index, and any characters it consumes with it. It reports false for syntax split does not follow.
func (splitter *splitter) step() bool {
	character, next := splitter.runes[splitter.index], splitter.next()
	switch {
	case character == '\'':
		return splitter.singleQuoted()
	case character == '"':
		return splitter.doubleQuoted()
	case character == '\\':
		splitter.escaped(next)
	case character == '`' || character == '(' || character == ')' || (character == '$' && next == '('):
		return false
	case (character == '{' || character == '}') && !splitter.inWord:
		return false
	case character == '<' && next == '<':
		return false
	case character == '#' && !splitter.inWord:
		// A comment runs to the end of the line.
		for splitter.index+1 < len(splitter.runes) && splitter.runes[splitter.index+1] != '\n' {
			splitter.index++
		}
	case character == ' ' || character == '\t':
		splitter.endWord()
	case character == '\n' || character == ';':
		splitter.endPipeline()
	case character == '|':
		splitter.pipe(next)
	case character == '&':
		splitter.ampersand(next)
	default:
		splitter.add(string(character))
	}
	return true
}

// singleQuoted adds the text up to the closing single quote, which ends nothing and expands nothing. It reports false when the quote is never closed.
func (splitter *splitter) singleQuoted() bool {
	end := splitter.index + 1
	for end < len(splitter.runes) && splitter.runes[end] != '\'' {
		end++
	}
	if end == len(splitter.runes) {
		return false
	}
	splitter.add(string(splitter.runes[splitter.index+1 : end]))
	splitter.index = end
	return true
}

// doubleQuoted adds the text up to the closing double quote, removing the backslashes that escape a character. It reports false for an unclosed quote and for command substitution inside the quotes.
func (splitter *splitter) doubleQuoted() bool {
	runes := splitter.runes
	splitter.index++
	for ; splitter.index < len(runes) && runes[splitter.index] != '"'; splitter.index++ {
		switch {
		case runes[splitter.index] == '`' || (runes[splitter.index] == '$' && splitter.index+1 < len(runes) && runes[splitter.index+1] == '('):
			return false
		case runes[splitter.index] == '\\' && splitter.index+1 < len(runes):
			splitter.index++
		}
		splitter.word.WriteRune(runes[splitter.index])
	}
	if splitter.index == len(runes) {
		return false
	}
	splitter.inWord = true
	return true
}

// escaped adds the character after a backslash literally. A backslash before a newline joins two lines and adds nothing.
func (splitter *splitter) escaped(next rune) {
	if next == '\n' {
		splitter.index++
		return
	}
	if next != 0 {
		splitter.word.WriteRune(next)
		splitter.index++
	}
	splitter.inWord = true
}

// pipe handles a vertical bar: || separates two pipelines, while | and |& start a new stage of the same one.
func (splitter *splitter) pipe(next rune) {
	if next == '|' {
		splitter.index++
		splitter.endPipeline()
		return
	}
	if next == '&' {
		splitter.index++
	}
	// Only the last stage's output leaves the pipeline, so earlier stages are dropped.
	splitter.endWord()
	splitter.stage = nil
}

// ampersand handles an ampersand: a separator after a command, or part of a redirection such as 2>&1.
func (splitter *splitter) ampersand(next rune) {
	previous := rune(0)
	if splitter.index > 0 {
		previous = splitter.runes[splitter.index-1]
	}
	// An ampersand next to an angle bracket belongs to a redirection such as 2>&1, not to a command separator.
	if previous == '>' || previous == '<' || next == '>' {
		splitter.add("&")
		return
	}
	if next == '&' {
		splitter.index++
	}
	splitter.endPipeline()
}

// Transform is one deterministic rewrite of command output for the model's excerpt. A stored excerpt is never recomputed, so Version only has to change when Apply would produce different text for the same input; it lets a stored result say which rules produced it.
type Transform struct {
	Name    string
	Version int
	Apply   func(string) string
}

// Transforms lists the lossless rewrites in the order they are applied. Each one is kept only for a measured token saving on the output corpus (tools/tokencount).
var Transforms = []Transform{
	JSONTransform(jsonWidth),
	{Name: "markup", Version: 1, Apply: compactMarkup},
	{Name: "whitespace", Version: 1, Apply: collapseBlankLines},
}

// jsonWidth is the size above which a JSON array puts each element on its own line. Smaller lists, such as an issue's labels, read as well on one line and cost no extra tokens.
const jsonWidth = 1024

// FitTransform is a rewrite that loses information, applied only to an excerpt over the model limit. Apply receives the check against that limit so it can stop shortening once the text fits.
type FitTransform struct {
	Name    string
	Version int
	Apply   func(text string, fits func(string) bool) string
}

// FitTransforms lists the lossy rewrites in the order they are tried. Each applies to one kind of output and leaves the other unchanged. They are judged by how much of an output reaches the model under the limit rather than by tokens alone: tools/tokencount measures them at the default limit.
var FitTransforms = []FitTransform{
	{Name: "strings", Version: 3, Apply: fitStrings},
	{Name: "urls", Version: 2, Apply: fitURLs},
	{Name: "repeats", Version: 1, Apply: fitRepeats},
}

// stringSteps are the lengths long JSON strings are cut to, longest first, so a string loses only as much as the limit requires. The shortest still shows what a value is about.
var stringSteps = []int{1024, 256, 64}

// fitStrings shortens long string values of JSON output, step by step, until it fits. In JSON lines from `go test -json`, the lines of failing tests are what the reader needs, so the other lines are shortened first and the failing ones only when that is not enough.
func fitStrings(text string, fits func(string) bool) string {
	if failing := failingLines(text); len(failing) > 0 {
		shortened := shortenSteps(text, fits, func(line int) bool { return !failing[line] })
		if fits(shortened) {
			return shortened
		}
	}
	return shortenSteps(text, fits, func(int) bool { return true })
}

// shortenSteps cuts long strings in the lines that pick selects, one step of stringSteps at a time, and stops at the first step that fits. A single JSON value counts as line 0.
func shortenSteps(text string, fits func(string) bool, pick func(line int) bool) string {
	shortened := text
	for _, keep := range stringSteps {
		next, ok := rewriteJSON(text, func(line int, compact string) string {
			if !pick(line) {
				return compact
			}
			return shortenStrings(compact, keep)
		})
		if !ok {
			return text
		}
		if shortened = next; fits(shortened) {
			break
		}
	}
	return shortened
}

// testEvent holds the fields of a `go test -json` line that tell which test it belongs to and whether that test failed.
type testEvent struct {
	Action  string
	Package string
	Test    string
}

// failingLines returns the indexes of JSON lines that belong to a failed test or package of `go test -json` output, counted as rewriteJSON counts them. It returns nil for any other output.
func failingLines(text string) map[int]bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || trimmed[0] != '{' || json.Valid([]byte(trimmed)) {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	events := make([]testEvent, len(lines))
	failed := map[testEvent]bool{}
	for index, line := range lines {
		// A line that is not a test event keeps the zero value and so never matches a failure.
		if json.Unmarshal([]byte(line), &events[index]) != nil {
			continue
		}
		if events[index].Action == "fail" {
			failed[testEvent{Package: events[index].Package, Test: events[index].Test}] = true
		}
	}
	if len(failed) == 0 {
		return nil
	}
	failing := map[int]bool{}
	for index, event := range events {
		if event.Action != "" && failed[testEvent{Package: event.Package, Test: event.Test}] {
			failing[index] = true
		}
	}
	return failing
}

// fitURLs drops URL members from JSON output. It runs after fitStrings, because a short start of a description usually tells the model more than an API link does.
func fitURLs(text string, _ func(string) bool) string {
	withoutURLs, _ := rewriteJSON(text, func(_ int, compact string) string { return dropURLs(compact) })
	return withoutURLs
}

// rewriteJSON applies a rewrite of compact JSON to output in either form the json transform produces, one value laid out by layoutJSON or JSON lines, and lays a single value out again. The rewrite receives the index of the line among the trimmed output, which is 0 for a single value. It reports false, with the text unchanged, for output that is not JSON.
func rewriteJSON(text string, rewrite func(line int, compact string) string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return text, false
	}
	suffix := ""
	if strings.HasSuffix(text, "\n") {
		suffix = "\n"
	}
	var buffer bytes.Buffer
	if json.Compact(&buffer, []byte(trimmed)) == nil {
		return layoutJSON(rewrite(0, buffer.String()), jsonWidth) + suffix, true
	}
	lines := strings.Split(trimmed, "\n")
	for index, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		buffer.Reset()
		if json.Compact(&buffer, []byte(line)) != nil {
			return text, false
		}
		lines[index] = rewrite(index, buffer.String())
	}
	return strings.Join(lines, "\n") + suffix, true
}

// fitRepeats folds runs of similar lines in text output. JSON is left alone: records that differ only in numbers would fold into a marker that breaks the JSON and hides records.
func fitRepeats(text string, _ func(string) bool) string {
	if isJSON(text) {
		return text
	}
	return foldRepeats(text)
}

// isJSON reports whether the output is one JSON value or JSON lines, the forms the json transform rewrites.
func isJSON(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return false
	}
	if json.Valid([]byte(trimmed)) {
		return true
	}
	for _, line := range strings.Split(trimmed, "\n") {
		if strings.TrimSpace(line) != "" && !json.Valid([]byte(line)) {
			return false
		}
	}
	return true
}

// JSONTransform returns the JSON rewrite with the given layout width; tools/tokencount measures other widths with it. Width 0 leaves compact JSON on one line.
func JSONTransform(width int) Transform {
	return Transform{Name: "json", Version: 2, Apply: func(text string) string { return compactJSON(text, width) }}
}

// compactJSON removes insignificant whitespace when the whole output is one JSON value or every non-empty line is one (NDJSON). json.Compact keeps keys, their order, numbers and string contents byte for byte, so the model reads the same data in fewer tokens. A single value is then laid out by layoutJSON; NDJSON already has one record per line and keeps it. Output that only partly parses is left unchanged, because a log line between JSON values may be the part that matters.
func compactJSON(text string, width int) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return text
	}
	suffix := ""
	if strings.HasSuffix(text, "\n") {
		suffix = "\n"
	}
	var buffer bytes.Buffer
	if json.Compact(&buffer, []byte(trimmed)) == nil {
		if width > 0 {
			return layoutJSON(buffer.String(), width) + suffix
		}
		return buffer.String() + suffix
	}
	lines := strings.Split(trimmed, "\n")
	for index, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		buffer.Reset()
		if json.Compact(&buffer, []byte(line)) != nil {
			return text
		}
		lines[index] = buffer.String()
	}
	return strings.Join(lines, "\n") + suffix
}
