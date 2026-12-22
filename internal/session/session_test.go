package session

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/discovery"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
)

// builtinHints is the hint list of a run without configured hints.
var builtinHints = config.Loaded{Settings: config.Defaults()}.Hints()

// discover selects paths and the global folder the way admission does, then reads the context.
func discover(directory string, tools bool) (Context, error) {
	return discoverLimits(directory, tools, 65536, 100)
}

// discoverLimits is discover with explicit instruction and skill limits.
func discoverLimits(directory string, tools bool, instructionsLimit, skillsLimit int) (Context, error) {
	return discoverHints(directory, tools, instructionsLimit, skillsLimit, builtinHints)
}

// discoverHints is discoverLimits with an explicit executable hint list.
func discoverHints(directory string, tools bool, instructionsLimit, skillsLimit int, hints []config.Hint) (Context, error) {
	paths, err := discovery.Locate(directory)
	if err != nil {
		return Context{}, err
	}
	folder, _, err := discovery.GlobalFolder()
	if err != nil {
		return Context{}, err
	}
	return DiscoverSelected(directory, paths, folder, tools, instructionsLimit, skillsLimit, hints, sandbox.Hidden{Builtin: true})
}

// TestFullExecutableSnapshot protects the executable hints: all built-in hints found on PATH are listed in order, uio and apply_patch among them because every run puts them on PATH, and none of them is executed.
func TestFullExecutableSnapshot(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("PATH", directory)
	marker := filepath.Join(directory, "executed")
	// Git's repository probe is separate from hint lookup; ignore that probe so any other execution of a hinted command still fails this test.
	script := "#!/bin/sh\nif [ \"$1\" = \"-C\" ]; then exit 1; fi\n: > '" + marker + "'\n"
	for _, name := range config.HintNames(builtinHints) {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	discovered, err := discover(directory, true)
	if err != nil {
		t.Fatal(err)
	}
	const expected = "bash, cat, head, tail, find, grep, patch, sed, awk, uio, apply_patch, rg, fd, sd, ast-grep, jq, pgrep"
	if strings.Join(discovered.Commands, ", ") != expected {
		t.Fatal("missing or duplicate executable hints", discovered.Commands)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("hint discovery executed a command", err)
	}
}

// TestEnvironmentSnapshot protects the environment part of the snapshot: operating system, architecture and only the executable hints that exist and are executable, plus uio and apply_patch, which no PATH lookup decides; and no hints with tools disabled.
func TestEnvironmentSnapshot(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("PATH", directory)
	marker := filepath.Join(directory, "executed")
	for _, name := range []string{"head", "tail", "git", "rg"} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte("#!/bin/sh\n: > '"+marker+"'\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(directory, "patch"), []byte("not executable"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tools := range []bool{true, false} {
		discovered, err := discover(directory, tools)
		if err != nil {
			t.Fatal(err)
		}
		if discovered.OS != runtime.GOOS || discovered.Arch != runtime.GOARCH {
			t.Fatal(discovered.OS, discovered.Arch)
		}
		if tools {
			if strings.Join(discovered.Commands, ", ") != "head, tail, uio, apply_patch, rg" {
				t.Fatal(discovered.Commands)
			}
		} else if len(discovered.Commands) != 0 {
			t.Fatal("command hints with tools disabled", discovered.Commands)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("discovery executed a hinted command", err)
	}
}

// TestCustomExecutableHintsDoNotExecuteCandidates protects configured hints: their order is kept, missing names are skipped, an empty list or disabled tools give none, and no candidate is executed.
func TestCustomExecutableHintsDoNotExecuteCandidates(t *testing.T) {
	directory := t.TempDir()
	marker := filepath.Join(directory, "executed")
	for _, name := range []string{"first", "second"} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte("#!/bin/sh\ntouch "+marker+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", directory)
	hints := []config.Hint{{Name: "second", Source: config.HintUser}, {Name: "missing", Source: config.HintUser}, {Name: "first", Source: config.HintUser}}
	context, err := discoverHints(directory, true, 65536, 100, hints)
	if err != nil {
		t.Fatal(err)
	}
	if len(context.Commands) != 2 || context.Commands[0] != "second" || context.Commands[1] != "first" {
		t.Fatal(context.Commands)
	}
	if _, err = os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("candidate executed", err)
	}
	context, err = discoverHints(directory, true, 65536, 100, nil)
	if err != nil || len(context.Commands) != 0 {
		t.Fatal(context.Commands, err)
	}
	context, err = discoverHints(directory, false, 65536, 100, hints)
	if err != nil || len(context.Commands) != 0 {
		t.Fatal(context.Commands, err)
	}
}
