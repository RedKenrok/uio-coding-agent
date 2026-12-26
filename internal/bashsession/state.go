package bashsession

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// state is what a session keeps between two scripts.
type state struct {
	// Restore is the Bash script that brings back the variables and functions. It is stored as bytes, because a variable can hold text that is not valid UTF-8.
	Restore []byte `json:"restore"`
	// Directory is the working directory, or empty for that of the command.
	Directory string     `json:"directory"`
	Variables []variable `json:"variables"`
	Functions []string   `json:"functions"`
	// empty is set when nothing was saved yet.
	empty bool
}

// variable names one saved variable and the size of the text that restores it.
type variable struct {
	Name  string `json:"name"`
	Bytes int    `json:"bytes"`
}

// largest is the variable that takes the most space.
func (saved state) largest() variable {
	var largest variable
	for _, candidate := range saved.Variables {
		if candidate.Bytes > largest.Bytes {
			largest = candidate
		}
	}
	return largest
}

// list describes a session by its names. It leaves out the values, which can be long or secret.
func (saved state) list() string {
	if saved.empty {
		return "The session is empty.\n"
	}
	var builder strings.Builder
	fmt.Fprintf(&builder, "directory: %s\n", saved.Directory)
	for _, item := range saved.Variables {
		fmt.Fprintf(&builder, "variable: %s (%s)\n", item.Name, textutil.Size(int64(item.Bytes)))
	}
	for _, name := range saved.Functions {
		fmt.Fprintf(&builder, "function: %s\n", name)
	}
	return builder.String()
}

// load reads the saved state. A session without one is empty.
func (current session) load() (state, error) {
	content, err := os.ReadFile(current.path(stateName))
	if errors.Is(err, os.ErrNotExist) {
		return state{empty: true}, nil
	}
	if err != nil {
		return state{}, err
	}
	var saved state
	return saved, json.Unmarshal(content, &saved)
}

// store replaces the saved state in one step, so a kill leaves either the old state or the new one.
func (current session) store(saved state) error {
	content, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	temporary := current.path(stateName + ".new")
	if err = os.WriteFile(temporary, content, 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, current.path(stateName))
}

// wrapper is the Bash script around the script of the model. It writes the variables of the fresh shell to the given descriptor, sources the state and the script at top level, and writes the variables, functions and directory when the shell exits.
//
// Each field starts with a letter for its kind and ends with a NUL character, which no Bash value can hold. printf %q writes the values, because declare -p of the Bash 3.2 in macOS doubles some control characters. declare -p gives only the attributes. Everything runs in the shell itself, because a subshell for each variable would make a call six times slower. Traps of the script go first, because a DEBUG trap would print between the fields. The posix option goes too, because the Bash 3.2 in macOS refuses the process substitution under it and would report no variables.
//
// The restored text turns on __uio_restored in its last line. Without it, Bash stopped at a syntax error, and the wrapper ends before the script and before the trap, so a part of the state never replaces the whole. extglob is on during the restore, because Bash cannot read a function with such a pattern without it. The script is named by a variable, because a sourced script without arguments sees those of the wrapper.
func wrapper(descriptor int) string {
	return strings.ReplaceAll(`__uio_dump() {
	builtin set +euxvfC +o posix
	builtin local __uio_name __uio_key
	while IFS= builtin read -r __uio_name; do
		builtin printf 'V%s\0D' "$__uio_name"
		builtin declare -p "$__uio_name"
		builtin printf '\0'
		builtin eval 'for __uio_key in "${!'"$__uio_name"'[@]}"; do builtin printf "K%q\0E%q\0" "$__uio_key" "${'"$__uio_name"'[$__uio_key]}"; done'
	done < <(builtin compgen -v)
	if [[ $1 == end ]]; then
		builtin unset -f __uio_dump
		builtin printf F; builtin declare -f; builtin printf '\0N'; builtin declare -F; builtin printf '\0C%s\0' "$PWD"
	fi
	builtin printf 'Z\0'
}
__uio_dump start >&DESCRIPTOR 2>/dev/null
builtin shopt -s extglob
. "$1"
builtin shopt -u extglob
[[ $__uio_restored ]] || builtin exit 2
builtin printf 'R\0' >&DESCRIPTOR
builtin trap '{ builtin trap - DEBUG ERR RETURN; } >/dev/null 2>&1; { __uio_dump end; } >&DESCRIPTOR 2>/dev/null' EXIT
__uio_script=$2
builtin unset __uio_restored
builtin set --
. "$__uio_script"
`, "DESCRIPTOR", fmt.Sprint(descriptor))
}

// restored is the last line of the text that a new Bash sources, by which the wrapper knows that Bash read all of it.
const restored = "\n__uio_restored=yes\n"

// dump is what one Bash wrote about itself. restored is false when the saved state could not be read, so the script did not run. complete is false when Bash ended before it wrote everything.
type dump struct {
	state    state
	restored bool
	complete bool
}

// managed matches the variables that Bash or uio sets anew in every shell. UIO_ variables name things of one command, such as its call.
var managed = regexp.MustCompile(`^(__uio_.*|UIO_.*|BASH.*|COMP_.*|DIRSTACK|EPOCH.*|EUID|FUNCNAME|GROUPS|HISTCMD|LINENO|OLDPWD|PIPESTATUS|PPID|PWD|RANDOM|SECONDS|SHELLOPTS|SHLVL|SRANDOM|UID|_)$`)

// readDump reads what the wrapper writes and builds the state from it. A variable that the fresh shell had with the same value is left out: the next shell has it too, and it can be a secret from the environment that must not reach the disk.
func readDump(source io.Reader) dump {
	reader := bufio.NewReader(source)
	fresh := map[string]string{}
	first := true
	var result dump
	var restore strings.Builder
	var pending *shellVariable
	finish := func() {
		if pending == nil || managed.MatchString(pending.name) {
			return
		}
		text := pending.assignment()
		if first {
			fresh[pending.name] = text
		} else if fresh[pending.name] != text {
			restore.WriteString(text)
			result.state.Variables = append(result.state.Variables, variable{Name: pending.name, Bytes: len(text)})
		}
	}
	for {
		field, err := reader.ReadString(0)
		if err != nil || len(field) < 2 {
			return result
		}
		kind, text := field[0], field[1:len(field)-1]
		describes := strings.ContainsRune("DKE", rune(kind))
		if describes && pending == nil || pending != nil && kind != 'E' && len(pending.keys) != len(pending.values) {
			// Something else wrote to the descriptor, so nothing after it can be trusted.
			return result
		}
		if pending != nil && !describes {
			finish()
			pending = nil
		}
		switch kind {
		case 'V':
			pending = &shellVariable{name: text}
		case 'D':
			// The text is "declare FLAGS NAME=VALUE".
			if words := strings.SplitN(text, " ", 3); len(words) == 3 {
				pending.flags, pending.declaration = words[1], text
			}
		case 'K':
			pending.keys = append(pending.keys, text)
		case 'E':
			pending.values = append(pending.values, text)
		case 'F':
			restore.WriteString(text)
		case 'N':
			for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
				words := strings.Fields(line)
				if len(words) != 3 {
					continue
				}
				result.state.Functions = append(result.state.Functions, words[2])
				if strings.Contains(words[1], "x") {
					restore.WriteString("builtin export -f " + words[2] + "\n")
				}
			}
		case 'R':
			result.restored = true
		case 'C':
			result.state.Directory = text
		case 'Z':
			if !first {
				result.state.Restore, result.complete = []byte(restore.String()), true
				return result
			}
			first = false
		}
	}
}

// shellVariable is one variable as the wrapper describes it. A variable that is not an array has one element with the key 0, or none when it was declared without a value. Keys and values are quoted for Bash.
type shellVariable struct {
	name, flags, declaration string
	keys, values             []string
}

// assignment is the Bash text that restores the variable. Every element is assigned on its own, because the Bash 3.2 in macOS doubles some control characters in an array that is assigned as a whole. The read-only attribute therefore comes last.
func (item shellVariable) assignment() string {
	var builder strings.Builder
	flags := strings.ReplaceAll(item.flags, "r", "")
	if flags == "-" || flags == "" {
		flags = "--"
	}
	switch {
	case item.flags == "":
		return ""
	case strings.Contains(flags, "n"):
		// A name reference holds the name of another variable, and its elements are those of that variable.
		return item.declaration
	case strings.ContainsAny(flags, "aA"):
		fmt.Fprintf(&builder, "declare %s %s\n", flags, item.name)
		if len(item.keys) == 0 && strings.Contains(item.declaration, "=") {
			fmt.Fprintf(&builder, "%s=()\n", item.name)
		}
		for index, key := range item.keys {
			fmt.Fprintf(&builder, "%s[%s]=%s\n", item.name, key, item.values[index])
		}
	case len(item.values) == 0:
		fmt.Fprintf(&builder, "declare %s %s\n", flags, item.name)
	default:
		fmt.Fprintf(&builder, "declare %s %s=%s\n", flags, item.name, item.values[0])
	}
	if flags != item.flags && strings.Contains(item.flags, "r") {
		fmt.Fprintf(&builder, "declare -r %s\n", item.name)
	}
	return builder.String()
}
