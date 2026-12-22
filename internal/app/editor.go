package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/cli"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// promptFile is the file a prompt was written in with --edit or --edit-file.
type promptFile struct {
	path string
	// owned is set for a file in uio's saved prompts folder, which uio removes once the prompt is stored. A file the user keeps elsewhere is never removed.
	owned bool
}

// release removes a file uio owns, once its prompt is stored or the user emptied it.
func (file *promptFile) release() {
	if file != nil && file.owned {
		// A file that cannot be removed holds a prompt that was sent, and cleanup removes it after the retention period.
		_ = os.Remove(file.path)
	}
}

// keep tells the user where the prompt that was not sent is, and how to send it. A file the user named with --edit-file needs no such line, because the user knows it.
func (file *promptFile) keep(presentation *output.Presentation) {
	if file != nil && file.owned {
		_ = presentation.Line(output.Warning, "uio: your prompt is saved in "+file.path+"; send it with uio --edit-file "+textutil.ShellQuote(file.path))
	}
}

// fallbackEditors lists the terminal editors tried in order when neither VISUAL nor EDITOR is set.
var fallbackEditors = []string{"nano", "pico", "vim", "vi"}

// resolveEditor chooses the editor command for --edit. VISUAL is the full-screen editor and EDITOR the line editor, as Git and other command-line tools choose between them; when neither is set, it picks the first available editor from nano, pico, vim and vi on PATH.
func resolveEditor(lookupEnvironment func(string) string, lookPath func(string) (string, error)) (string, error) {
	if editor := strings.TrimSpace(lookupEnvironment("VISUAL")); editor != "" {
		return editor, nil
	}
	if editor := strings.TrimSpace(lookupEnvironment("EDITOR")); editor != "" {
		return editor, nil
	}
	for _, candidate := range fallbackEditors {
		if _, lookupError := lookPath(candidate); lookupError == nil {
			// Return the bare command name rather than the resolved path so paths with spaces are not split by the shell.
			return candidate, nil
		}
	}
	return "", errors.New("no editor found; set VISUAL or EDITOR, or install nano, pico, vim or vi")
}

// editPrompt opens the user's editor on the prompt file and returns the text written there, without whitespace at the start and end. The text is not filtered further, unlike a Git commit message, because a prompt may start with "#" as a Markdown heading. An empty file, an editor that fails and an interruption all send nothing, and the reason is already printed: the returned error carries exit 2 for an empty file, 1 for a failed editor and 130 for an interruption.
func editPrompt(ctx context.Context, options cli.Options, dataDirectory string, presentation *output.Presentation) (string, *promptFile, error) {
	// The editor talks to the terminal even when standard input is a pipe, which stays the prompt's attached input, as the trust question does.
	terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", nil, exitcode.With(core.ExitUsage, errors.New("--edit needs a terminal to run the editor in"))
	}
	// The operation's result is already determined; closing this handle is cleanup only.
	defer func() { _ = terminal.Close() }()
	// Resolve the editor before creating a prompt file so a missing editor leaves no empty file behind.
	editor, err := resolveEditor(os.Getenv, exec.LookPath)
	if err != nil {
		return "", nil, exitcode.With(core.ExitFailure, err)
	}
	file, err := openPromptFile(options, dataDirectory)
	if err != nil {
		return "", nil, exitcode.With(core.ExitUsage, err)
	}
	// The editor value from VISUAL or EDITOR may hold arguments, such as code --wait, so the shell splits it.
	command := exec.Command("sh", "-c", editor+` "$1"`, "sh", file.path)
	command.Stdin, command.Stdout, command.Stderr = terminal, terminal, terminal
	// A uio that the person starts from inside the editor, such as :!uio status, is theirs and not an agent's, so the editor never passes a parent claim on.
	command.Env = slices.DeleteFunc(os.Environ(), func(variable string) bool { return strings.HasPrefix(variable, "UIO_PARENT=") })
	// Ctrl+C reaches the editor too, because it shares the terminal; an editor that stops on it exits with a failure and nothing is sent.
	runErr := command.Run()
	data, readErr := os.ReadFile(file.path)
	if readErr != nil {
		return "", nil, exitcode.With(core.ExitFailure, fmt.Errorf("cannot read the prompt file: %w", readErr))
	}
	text := strings.TrimSpace(string(data))
	if runErr == nil && ctx.Err() == nil && text != "" {
		return text, file, nil
	}
	// The checks run in this order because an interruption also makes the editor fail, and an interrupted editor may leave an empty file.
	switch {
	case ctx.Err() != nil:
		_ = presentation.Line(output.Warning, "uio: interrupted, nothing sent")
		file.keep(presentation)
		return "", nil, exitcode.With(core.InterruptExit(), nil)
	case runErr != nil:
		_ = presentation.Line(output.Warning, "uio: the editor failed ("+runErr.Error()+"), nothing sent")
		file.keep(presentation)
		return "", nil, exitcode.With(core.ExitFailure, nil)
	}
	file.release()
	_ = presentation.Line(output.Warning, "uio: empty prompt, nothing sent")
	return "", nil, exitcode.With(core.ExitUsage, nil)
}

// openPromptFile returns the file the editor opens: the saved prompt --edit-file names, or a new private file in uio's saved prompts folder that starts with the prompt given on the command line. The name ends in .md, so editors highlight Markdown.
func openPromptFile(options cli.Options, dataDirectory string) (*promptFile, error) {
	folder := filepath.Join(dataDirectory, store.SavedPrompts)
	if options.EditFile != "" {
		if options.Prompt != "" {
			return nil, errors.New("--edit-file takes no prompt; the file holds it")
		}
		info, err := os.Stat(options.EditFile)
		if err != nil {
			return nil, fmt.Errorf("--edit-file: %w", err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("--edit-file: %s is not a regular file", options.EditFile)
		}
		owned := false
		if resolved, err := filepath.EvalSymlinks(options.EditFile); err == nil {
			ownFolder, folderErr := filepath.EvalSymlinks(folder)
			owned = folderErr == nil && filepath.Dir(resolved) == ownFolder
		}
		return &promptFile{path: options.EditFile, owned: owned}, nil
	}
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return nil, err
	}
	// CreateTemp makes the file with mode 0600, so only the user reads the prompt.
	created, err := os.CreateTemp(folder, "prompt-*.md")
	if err != nil {
		return nil, err
	}
	file := &promptFile{path: created.Name(), owned: true}
	if options.Prompt != "" {
		_, err = created.WriteString(options.Prompt + "\n")
	}
	if err = errors.Join(err, created.Close()); err != nil {
		file.release()
		return nil, err
	}
	return file, nil
}
