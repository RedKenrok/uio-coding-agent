package app

import (
	"embed"
	"fmt"
)

// embeddedHelp stores each command's help text (and agent-facing help text) in internal/app/help/*.txt so help prose lives outside Go source files.
//
//go:embed help/*.txt
var embeddedHelp embed.FS

// embeddedHelpText reads one embedded help file from internal/app/help/<name>.txt and panics if the file is missing, so a broken reference fails immediately at startup or during tests.
func embeddedHelpText(name string) string {
	content, err := embeddedHelp.ReadFile("help/" + name + ".txt")
	if err != nil {
		panic(fmt.Sprintf("missing embedded help file %q: %v", name, err))
	}
	return string(content)
}
