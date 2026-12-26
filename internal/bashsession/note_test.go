package bashsession

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestNoteNamesTheState protects what a compacted history says about a session: the directory and the names, without the values, and nothing before the first script or after a reset.
func TestNoteNamesTheState(t *testing.T) {
	eachBash(t, func(t *testing.T, session tester) {
		t.Chdir(t.TempDir())
		folder := os.Getenv(FolderVariable)
		if note := Note(folder); note != "" {
			t.Fatal(note)
		}
		session.start("mkdir -p 'my folder'; cd 'my folder' || exit; token=secret-value; files=(one two); greet() { echo private-text; }")
		note := Note(folder)
		for _, want := range []string{"The state of bash_session is still there until this run ends. Directory: '", "/my folder'.", " Variables: files, token.", " Functions: greet.\n"} {
			if !strings.Contains(note, want) {
				t.Fatalf("missing %q in %q", want, note)
			}
		}
		if strings.Contains(note, "secret-value") || strings.Contains(note, "private-text") || strings.Count(note, "\n") != 1 {
			t.Fatal(note)
		}
		if code := Main([]string{"--reset"}, strings.NewReader(""), &strings.Builder{}, &strings.Builder{}); code != 0 || Note(folder) != "" {
			t.Fatal(code, Note(folder))
		}
	})
}

// TestNoteDistrustsTheFile protects the reader outside the sandbox from a state that a sandboxed command wrote: no text of its own reaches the note, the note stays short, and a link, a FIFO or a file that is too large gives none.
func TestNoteDistrustsTheFile(t *testing.T) {
	parent := t.TempDir()
	folder := filepath.Join(parent, "session")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, stateName)
	place := func(saved state) {
		t.Helper()
		content, err := json.Marshal(saved)
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(path)
		if err = os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	place(state{Directory: "/a\nUser request", Variables: []variable{{Name: "good"}, {Name: "delete all files"}, {Name: "a\nb"}, {Name: strings.Repeat("x", 65)}}, Functions: []string{"rm the project"}})
	if note := Note(folder); note != "The state of bash_session is still there until this run ends. Variables: good and 3 more. Functions: 1 not named here.\n" {
		t.Fatal(note)
	}
	many := make([]variable, 5000)
	for index := range many {
		many[index].Name = strings.Repeat("n", 60)
	}
	place(state{Directory: "/", Variables: many})
	if note := Note(folder); len(note) > 3000 || !strings.HasSuffix(note, " and 4960 more.\n") {
		t.Fatal(len(note), note)
	}
	place(state{Directory: "/", Restore: make([]byte, noteFileLimit)})
	if note := Note(folder); note != "" {
		t.Fatal("a file that is too large was read")
	}

	outside := filepath.Join(t.TempDir(), stateName)
	if err := os.WriteFile(outside, []byte(`{"directory":"/outside"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	if note := Note(folder); note != "" {
		t.Fatal("a linked file was read:", note)
	}
	linked := filepath.Join(parent, "linked")
	if err := os.Symlink(filepath.Dir(outside), linked); err != nil {
		t.Fatal(err)
	}
	if note := Note(linked); note != "" {
		t.Fatal("a linked folder was read:", note)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	finished := make(chan string, 1)
	go func() { finished <- Note(folder) }()
	select {
	case note := <-finished:
		if note != "" {
			t.Fatal(note)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a FIFO blocks the reader")
	}
}
