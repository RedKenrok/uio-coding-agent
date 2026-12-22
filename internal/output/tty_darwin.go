package output

import (
	"golang.org/x/sys/unix"
)

const ttyRequest = unix.TIOCGETA
