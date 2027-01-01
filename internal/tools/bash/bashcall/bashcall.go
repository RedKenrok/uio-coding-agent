// Package bashcall reads the arguments of a Bash tool call: the command list in the shapes models send it, heredocs a model split over several entries, a script for the tool bash_session, and a patch sent to apply_patch as if it were a tool. It depends on nothing but the call itself, so storage, reports and displays can read a call the way the tool runs it.
package bashcall

import (
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// List is the commands field of a Bash call. The schema asks for an array of strings, but models also send one command as a plain string, or the array encoded inside a string. Both are read as the command list they mean: refusing them costs a step, and small models tend to repeat the same shape instead of correcting it.
type List []string

// UnmarshalJSON reads an array of strings, a string that encodes one, or a plain string as a single command. A shell command is never valid JSON for an array of strings, so the encoded form cannot be mistaken for a real command. A string that starts like an encoded array but does not decode is refused: it is broken JSON, often with the other arguments pulled inside it, and running it as a shell command would do something the model never meant.
func (list *List) UnmarshalJSON(data []byte) error {
	var text string
	if json.Unmarshal(data, &text) == nil {
		var encoded []string
		switch {
		case json.Unmarshal([]byte(text), &encoded) == nil:
			*list = encoded
		case strings.HasPrefix(text, `["`):
			return &json.UnmarshalTypeError{Value: "string", Type: reflect.TypeOf(encoded), Field: "commands"}
		default:
			*list = List{text}
		}
		*list = joinHeredocs(*list)
		return nil
	}
	var commands []string
	if err := json.Unmarshal(data, &commands); err != nil {
		var typeError *json.UnmarshalTypeError
		if errors.As(err, &typeError) {
			// The decoder of the enclosing object does not add the field name to an error from a custom decoder, so the field is named here; the tool's refusal uses it to repeat the expected shape.
			return &json.UnmarshalTypeError{Value: typeError.Value, Type: typeError.Type, Offset: typeError.Offset, Field: "commands"}
		}
		return err
	}
	*list = joinHeredocs(commands)
	return nil
}

// heredocWord matches the word that names a heredoc's closing line, without its quotes.
var heredocWord = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*`)

// openedHeredocs returns the heredocs that one line of shell opens: << with an optional - and a word that may be quoted. It reads the line as the shell does, so << inside quotes, after a comment sign, inside (( )) arithmetic, where it shifts bits, and in a <<< here-string opens nothing. quote carries an open quote from one line to the next, because a quoted string can span lines.
func openedHeredocs(line string, quote *byte) []heredoc {
	var opened []heredoc
	arithmetic := 0
	for index := 0; index < len(line); index++ {
		character := line[index]
		switch *quote {
		case '\'':
			if character == '\'' {
				*quote = 0
			}
			continue
		case '"':
			switch character {
			case '\\':
				index++
			case '"':
				*quote = 0
			}
			continue
		}
		rest := line[index:]
		switch {
		case character == '\\':
			index++
		case character == '\'' || character == '"':
			*quote = character
		case character == '#' && (index == 0 || strings.ContainsRune(" \t;&|(", rune(line[index-1]))):
			return opened
		case strings.HasPrefix(rest, "(("):
			arithmetic++
			index++
		case strings.HasPrefix(rest, "))") && arithmetic > 0:
			arithmetic--
			index++
		case strings.HasPrefix(rest, "<<<"):
			index += 2
		case strings.HasPrefix(rest, "<<") && arithmetic == 0:
			document, length := readHeredoc(rest)
			if length == 0 {
				index++
				continue
			}
			opened = append(opened, document)
			index += length - 1
		}
	}
	return opened
}

// heredoc is a heredoc that has started but not ended yet: the word on its closing line, and whether leading tabs before that word are allowed, as with <<-.
type heredoc struct {
	word string
	tabs bool
}

// readHeredoc reads the operator << at the start of text and the word after it. It returns the heredoc that they open and the number of bytes they take, which is zero when no word follows.
func readHeredoc(text string) (heredoc, int) {
	position := len("<<")
	tabs := position < len(text) && text[position] == '-'
	if tabs {
		position++
	}
	for position < len(text) && (text[position] == ' ' || text[position] == '\t') {
		position++
	}
	var delimiter byte
	if position < len(text) && (text[position] == '\'' || text[position] == '"' || text[position] == '\\') {
		delimiter = text[position]
		position++
	}
	word := heredocWord.FindString(text[position:])
	if word == "" {
		return heredoc{}, 0
	}
	position += len(word)
	if delimiter == '\'' || delimiter == '"' {
		if position >= len(text) || text[position] != delimiter {
			return heredoc{}, 0
		}
		position++
	}
	return heredoc{word: word, tabs: tabs}, position
}

// scanHeredocs reads text line by line and returns the heredocs still open at its end, starting from those already open before it. A line inside a heredoc can only close it; only lines outside one can open new ones.
func scanHeredocs(open []heredoc, text string) []heredoc {
	var quote byte
	for _, line := range strings.Split(text, "\n") {
		if len(open) > 0 {
			closing := line
			if open[0].tabs {
				closing = strings.TrimLeft(line, "\t")
			}
			if closing == open[0].word {
				open = open[1:]
			}
			continue
		}
		open = append(open, openedHeredocs(line, &quote)...)
	}
	return open
}

// joinHeredocs rejoins a heredoc that a model split over several commands, one line per entry, as in ["apply_patch <<'EOF'", "*** Begin Patch", ..., "EOF"]. Each entry runs as its own command, so the split form would run the opening line with an empty body and every body line as a command. Entries are joined with newlines from the one that opens a heredoc up to the one that closes it. When no later entry closes it, the list stays as it is, because a heredoc left open inside one entry is that command's own mistake.
func joinHeredocs(commands []string) []string {
	var joined []string
	for index := 0; index < len(commands); index++ {
		open := scanHeredocs(nil, commands[index])
		end := -1
		for later := index + 1; len(open) > 0 && later < len(commands); later++ {
			if open = scanHeredocs(open, commands[later]); len(open) == 0 {
				end = later
			}
		}
		if end < 0 {
			joined = append(joined, commands[index])
			continue
		}
		joined = append(joined, strings.Join(commands[index:end+1], "\n"))
		index = end
	}
	return joined
}

// IsPatchTool reports whether a tool name is one of the names apply_patch is installed under. No such tool is declared, but models trained with a separate apply_patch tool call it by that name anyway. Such a call is run through Bash instead of refused, because a refusal costs a step and small models often repeat the same call.
func IsPatchTool(name string) bool {
	return name == "apply_patch" || name == "applypatch"
}

// SessionTool is the name of the tool whose scripts share their state. The command that runs them has the same name.
const SessionTool = "bash_session"

// IsSessionTool reports whether a tool name is that of the tool whose scripts share their state.
func IsSessionTool(name string) bool { return name == SessionTool }

// RunsInBash reports whether the calls to a tool of this name run as Bash commands, so a display can show the commands alone.
func RunsInBash(name string) bool { return name == "bash" || IsPatchTool(name) || IsSessionTool(name) }

// optionFields are the fields of a Bash call that say how its commands run. A model that calls apply_patch as a tool often copies them from the Bash schema, so they may stand next to the patch.
var optionFields = []string{"timeout_seconds", "verbatim"}

// Patch returns the patch of a call that names apply_patch as a tool. The arguments may be the patch as a JSON string, or an object with one string field under any name, such as {"patch": "..."} or {"command": "..."}, with or without the options of a Bash call next to it. Any other field makes the meaning unclear, so such a call holds no patch. An object with a commands field is not a patch either: it is a Bash call sent under the wrong name, and Commands reads it as one.
func Patch(call core.Call) (string, bool) {
	if !IsPatchTool(call.Name) {
		return "", false
	}
	var text string
	if json.Unmarshal(call.Arguments, &text) == nil {
		return text, strings.TrimSpace(text) != ""
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(call.Arguments, &fields) != nil || fields["commands"] != nil {
		return "", false
	}
	for _, name := range optionFields {
		delete(fields, name)
	}
	if len(fields) != 1 {
		return "", false
	}
	for _, value := range fields {
		if json.Unmarshal(value, &text) == nil && strings.TrimSpace(text) != "" {
			return text, true
		}
	}
	return "", false
}

// PatchCommand is the Bash command that gives patch to apply_patch on stdin. A heredoc keeps the patch byte for byte, without the size limit of a single argument, and its quoted delimiter stops the shell from expanding anything inside. The delimiter is lengthened until no line of the patch equals it, so the patch cannot end the heredoc early.
func PatchCommand(patch string) string { return withInput("apply_patch", "PATCH", patch) }

// withInput is the Bash command that gives text to a program on stdin, through a heredoc that ends at delimiter or a longer form of it.
func withInput(program, delimiter, text string) string {
	for slices.Contains(strings.Split(text, "\n"), delimiter) {
		delimiter += "_END"
	}
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return program + " <<'" + delimiter + "'\n" + text + delimiter
}

// startsSession matches a script whose first line calls the bash_session command itself, also after another command on that line. Quotes before the name are not followed, because the name can then be part of a text.
var startsSession = regexp.MustCompile("^\\s*(?:[^\\n'\"]*(?:&&|;)[ \\t]*)?" + SessionTool + "(?:\\s|$)")

// sessionOption matches a script that starts with an option of the bash_session command that runs no script, with or without the name of the command. It ends after the separator, so the rest is a script of its own.
var sessionOption = regexp.MustCompile("^\\s*(?:" + SessionTool + "[ \\t]+)?(--reset|--list|--help|-h)[ \\t]*(?:&&|;|\\n|$)")

// bareOption matches a script that starts with an option of the bash_session command without its name. No program has such a name, so the script cannot mean anything else.
var bareOption = regexp.MustCompile(`^\s*(?:--reset|--list|--help|-h|-c)(?:\s|$)`)

// SessionCommand is the Bash command that runs a script of the tool bash_session, given the same way as a patch. A script that already calls the command stays as it is, because a script inside a script would find the session taken. A model can also send an option of the command as the script, such as --reset. What follows the option goes to the session by itself, because its variables would be lost outside it.
func SessionCommand(script string) string {
	if match := sessionOption.FindStringSubmatchIndex(script); match != nil {
		command, rest := SessionTool+" "+script[match[2]:match[3]], script[match[1]:]
		if strings.TrimSpace(rest) == "" {
			return command
		}
		return command + " && " + SessionCommand(rest)
	}
	if bareOption.MatchString(script) {
		return SessionTool + " " + strings.TrimSpace(script)
	}
	if startsSession.MatchString(script) {
		return script
	}
	return withInput(SessionTool, "SCRIPT", script)
}

// sessionScripts returns the scripts of a call to the tool bash_session as the value of the commands field, with the name of the field that held them. The schema has the field script, but models also send the script as a JSON string, as the one string field of an object under another name, or as a commands list of the Bash schema. That list becomes one script per entry, because the model chose the session by name. The value is nil when the arguments name no script.
func sessionScripts(arguments json.RawMessage, fields map[string]json.RawMessage) (scripts any, field string) {
	var text string
	if json.Unmarshal(arguments, &text) == nil {
		return []string{text}, ""
	}
	if value, sent := fields["script"]; sent {
		if json.Unmarshal(value, &text) == nil {
			return []string{text}, "script"
		}
		return value, "script"
	}
	if fields["commands"] != nil {
		return fields["commands"], "commands"
	}
	var others []string
	for name := range fields {
		if !slices.Contains(optionFields, name) {
			others = append(others, name)
		}
	}
	if len(others) == 1 && json.Unmarshal(fields[others[0]], &text) == nil {
		return []string{text}, others[0]
	}
	return nil, ""
}

// Arguments returns the arguments of a call in the shape of the Bash schema. A call to apply_patch as a tool is rewritten: its patch becomes the one command that applies it, and its options stay. A call to bash_session is rewritten too: its scripts become the commands, as the model wrote them, and SessionCommand gives the command that runs one. A model server that does not know the declaration of such a tool sends the options as text, such as "30" or "false". They are read as the values they hold. Text that holds no JSON value stays as it is, so the strict decoding still refuses it.
func Arguments(call core.Call) json.RawMessage {
	isSession := IsSessionTool(call.Name)
	if !IsPatchTool(call.Name) && !isSession {
		return call.Arguments
	}
	fields := map[string]json.RawMessage{}
	decodeError := json.Unmarshal(call.Arguments, &fields)
	patch, isPatch := Patch(call)
	var scripts any
	scriptField := ""
	if isSession {
		scripts, scriptField = sessionScripts(call.Arguments, fields)
	}
	if decodeError != nil && !isPatch && scripts == nil {
		return call.Arguments
	}
	rewritten := map[string]any{}
	for name, value := range fields {
		if !isPatch && name != scriptField || slices.Contains(optionFields, name) {
			rewritten[name] = value
		}
	}
	for _, name := range optionFields {
		var text string
		if value, sent := fields[name]; !sent || json.Unmarshal(value, &text) != nil {
			continue
		}
		if value := strings.ToLower(strings.TrimSpace(text)); json.Valid([]byte(value)) {
			rewritten[name] = json.RawMessage(value)
		}
	}
	if isPatch {
		rewritten["commands"] = []string{PatchCommand(patch)}
	}
	if scripts != nil {
		rewritten["commands"] = scripts
	}
	encoded, err := json.Marshal(rewritten)
	if err != nil {
		return call.Arguments
	}
	return encoded
}

// Commands returns the command list a Bash call asks for, read leniently, or nil when its arguments carry none. A call to apply_patch as a tool yields the one command that runs its patch, and a call to bash_session its scripts. Displays, search and recovery use it; execution reads the call strictly and also refuses unknown fields and empty commands.
func Commands(call core.Call) []string {
	var arguments struct {
		Commands List `json:"commands"`
	}
	_ = json.Unmarshal(Arguments(call), &arguments)
	return arguments.Commands
}
