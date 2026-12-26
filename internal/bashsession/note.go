package bashsession

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

const (
	// noteFileLimit bounds the state file that Note reads. The file holds the saved text as base64, which is a third longer, and the names.
	noteFileLimit = 4 * stateLimit
	// noteNames and noteNameBytes bound how many variables and how many functions a note names, and the length of one name. The model pays for the note in every later request.
	noteNames     = 40
	noteNameBytes = 64
	// noteDirectoryBytes bounds the directory. macOS allows no longer path.
	noteDirectoryBytes = 1024
)

// notedName matches the names a note repeats. Bash allows more characters in the name of a function, but a sandboxed command can write the file, so a name must not be able to hold a sentence.
var notedName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.:+-]*$`)

// Note tells the model in one line what its session holds, for a history that no longer shows the scripts. It names the directory, the variables and the functions, and never a value. It is empty when there is no state, or none that can be read.
//
// uio calls it outside the sandbox on a file that a sandboxed command can replace. So a link out of the folder above the session is refused, a FIFO cannot block, and the size and the characters are checked.
func Note(folder string) string {
	root, err := os.OpenRoot(filepath.Dir(folder))
	if err != nil {
		return ""
	}
	defer func() { _ = root.Close() }()
	file, err := root.OpenFile(filepath.Join(filepath.Base(folder), stateName), os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer func() { _ = file.Close() }()
	if information, err := file.Stat(); err != nil || !information.Mode().IsRegular() {
		return ""
	}
	content, err := io.ReadAll(io.LimitReader(file, noteFileLimit+1))
	if err != nil || len(content) > noteFileLimit {
		return ""
	}
	var saved state
	if json.Unmarshal(content, &saved) != nil {
		return ""
	}
	variables := make([]string, 0, len(saved.Variables))
	for _, item := range saved.Variables {
		variables = append(variables, item.Name)
	}
	var parts strings.Builder
	if printable := !strings.ContainsFunc(saved.Directory, func(character rune) bool { return !unicode.IsPrint(character) }); printable && saved.Directory != "" && len(saved.Directory) <= noteDirectoryBytes {
		parts.WriteString(" Directory: " + textutil.ShellQuote(saved.Directory) + ".")
	}
	parts.WriteString(namesNote("Variables", variables))
	parts.WriteString(namesNote("Functions", saved.Functions))
	if parts.Len() == 0 {
		return ""
	}
	return "The state of " + Name + " is still there until this run ends." + parts.String() + "\n"
}

// namesNote lists names under a label, and counts those that it leaves out. It is empty without names.
func namesNote(label string, names []string) string {
	var shown []string
	for _, name := range names {
		if len(shown) < noteNames && len(name) <= noteNameBytes && notedName.MatchString(name) {
			shown = append(shown, name)
		}
	}
	omitted := len(names) - len(shown)
	switch {
	case len(names) == 0:
		return ""
	case len(shown) == 0:
		return fmt.Sprintf(" %s: %d not named here.", label, omitted)
	case omitted > 0:
		return fmt.Sprintf(" %s: %s and %d more.", label, strings.Join(shown, ", "), omitted)
	}
	return fmt.Sprintf(" %s: %s.", label, strings.Join(shown, ", "))
}
