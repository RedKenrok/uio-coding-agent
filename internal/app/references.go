package app

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/cli"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/mediafile"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
)

// fileReference keeps the user's spelling alongside the path used for permission checks.
type fileReference struct {
	path, label string
	first, last int
	inline      bool
}

// attachmentPath avoids cleaning away a symlink followed by .. before the filesystem resolves it.
func attachmentPath(directory, path string) string {
	if filepath.IsAbs(path) || directory == "" {
		return path
	}
	return directory + string(filepath.Separator) + path
}

// parseReference gives existing -f paths priority so numeric filenames keep working.
func parseReference(directory, value string, inline bool) (fileReference, error) {
	reference := fileReference{path: value, label: value, inline: inline}
	if !inline {
		if _, err := os.Lstat(attachmentPath(directory, value)); !errors.Is(err, os.ErrNotExist) {
			return reference, nil
		}
	}
	var suffix string
	if strings.HasPrefix(value, "{") {
		path, tail, closed := strings.Cut(value[1:], "}")
		if !closed || path == "" || (tail != "" && !strings.HasPrefix(tail, ":")) {
			return reference, fmt.Errorf("invalid braced file reference %q", value)
		}
		reference.path, suffix = path, tail
	} else if index := strings.LastIndexByte(value, ':'); index >= 0 {
		reference.path, suffix = value[:index], value[index:]
	}
	if reference.path == "" {
		return reference, errors.New("empty file reference")
	}
	if suffix == "" {
		return reference, nil
	}
	start, end, ranged := strings.Cut(suffix[1:], "-")
	if !ranged {
		end = start
	}
	first, firstError := strconv.ParseUint(start, 10, 63)
	last, lastError := strconv.ParseUint(end, 10, 63)
	if firstError != nil || lastError != nil || first == 0 || last < first {
		return reference, fmt.Errorf("invalid line range in %q: use :N or :N-M starting at 1", value)
	}
	reference.first, reference.last = int(first), int(last)
	return reference, nil
}

const referencePunctuation = ".,?!;)]}\"'"

// inlineToken consumes a single reference without treating sentence punctuation as part of the filename.
func inlineToken(text string) (string, error) {
	offset := 0
	if strings.HasPrefix(text, "{") {
		closing := strings.IndexByte(text, '}')
		if closing < 0 {
			return "", errors.New("missing } in file reference")
		}
		offset = closing + 1
	}
	end := len(text)
	if space := strings.IndexFunc(text[offset:], unicode.IsSpace); space >= 0 {
		end = offset + space
	}
	return text[:offset] + strings.TrimRight(text[offset:end], referencePunctuation), nil
}

// promptReferences runs before any skills or project instructions are added to the user's text.
func promptReferences(options *cli.Options, directory string) ([]fileReference, error) {
	var references []fileReference
	for _, value := range options.Files {
		reference, err := parseReference(directory, value, false)
		if err != nil {
			return nil, err
		}
		references = append(references, reference)
	}
	if !options.References {
		return references, nil
	}
	var prompt strings.Builder
	text := options.Prompt
	for position := 0; position < len(text); {
		index := strings.IndexByte(text[position:], '@')
		if index < 0 {
			prompt.WriteString(text[position:])
			break
		}
		index += position
		prompt.WriteString(text[position : index+1])
		position = index + 1
		previous, _ := utf8.DecodeLastRuneInString(text[:index])
		if index > 0 && !unicode.IsSpace(previous) && !strings.ContainsRune("([\"'", previous) {
			continue
		}
		if strings.HasPrefix(text[position:], "@") {
			position++
			continue
		}
		token, err := inlineToken(text[position:])
		if err != nil {
			return nil, err
		}
		reference, err := parseReference(directory, token, true)
		if err != nil {
			return nil, err
		}
		reference.label = "@" + token
		references = append(references, reference)
		prompt.WriteString(token)
		position += len(token)
	}
	options.Prompt = prompt.String()
	return references, nil
}

// selectedFile carries the checked path or pre-opened delegated handle so a later lookup cannot redirect a link outside the authorized target.
type selectedFile struct {
	fileReference
	project string
	bound   *os.File
}

// selectFiles checks every inline spelling before combining duplicate selections in first-use order. When running as a delegated command from the shell sandbox, it binds exclusively to the pre-opened descriptors passed by the supervisor.
func selectFiles(options *cli.Options, hidden sandbox.Hidden) ([]selectedFile, error) {
	references, err := promptReferences(options, "")
	if err != nil || len(references) == 0 {
		return nil, err
	}
	if delegatedInputs.active {
		return selectDelegatedFiles(references)
	}
	directory, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	project, err := sandbox.ProjectRoot(directory)
	if err != nil {
		return nil, err
	}
	type selection struct {
		path        string
		first, last int
	}
	seen := make(map[selection]int)
	var files []selectedFile
	spellings := make(map[fileReference]bool)
	for _, reference := range references {
		if spellings[reference] {
			continue
		}
		spellings[reference] = true
		absolute := attachmentPath(directory, reference.path)
		resolved, err := filepath.EvalSymlinks(absolute)
		if err != nil {
			wrapped := fmt.Errorf("cannot read attachment %s: %w", reference.label, err)
			if errors.Is(err, os.ErrNotExist) {
				return nil, &exitcode.Caused{Cause: "input.missing", Err: wrapped}
			}
			return nil, wrapped
		}
		file := selectedFile{fileReference: reference}
		if reference.inline {
			roots := []string{project}
			if !within(resolved, roots) || hiddenPath(absolute, hidden, roots) || hiddenPath(resolved, hidden, roots) || hiddenCredential(resolved, hidden, project) {
				return nil, fmt.Errorf("%s must be a visible file inside the project; use -f for an intentional attachment", reference.label)
			}
			file.project = project
			file.path, err = filepath.Rel(project, resolved)
			if err != nil {
				return nil, err
			}
		}
		key := selection{resolved, reference.first, reference.last}
		if index, exists := seen[key]; exists {
			if files[index].label != file.label {
				files[index].label += ", " + file.label
			}
			continue
		}
		seen[key] = len(files)
		files = append(files, file)
	}
	return files, nil
}

// selectDelegatedFiles matches each parsed reference to its pre-opened descriptor from the supervisor, deduplicating by file identity so path names are never re-opened outside the sandbox.
func selectDelegatedFiles(references []fileReference) ([]selectedFile, error) {
	if len(delegatedInputs.files) != len(references) {
		return nil, errors.New("delegated attachment descriptors do not match the prompt references")
	}
	type selection struct {
		device      uint64
		inode       uint64
		first, last int
	}
	seen := make(map[selection]int)
	var files []selectedFile
	for index, reference := range references {
		bound := delegatedInputs.files[index]
		if bound == nil {
			return nil, fmt.Errorf("missing delegated descriptor for %s", reference.label)
		}
		var status unix.Stat_t
		if err := unix.Fstat(int(bound.Fd()), &status); err != nil {
			return nil, fmt.Errorf("cannot read attachment %s: %w", reference.label, err)
		}
		key := selection{uint64(status.Dev), status.Ino, reference.first, reference.last}
		if existing, ok := seen[key]; ok {
			if files[existing].label != reference.label {
				files[existing].label += ", " + reference.label
			}
			continue
		}
		seen[key] = len(files)
		files = append(files, selectedFile{fileReference: reference, bound: bound})
	}
	return files, nil
}

// open uses a nonblocking handle so a FIFO cannot stall validation. Delegated inputs return a duplicate of the pre-opened descriptor; inline lookups confine access under os.OpenRoot.
func (file selectedFile) open() (*os.File, error) {
	if file.bound != nil {
		duplicated, err := unix.FcntlInt(file.bound.Fd(), unix.F_DUPFD_CLOEXEC, 3)
		if err != nil {
			return nil, err
		}
		clone := os.NewFile(uintptr(duplicated), file.label)
		if _, err := clone.Seek(0, io.SeekStart); err != nil {
			_ = clone.Close()
			return nil, err
		}
		return clone, nil
	}
	if file.project == "" {
		return openRegular(file.path)
	}
	flags := os.O_RDONLY | unix.O_NONBLOCK
	root, err := os.OpenRoot(file.project)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	return root.OpenFile(file.path, flags|unix.O_NOFOLLOW, 0)
}

// excerpt limits total scanning across files, including skipped lines that never count toward the attachment budget.
func excerpt(source io.Reader, file fileReference, remaining int, scanRemaining *int64) ([]byte, error) {
	limited := &io.LimitedReader{R: source, N: *scanRemaining + 1}
	reader := bufio.NewReader(limited)
	header, _ := reader.Peek(12)
	if mediafile.Sniff(header) != "" {
		return nil, fmt.Errorf("%s: line ranges require text, not images or PDFs", file.label)
	}
	var result []byte
	for line := 1; ; {
		fragment, err := reader.ReadSlice('\n')
		*scanRemaining -= int64(len(fragment))
		if *scanRemaining < 0 {
			return nil, errors.New("line ranges exceed the 64 MiB scan limit")
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) && err != io.EOF {
			return nil, err
		}
		if line >= file.first {
			if len(fragment) > remaining-len(result) {
				return nil, fmt.Errorf("%s exceeds the remaining input limit", file.label)
			}
			result = append(result, fragment...)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if line == file.last && (len(fragment) > 0 || len(result) > 0 && result[len(result)-1] != '\n') {
			return result, nil
		}
		if err == io.EOF {
			return nil, fmt.Errorf("%s: line %d does not exist", file.label, file.last)
		}
		line++
	}
}
