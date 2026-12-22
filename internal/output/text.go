package output

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// TTY reports whether the file is a terminal. A terminal-attribute query is the portable test: it fails for files, pipes and sockets.
func TTY(file *os.File) bool {
	_, err := unix.IoctlGetTermios(int(file.Fd()), ttyRequest)
	return err == nil
}

// Write writes text to the file. Text can carry repository or provider content, so control sequences are removed when the destination is a terminal, where they would act, and kept byte for byte in a file or pipe.
func Write(file *os.File, text string) error {
	if TTY(file) {
		text = textutil.Clean(text)
	}
	_, err := io.WriteString(file, text)
	return err
}

// Line writes text and a newline to the file. The write error is dropped because the callers use it for best-effort diagnostics, where a failure has nowhere else to be reported.
func Line(file *os.File, text string) { _ = Write(file, fmt.Sprintln(text)) }
