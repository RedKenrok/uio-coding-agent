package session

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// TestBashVersion protects how the version of Bash is found: the Bash of macOS is asked, any other program is only searched and never started, and a program without a version text or a file that would block gives none.
func TestBashVersion(t *testing.T) {
	if version := BashVersion(context.Background(), systemBash); !strings.Contains(version, ".") {
		t.Fatal("the Bash of macOS has no version:", version)
	}
	folder := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(folder, name)
		if err := os.WriteFile(path, []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	marker := filepath.Join(folder, "started")
	script := "#!/bin/sh\ntouch '" + marker + "'\necho 'GNU bash, version 9.9.1(1)-release'\n"
	if version := BashVersion(context.Background(), write("wrapper", script)); version != "" {
		t.Fatal("a wrapper has a version:", version)
	}
	if version := BashVersion(context.Background(), write("built", "\x00@(#)Bash version 5.3.20(1) release GNU\x00\n"+script)); version != "5.3" {
		t.Fatal("the version text is not found:", version)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("a program on PATH was started")
	}
	pipe := filepath.Join(folder, "pipe")
	if err := unix.Mkfifo(pipe, 0600); err != nil {
		t.Fatal(err)
	}
	if version := BashVersion(context.Background(), pipe); version != "" {
		t.Fatal(version)
	}
}

// TestBashPath protects that an update behind an unchanged link counts as another Bash, and that a missing Bash is no error.
func TestBashPath(t *testing.T) {
	folder, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(folder, "5.3")
	if err := os.WriteFile(program, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", folder)
	if path := BashPath(); path != "" {
		t.Fatal(path)
	}
	if err := os.Symlink(program, filepath.Join(folder, "bash")); err != nil {
		t.Fatal(err)
	}
	if path := BashPath(); path != program {
		t.Fatal(path)
	}
}
