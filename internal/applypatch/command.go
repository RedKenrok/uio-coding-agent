package applypatch

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
)

// Exit codes of the command: the patch applied, it does not fit the files, or it cannot be read or the invocation is wrong.
const (
	ExitApplied = 0
	ExitNotFit  = 1
	ExitUsage   = 2
)

// EditFormatVariable names the environment variable through which a run tells apply_patch --help which format its model is shown first.
const EditFormatVariable = "UIO_EDIT_FORMAT"

// Names are the program names that run the command through a link to the uio binary. applypatch is accepted because Codex answers to both and models trained on it type either.
var Names = []string{"apply_patch", "applypatch"}

// IsName reports whether a program or command name selects apply_patch.
func IsName(name string) bool {
	for _, candidate := range Names {
		if name == candidate {
			return true
		}
	}
	return false
}

// Main runs apply_patch [--check] [--allow-outside] [PATCH] and returns its exit code. The patch is the single argument, or stdin when there is none.
func Main(arguments []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fail := func(code int, message string) int {
		_, _ = fmt.Fprintf(stderr, "apply_patch: %s\n", message)
		return code
	}
	check, allowOutside, patch, given := false, false, "", false
	for _, argument := range arguments {
		switch {
		case argument == "--check":
			check = true
		case argument == "--allow-outside":
			allowOutside = true
		case argument == "-h" || argument == "--help":
			_, _ = io.WriteString(stdout, Help(os.Getenv(EditFormatVariable)))
			return ExitApplied
		case given:
			return fail(ExitUsage, "give the patch as one argument (quote it) or on stdin, not as several arguments")
		// A diff starts with "--- ", so only an argument without a newline can be an option.
		case strings.HasPrefix(argument, "-") && !strings.Contains(argument, "\n"):
			return fail(ExitUsage, fmt.Sprintf("unknown option %s; usage: %s", argument, usage))
		default:
			patch, given = argument, true
		}
	}
	if !given {
		if terminal, ok := stdin.(*os.File); ok {
			if info, err := terminal.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
				return fail(ExitUsage, "no patch given; pass it as an argument or on stdin, for example apply_patch <<'EOF' ... EOF")
			}
		}
		content, err := io.ReadAll(io.LimitReader(stdin, 2*MaxFileBytes+1))
		if err != nil {
			return fail(ExitUsage, "reading the patch from stdin: "+err.Error())
		}
		if len(content) > 2*MaxFileBytes {
			return fail(ExitUsage, "the patch is larger than 32 MiB")
		}
		patch = string(content)
	}
	if strings.TrimSpace(patch) == "" {
		return fail(ExitUsage, "no patch given; pass it as an argument or on stdin, for example apply_patch <<'EOF' ... EOF")
	}
	directory, err := os.Getwd()
	if err != nil {
		return fail(ExitNotFit, err.Error())
	}
	// A model may send several apply_patch commands for one file in a single step, and uio runs them in parallel. Without the lock each would read the same original and the last write would silently undo the others, while every command reports success.
	if release := lockProject(directory); release != nil {
		defer release()
	}
	// With the sandbox off, or for a person at a shell, nothing else stops a ../ or absolute path from editing files of another project, so only a deliberate flag allows it.
	root := ""
	if !allowOutside {
		root = projectRoot(directory)
	}
	result, err := Plan(directory, root, patch)
	var malformedError *MalformedError
	var notFitError *NotFitError
	switch {
	case errors.As(err, &malformedError):
		return fail(ExitUsage, malformedError.Message+"\nNothing was written.")
	case errors.As(err, &notFitError):
		return fail(ExitNotFit, notFitError.Message+"\nNothing was written; fix this part and send the whole patch again.")
	case err != nil:
		return fail(ExitNotFit, err.Error())
	}
	if check {
		_, _ = io.WriteString(stdout, "Check only; nothing was written.\n"+result.Report())
		return ExitApplied
	}
	if err := result.Write(); err != nil {
		return fail(ExitNotFit, err.Error())
	}
	_, _ = io.WriteString(stdout, result.Report())
	return ExitApplied
}

// Help is the usage text. format, the run's edit_format, decides which format is explained first; the others follow.
func Help(format string) string {
	sections := []string{applyPatchHelp, searchReplaceHelp}
	if Format(format) == FormatSearchReplace {
		sections = []string{searchReplaceHelp, applyPatchHelp}
	}
	return helpIntroduction + "\n" + strings.Join(sections, "\n") + "\n" + unifiedHelp + "\n" + helpRules
}

// The parts of the help text.
const (
	helpIntroduction = usage + `

Edit files with a patch given as the argument or on stdin. Every edit must fit
its file at exactly one place, or nothing is written. --check reports without
writing. Paths must stay inside the project (the folder with .git above the
working directory); --allow-outside lifts that. Exit 0: applied; 1: does not
fit the files; 2: unreadable patch or a path outside the project.
`
	applyPatchHelp = `Format apply_patch (several files, add, delete, move):
  apply_patch <<'EOF'
  *** Begin Patch
  *** Update File: src/calc.py
  @@ def multiply(a, b):
  -    return a + b
  +    return a * b
  *** Add File: docs/notes.md
  +first line
  *** Delete File: old.txt
  *** End Patch
  EOF
  Lines start with a space (unchanged), - (removed) or + (added). An @@ line
  may name the function or class to search in. Hunks of a file go in file
  order. *** Move to: NEW after *** Update File: renames the file.
`
	searchReplaceHelp = `Format search_replace (exact replacements):
  apply_patch <<'EOF'
  src/calc.py
  <<<<<<< SEARCH
      return a + b
  =======
      return a * b
  >>>>>>> REPLACE
  EOF
  The SEARCH part must match the file exactly once: whole lines, or part of
  one line. An empty SEARCH part creates a new file. Repeat path and block
  for more edits.
`
	unifiedHelp = `A unified diff, as git diff prints it, works too; line numbers are ignored.
`
	helpRules = `Trailing whitespace, Unicode quotes and dashes, and one uniform indentation
change are tolerated and reported. Do not read a file back after a patch that
applied: a patch that does not fit fails and names the closest lines.
`
)

// projectRoot returns the root of the project around directory, or directory itself when it cannot be resolved.
func projectRoot(directory string) string {
	root, err := sandbox.ProjectRoot(directory)
	if err != nil {
		return directory
	}
	return root
}

// usage is the command line synopsis, shared by the help text and the error for an unknown option.
const usage = "apply_patch [--check] [--allow-outside] [PATCH]"

// lockProject holds an exclusive advisory lock on the project root around directory until release is called, so apply_patch commands started anywhere in the project apply one after another. Commands in different folders can edit the same file through relative paths such as ../main.go, so a lock per working directory would not keep them apart. The root folder is locked rather than each file because a write replaces the file with a new one, which a waiting command would not see through a lock on the old file. A file system without locks returns nil: an unlocked edit is still better than refusing every edit.
func lockProject(directory string) (release func()) {
	root := projectRoot(directory)
	descriptor, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil
	}
	if err := unix.Flock(descriptor, unix.LOCK_EX); err != nil {
		_ = unix.Close(descriptor)
		return nil
	}
	return func() { _ = unix.Close(descriptor) }
}
