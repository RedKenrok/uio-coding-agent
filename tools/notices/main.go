// Command notices writes THIRD_PARTY_NOTICES: the license text of the Go toolchain and of every module linked into the release binary. Their MIT and BSD licenses require the text to ship with the binary, so the release archives and the Homebrew formula install the file.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// licenseNames are the file names that hold a module's license or its notice, in the order they are printed.
var licenseNames = []string{"LICENSE", "LICENSE.md", "LICENSE.txt", "LICENCE", "COPYING", "NOTICE", "NOTICE.md", "NOTICE.txt"}

// module is one dependency linked into a release binary, with the folder its source was read from.
type module struct {
	path, version, directory string
}

// main writes the notices to THIRD_PARTY_NOTICES in the working directory, which must be the repository root.
func main() {
	text, err := Notices()
	if err == nil {
		err = os.WriteFile("THIRD_PARTY_NOTICES", text, 0o644)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// Notices renders the notices file for the modules that the release binaries link.
func Notices() ([]byte, error) {
	modules, err := linkedModules()
	if err != nil {
		return nil, err
	}
	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		return nil, err
	}
	var builder bytes.Buffer
	builder.WriteString("uio includes the following third-party code. Their licenses ask for this text to be shipped with the program.\n\nSQLite, which github.com/mattn/go-sqlite3 compiles into uio, is in the public domain and needs no notice.\n")
	root := strings.TrimSpace(string(goroot))
	// Homebrew moves the license of its Go out of GOROOT into the folder above, so both places are tried.
	goLicense, err := os.ReadFile(filepath.Join(root, "LICENSE"))
	if errors.Is(err, os.ErrNotExist) {
		goLicense, err = os.ReadFile(filepath.Join(filepath.Dir(root), "LICENSE"))
	}
	if err != nil {
		return nil, err
	}
	section(&builder, "The Go standard library and runtime (LICENSE)", goLicense)
	for _, dependency := range modules {
		var found bool
		for _, name := range licenseNames {
			content, err := os.ReadFile(filepath.Join(dependency.directory, name))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			found = true
			section(&builder, dependency.path+" "+dependency.version+" ("+name+")", content)
		}
		if !found {
			return nil, fmt.Errorf("%s %s has no license file in %s", dependency.path, dependency.version, dependency.directory)
		}
	}
	return builder.Bytes(), nil
}

// section appends one license with a title line between rules, so a reader can find each module.
func section(builder *bytes.Buffer, title string, content []byte) {
	rule := strings.Repeat("=", 72)
	fmt.Fprintf(builder, "\n%s\n%s\n%s\n\n%s\n", rule, title, rule, strings.TrimSpace(string(content)))
}

// linkedModules lists the modules whose packages the release binaries import, sorted by path. go list reports only modules with linked packages, so a module that go.mod lists for tests or tools is left out.
func linkedModules() ([]module, error) {
	command := exec.Command("go", "list", "-deps", "-tags", "sqlite_omit_load_extension", "-f", "{{with .Module}}{{if not .Main}}{{.Path}}\t{{.Version}}\t{{.Dir}}{{end}}{{end}}", "github.com/RedKenrok/uio-coding-agent/cmd/uio")
	command.Env = append(os.Environ(), "CGO_ENABLED=1")
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("go list: %w", err)
	}
	seen := map[string]module{}
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			continue
		}
		seen[fields[0]] = module{fields[0], fields[1], fields[2]}
	}
	modules := make([]module, 0, len(seen))
	for _, dependency := range seen {
		modules = append(modules, dependency)
	}
	slices.SortFunc(modules, func(first, second module) int { return strings.Compare(first.path, second.path) })
	return modules, nil
}
