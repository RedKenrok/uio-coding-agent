package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestBashCompletionPreservesPathsAndPromptSeparator protects two completion rules: file names with spaces complete as one word, and words after the "--" prompt separator never complete as flags.
func TestBashCompletionPreservesPathsAndPromptSeparator(t *testing.T) {
	script, err := filepath.Abs("../../completions/uio.bash")
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	file := filepath.Join(directory, "with spaces.txt")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("bash", "-c", `source "$1"
COMP_WORDS=(uio --file "$2/with")
COMP_CWORD=2
_uio_complete
printf '%s\n' "${COMPREPLY[@]}"
COMP_WORDS=(uio -- --eff)
COMP_CWORD=2
_uio_complete
if [ ${#COMPREPLY[@]} -ne 0 ]; then exit 1; fi
`, "completion-test", script, directory)
	out, err := command.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != file {
		t.Fatal(string(out), err)
	}
}
