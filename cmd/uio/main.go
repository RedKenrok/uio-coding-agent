package main

import (
	"os"
	"path/filepath"

	"github.com/RedKenrok/uio-coding-agent/internal/app"
	"github.com/RedKenrok/uio-coding-agent/internal/applypatch"
	"github.com/RedKenrok/uio-coding-agent/internal/bashsession"
)

// main hands the command line to the app package and exits with the code it returns, so the entry point holds no logic of its own. A run links the names apply_patch, applypatch and bash_session to this binary, so the program name selects that command before anything else is read.
func main() {
	name := filepath.Base(os.Args[0])
	if applypatch.IsName(name) {
		os.Exit(applypatch.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	if name == bashsession.Name {
		os.Exit(bashsession.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(app.Main(os.Args[1:]))
}
