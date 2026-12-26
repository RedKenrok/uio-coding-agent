package session

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"time"

	"golang.org/x/sys/unix"
)

// systemBash is the Bash of macOS. It lies on the sealed system volume, so no project or command can replace it.
const systemBash = "/bin/bash"

// bashFileLimit bounds how much of a Bash program is searched for its version. The program of Homebrew has about 0.9 MB.
const bashFileLimit = 16 << 20

// embeddedVersion matches the identification text that the source of Bash puts in every build, with the major and minor version. Apple leaves it out of its own build.
var embeddedVersion = regexp.MustCompile(`@\(#\)Bash version (\d+\.\d+)`)

// reportedVersion matches the major and minor version in the output of bash --version.
var reportedVersion = regexp.MustCompile(`version (\d+\.\d+)`)

// BashPath is the program that runs the commands, the first bash on PATH, with symbolic links followed. A package manager installs a new version behind the same link, so the resolved path changes with the version. It is empty when there is none.
func BashPath() string {
	path, err := exec.LookPath("bash")
	if err != nil {
		return ""
	}
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return ""
	}
	return path
}

// BashVersion is the major and minor version of the Bash at path, such as "5.3", or empty when it is unknown. Only the Bash of macOS is started to ask for it. Any other one is searched for the version text in its file, because PATH can lead to a file that a sandboxed command wrote, and starting that here would run it outside the sandbox.
func BashVersion(ctx context.Context, path string) string {
	if path == systemBash {
		// --version reads no startup file, not even one that BASH_ENV names.
		limited, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		report, err := exec.CommandContext(limited, systemBash, "--version").Output()
		if err != nil {
			return ""
		}
		return versionIn(reportedVersion, report)
	}
	content, err := readProgram(path)
	if err != nil {
		return ""
	}
	return versionIn(embeddedVersion, content)
}

// versionIn returns the version that pattern captures in content, or nothing.
func versionIn(pattern *regexp.Regexp, content []byte) string {
	match := pattern.FindSubmatch(content)
	if match == nil {
		return ""
	}
	return string(match[1])
}

// readProgram reads a program file up to bashFileLimit. The file is opened without blocking, so a FIFO cannot hang the run.
func readProgram(path string) ([]byte, error) {
	descriptor, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	opened := os.NewFile(uintptr(descriptor), path)
	defer func() { _ = opened.Close() }()
	info, err := opened.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("a program must be a regular file")
	}
	return io.ReadAll(io.LimitReader(opened, bashFileLimit))
}
