// Package bashcall reads the arguments of a Bash tool call: the command list in the shapes models send it, heredocs a model split over several entries, and a patch sent to apply_patch as if it were a tool. It depends on nothing but the call itself, so storage, reports and displays can read a call the way the tool runs it.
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
			position := index + 2
			tabs := position < len(line) && line[position] == '-'
			if tabs {
				position++
			}
			for position < len(line) && (line[position] == ' ' || line[position] == '\t') {
				position++
			}
			var delimiter byte
			if position < len(line) && (line[position] == '\'' || line[position] == '"' || line[position] == '\\') {
				delimiter = line[position]
				position++
			}
			word := heredocWord.FindString(line[position:])
			if word == "" {
				index++
				continue
			}
			position += len(word)
			if delimiter == '\'' || delimiter == '"' {
				if position >= len(line) || line[position] != delimiter {
					index++
					continue
				}
				position++
			}
			opened = append(opened, heredoc{word: word, tabs: tabs})
			index = position - 1
		}
	}
	return opened
}

// heredoc is a heredoc that has started but not ended yet: the word on its closing line, and whether leading tabs before that word are allowed, as with <<-.
type heredoc struct {
	word string
	tabs bool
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

// IsPatchTool reports whether a tool name is one of the names apply_patch is installed under. The only declared tool is bash, but models trained with a separate apply_patch tool call it by that name anyway. Such a call is run through Bash instead of refused, because a refusal costs a step and small models often repeat the same call.
func IsPatchTool(name string) bool {
	return name == "apply_patch" || name == "applypatch"
}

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
func PatchCommand(patch string) string {
	delimiter := "PATCH"
	for slices.Contains(strings.Split(patch, "\n"), delimiter) {
		delimiter += "_END"
	}
	if !strings.HasSuffix(patch, "\n") {
		patch += "\n"
	}
	return "apply_patch <<'" + delimiter + "'\n" + patch + delimiter
}

// Arguments returns the arguments of a call in the shape of the Bash schema. Only a call to apply_patch as a tool is rewritten: its patch becomes the one command that applies it, and its options stay. Such a tool is not declared, so a model server that reads values by their declared type sends the options as text, such as "30" or "false". They are read as the values they hold. Text that holds no JSON value stays as it is, so the strict decoding still refuses it.
func Arguments(call core.Call) json.RawMessage {
	if !IsPatchTool(call.Name) {
		return call.Arguments
	}
	fields := map[string]json.RawMessage{}
	patch, isPatch := Patch(call)
	if json.Unmarshal(call.Arguments, &fields) != nil && !isPatch {
		return call.Arguments
	}
	rewritten := map[string]any{}
	for name, value := range fields {
		if !isPatch || slices.Contains(optionFields, name) {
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
	encoded, err := json.Marshal(rewritten)
	if err != nil {
		return call.Arguments
	}
	return encoded
}

// Commands returns the command list a Bash call asks for, read leniently, or nil when its arguments carry none. A call to apply_patch as a tool yields the one command that runs its patch. Displays, search and recovery use it; execution reads the call strictly and also refuses unknown fields and empty commands.
func Commands(call core.Call) []string {
	var arguments struct {
		Commands List `json:"commands"`
	}
	_ = json.Unmarshal(Arguments(call), &arguments)
	return arguments.Commands
}
