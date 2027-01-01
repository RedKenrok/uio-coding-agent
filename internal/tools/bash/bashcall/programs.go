package bashcall

import (
	"path"
	"regexp"
	"slices"
	"strings"
)

// Program is one program that a command starts, as far as the text of the command shows it.
type Program struct {
	// Words are the name of the program and its arguments, without quotes, redirections, variable assignments and words of the shell before the name.
	Words []string
	// Outputs are the files that the shell writes the output of the program to. Devices such as /dev/null are left out.
	Outputs []string
	// Input is the text of the heredocs that the program reads.
	Input string
}

// shellPrefixes are the words that can stand before the name of a program without being the program that does the work.
var shellPrefixes = []string{"{", "!", "if", "then", "elif", "else", "while", "until", "do", "time", "command", "builtin", "exec", "env", "nohup", "sudo", "timeout"}

// prefixValues are the options of the words in shellPrefixes that take the next word as their value.
var prefixValues = map[string][]string{"sudo": {"-u", "-g", "-h", "-p"}, "env": {"-u", "-C"}, "exec": {"-a"}, "timeout": {"-s", "-k"}}

// assignment matches a variable assignment before the name of a program.
var assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\+?=`)

// withoutPrefixes returns the words from the name of the program on. It drops variable assignments and the words of shellPrefixes, with the options of those words.
func withoutPrefixes(words []string) []string {
	for len(words) > 0 && (assignment.MatchString(words[0]) || slices.Contains(shellPrefixes, words[0])) {
		prefix := words[0]
		if prefix == "command" && len(words) > 1 && strings.EqualFold(words[1], "-v") {
			// This only looks the program up.
			return words
		}
		words = words[1:]
		for len(words) > 0 && strings.HasPrefix(words[0], "-") {
			if slices.Contains(prefixValues[prefix], words[0]) && len(words) > 1 {
				words = words[1:]
			}
			words = words[1:]
		}
		if prefix == "timeout" && len(words) > 0 {
			// The first argument is the duration.
			words = words[1:]
		}
	}
	return words
}

// programReader builds the programs of a command while Programs walks over its text.
type programReader struct {
	programs []Program
	current  Program
	word     strings.Builder
	// inWord is true while a word is being read, also when it is still empty, as in ''.
	inWord bool
	// redirection is the operator whose target is the next word, or empty when the next word is an argument.
	redirection string
	// inTest is true between [[ and ]], where < and > compare and && and || join conditions.
	inTest bool
	// documents are the heredocs whose text starts after the current line, and readers the positions of the programs that read them.
	documents []heredoc
	readers   []int
}

// endWord adds the word that was read to the current program, or to its outputs when a redirection came before it.
func (reader *programReader) endWord() {
	if !reader.inWord {
		return
	}
	word, redirection := reader.word.String(), reader.redirection
	reader.word.Reset()
	reader.inWord, reader.redirection = false, ""
	switch {
	case redirection == "":
		if word == "[[" && len(withoutPrefixes(reader.current.Words)) == 0 {
			reader.inTest = true
		} else if word == "]]" {
			reader.inTest = false
		}
		reader.current.Words = append(reader.current.Words, word)
	case redirection == ">&" && strings.Trim(word, "0123456789-") == "":
		// The target is another open file, such as in 2>&1.
	case strings.HasPrefix(redirection, ">") && !strings.HasPrefix(word, "/dev/"):
		reader.current.Outputs = append(reader.current.Outputs, word)
	}
}

// endProgram closes the current program. A program without words, outputs and heredocs is nothing but a separator.
func (reader *programReader) endProgram() {
	reader.endWord()
	reader.redirection, reader.inTest = "", false
	reader.current.Words = withoutPrefixes(reader.current.Words)
	if len(reader.current.Words) > 0 || len(reader.current.Outputs) > 0 || slices.Contains(reader.readers, len(reader.programs)) {
		reader.programs = append(reader.programs, reader.current)
	}
	reader.current = Program{}
}

// readDocuments gives the heredocs that wait for their text to their programs, and returns the text after the last of them.
func (reader *programReader) readDocuments(text string) string {
	for index, document := range reader.documents {
		program := &reader.programs[reader.readers[index]]
		for text != "" {
			var line string
			line, text, _ = strings.Cut(text, "\n")
			if document.tabs {
				line = strings.TrimLeft(line, "\t")
			}
			if line == document.word {
				break
			}
			program.Input += line + "\n"
		}
	}
	reader.documents, reader.readers = nil, nil
	return text
}

// Programs returns the programs that a command starts, in the order of its text. It reads quotes, comments, redirections and heredocs as the shell does, but it runs nothing and expands nothing. A program inside a double-quoted substitution or inside a script given as an argument is not found. So the result is good for counting and for choosing an order, not for deciding what a command may do.
func Programs(command string) []Program {
	reader := programReader{}
	for text := command; text != ""; {
		character := text[0]
		size := 1
		switch {
		case character == '\\':
			if size = min(2, len(text)); text[size-1] != '\n' {
				reader.word.WriteString(text[1:size])
				reader.inWord = true
			}
		case character == '\'':
			quoted, _, _ := strings.Cut(text[1:], "'")
			reader.word.WriteString(quoted)
			reader.inWord = true
			size = min(len(quoted)+2, len(text))
		case character == '"':
			reader.inWord = true
			for size < len(text) && text[size] != '"' {
				if text[size] == '\\' && size+1 < len(text) {
					size++
				}
				reader.word.WriteByte(text[size])
				size++
			}
			size = min(size+1, len(text))
		case character == '#' && !reader.inWord:
			comment, _, _ := strings.Cut(text, "\n")
			size = len(comment)
		case strings.HasPrefix(text, "$((") || strings.HasPrefix(text, "((") && !reader.inWord && len(withoutPrefixes(reader.current.Words)) == 0:
			// Arithmetic has its own meaning for < and >.
			reader.inWord = true
			if end := strings.Index(text, "))"); end >= 0 {
				size = end + len("))")
			}
		case character == '\n':
			reader.endProgram()
			text = reader.readDocuments(text[1:])
			continue
		case character == ' ' || character == '\t':
			reader.endWord()
		case reader.inTest && strings.IndexByte("<>&|()", character) >= 0:
			reader.endWord()
		case strings.HasPrefix(text, "<(") || strings.HasPrefix(text, ">("):
			reader.endProgram()
			size = 2
		case strings.HasPrefix(text, "<<<"):
			reader.endWord()
			reader.redirection = "<"
			size = 3
		case strings.HasPrefix(text, "<<"):
			reader.endWord()
			document, length := readHeredoc(text)
			if size = 2; length > 0 {
				reader.documents = append(reader.documents, document)
				reader.readers = append(reader.readers, len(reader.programs))
				size = length
			}
		case character == '<' || character == '>' || strings.HasPrefix(text, "&>"):
			if strings.Trim(reader.word.String(), "0123456789") == "" {
				// The digits before the operator name an open file, such as in 2>errors.txt.
				reader.word.Reset()
				reader.inWord = false
			}
			reader.endWord()
			operator := text[:len(text)-len(strings.TrimLeft(text, "<>&|"))]
			reader.redirection = operator
			if strings.HasPrefix(operator, "&") {
				reader.redirection = ">"
			}
			size = len(operator)
		case strings.IndexByte(";&|()`", character) >= 0:
			reader.endProgram()
		default:
			reader.word.WriteByte(character)
			reader.inWord = true
		}
		text = text[size:]
	}
	reader.endProgram()
	return reader.programs
}

// inPlaceOptions match the option of a program that makes it change its files instead of printing the result.
var inPlaceOptions = map[string]*regexp.Regexp{
	"sed":  regexp.MustCompile(`^(?:-[EnrlsuzH]*i|--in-place)`),
	"gsed": regexp.MustCompile(`^(?:-[EnrlsuzH]*i|--in-place)`),
	"perl": regexp.MustCompile(`^-[0-9EWXaeflnpsw]*i`),
}

// gitCommand returns the command of Git that its arguments name, such as apply, or nothing when there is none.
func gitCommand(arguments []string) string {
	for index := 0; index < len(arguments); index++ {
		switch argument := arguments[index]; {
		case argument == "-C" || argument == "-c":
			index++
		case !strings.HasPrefix(argument, "-"):
			return argument
		}
	}
	return ""
}

// Edits reports whether the program changes files: an editing program, one that find or xargs starts, or a program whose output goes to a file. Programs that change files as a side effect, such as a formatter or a build, are not known here.
func (program Program) Edits() bool {
	if len(program.Outputs) > 0 {
		return true
	}
	if len(program.Words) == 0 {
		return false
	}
	name, arguments := path.Base(program.Words[0]), program.Words[1:]
	isPreview := func(options ...string) bool {
		return slices.ContainsFunc(arguments, func(argument string) bool { return slices.Contains(options, argument) })
	}
	switch name {
	case "apply_patch", "applypatch":
		return !isPreview("--help", "-h")
	case "git":
		return gitCommand(arguments) == "apply" && !isPreview("--check", "--stat", "--numstat", "--summary", "--help", "-h")
	case "patch":
		return !isPreview("--dry-run", "-C", "--check", "--help", "--version")
	case "sd":
		return !isPreview("--preview", "-p", "--help", "-h", "--version", "-V")
	case "tee":
		return slices.ContainsFunc(arguments, func(argument string) bool {
			return !strings.HasPrefix(argument, "-") && !strings.HasPrefix(argument, "/dev/")
		})
	case "find", "xargs":
		if name == "find" {
			start := slices.IndexFunc(arguments, func(argument string) bool {
				return slices.Contains([]string{"-exec", "-execdir", "-ok", "-okdir"}, argument)
			})
			if start < 0 {
				return false
			}
			arguments = arguments[start+1:]
		}
		for index, argument := range arguments {
			if slices.Contains([]string{"sed", "gsed", "perl", "sd", "patch", "git", "tee"}, path.Base(argument)) {
				return Program{Words: arguments[index:]}.Edits()
			}
		}
		return false
	}
	option := inPlaceOptions[name]
	return option != nil && slices.ContainsFunc(arguments, option.MatchString)
}

// Edits reports whether a command changes files with one of the programs that Program.Edits knows.
func Edits(command string) bool {
	return slices.ContainsFunc(Programs(command), Program.Edits)
}
