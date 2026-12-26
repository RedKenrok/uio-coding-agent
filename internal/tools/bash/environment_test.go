package bash

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestEnvironmentLinksAndEditFormat protects the run's additions to a command's environment: the apply_patch link directory goes first on PATH once, even when a subagent inherits a PATH that already holds it, and UIO_EDIT_FORMAT names the model's format.
func TestEnvironmentLinksAndEditFormat(t *testing.T) {
	if got := withDirectory("/usr/bin:/bin", "/data/bin/abc"); got != "/data/bin/abc:/usr/bin:/bin" {
		t.Fatal(got)
	}
	if got := withDirectory("/data/bin/abc:/usr/bin", "/data/bin/abc"); got != "/data/bin/abc:/usr/bin" {
		t.Fatal("an inherited directory was added twice", got)
	}
	if got := withDirectory("/usr/bin", ""); got != "/usr/bin" {
		t.Fatal("a run without links changed PATH", got)
	}
	t.Setenv("PATH", "/usr/bin")
	variables := Tool{LinkDirectory: "/links", EditFormat: "apply_patch"}.environment(core.Run{Tools: true}, core.Call{ID: "call"}, os.Environ())
	if !slices.Contains(variables, "PATH=/links:/usr/bin") || !slices.Contains(variables, "UIO_EDIT_FORMAT=apply_patch") {
		t.Fatal(strings.Join(variables, "\n"))
	}
}

// TestEnvironmentNamesOutputFolder protects the folder with whole outputs: a command gets the folder of its own run, and a run without one does not pass on the folder of its parent.
func TestEnvironmentNamesOutputFolder(t *testing.T) {
	inherited := []string{"UIO_OUTPUT=/parent"}
	files := newTestOutputFiles(t, 1)
	if variables := (Tool{Files: files}).environment(core.Run{}, core.Call{ID: "call"}, inherited); !slices.Contains(variables, "UIO_OUTPUT="+files.Folder()) || slices.Contains(variables, "UIO_OUTPUT=/parent") {
		t.Fatal(strings.Join(variables, "\n"))
	}
	if variables := (Tool{}).environment(core.Run{}, core.Call{ID: "call"}, inherited); strings.Contains(strings.Join(variables, "\n"), "UIO_OUTPUT") {
		t.Fatal(strings.Join(variables, "\n"))
	}
}

// TestEnvironmentNamesSession protects the bash_session of a run: only a tool with a session passes one on, and never that of the parent, because its state is a script that other commands wrote.
func TestEnvironmentNamesSession(t *testing.T) {
	inherited := []string{"UIO_SESSION=/parent"}
	if variables := (Tool{Session: "/own"}).environment(core.Run{}, core.Call{ID: "call"}, inherited); !slices.Contains(variables, "UIO_SESSION=/own") || slices.Contains(variables, "UIO_SESSION=/parent") {
		t.Fatal(strings.Join(variables, "\n"))
	}
	if variables := (Tool{}).environment(core.Run{}, core.Call{ID: "call"}, inherited); strings.Contains(strings.Join(variables, "\n"), "UIO_SESSION") {
		t.Fatal(strings.Join(variables, "\n"))
	}
}

// TestEnvironmentKeepsPolicyPath protects the PATH of a sandboxed command: the policy leaves out folders the command cannot read, so uio's own PATH must not come back, or a program there would shadow a working one and fail.
func TestEnvironmentKeepsPolicyPath(t *testing.T) {
	t.Setenv("PATH", "/unreadable:/usr/bin")
	variables := Tool{LinkDirectory: "/links"}.environment(core.Run{}, core.Call{ID: "call"}, []string{"PATH=/usr/bin"})
	if !slices.Contains(variables, "PATH=/links:/usr/bin") {
		t.Fatal(strings.Join(variables, "\n"))
	}
}
