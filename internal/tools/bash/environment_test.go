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

// TestEnvironmentKeepsPolicyPath protects the PATH of a sandboxed command: the policy leaves out folders the command cannot read, so uio's own PATH must not come back, or a program there would shadow a working one and fail.
func TestEnvironmentKeepsPolicyPath(t *testing.T) {
	t.Setenv("PATH", "/unreadable:/usr/bin")
	variables := Tool{LinkDirectory: "/links"}.environment(core.Run{}, core.Call{ID: "call"}, []string{"PATH=/usr/bin"})
	if !slices.Contains(variables, "PATH=/links:/usr/bin") {
		t.Fatal(strings.Join(variables, "\n"))
	}
}
