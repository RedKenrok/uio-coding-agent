package e2e

import (
	"fmt"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestCommandSurfaceContracts verifies the compact command surface end to end: one-screen help, standard flag syntax, --set validation, hidden applypatch in Bash, removed settings absent from settings --all, and exit 7 preserving distinct causes for schema.mismatch and check.failed in --json and --json-stream.
func TestCommandSurfaceContracts(t *testing.T) {
	fixture := setup(t)

	// One-screen help: at most 40 lines, hides agent-only commands and applypatch.
	helpText, _ := fixture.run(0, "--help")
	lines := strings.Split(strings.TrimRight(helpText, "\n"), "\n")
	if len(lines) > 40 {
		t.Fatalf("uio --help has %d lines, want at most 40:\n%s", len(lines), helpText)
	}
	for _, hidden := range []string{"applypatch", "uio agent", "uio ps", "uio context", "uio checks"} {
		if strings.Contains(helpText, hidden) {
			t.Fatalf("uio --help must not list %q:\n%s", hidden, helpText)
		}
	}

	// Removed settings are absent from uio settings --all, and --set refuses unknown keys.
	allSettings, _ := fixture.run(0, "settings", "--all")
	for _, removed := range []string{"tools.builtin_hints", "tools.parallel_results", "tools.shrink_images", "limits.max_skills", "sandbox.builtin_hidden_files", "sandbox.builtin_domains", "retention.auto_cleanup_hours", "cache.ttl"} {
		if strings.Contains(allSettings, removed) {
			t.Fatalf("uio settings --all still lists removed setting %s", removed)
		}
	}
	if _, stderr := fixture.run(core.ExitUsage, "--tools=off", "--set", "unknown.key=1", "hello"); !strings.Contains(stderr, "unknown setting") {
		t.Fatalf("--set must refuse unknown keys: %s", stderr)
	}

	// Standard flag syntax (--name=value, attached -cREF, grouped short booleans) works end to end.
	out, _ := fixture.run(0, "--tools=off", "--name=alpha", "first")
	if out != "first\n" {
		t.Fatalf("unexpected output for --name=alpha: %q", out)
	}
	out, _ = fixture.run(0, "--tools=off", "-calpha", "-q", "second")
	if out != "second\n" {
		t.Fatalf("unexpected output for -calpha: %q", out)
	}
	// Values starting with - work in the = form.
	if _, stderr := fixture.run(core.ExitUsage, "--tools=off", "--set=effort=-bad", "hello"); !strings.Contains(stderr, "effort") {
		t.Fatalf("expected effort validation error for --set=effort=-bad: %s", stderr)
	}

	// Both schema.mismatch and check.failed exit 7 and keep their distinct causes in --json and --json-stream.
	schemaJSON, _ := fixture.run(core.ExitUnaccepted, "--tools=off", "--json", "--schema", yesNoSchema, "fake:json-invalid")
	if !strings.Contains(schemaJSON, `"cause":"schema.mismatch"`) {
		t.Fatalf("schema.mismatch missing from --json: %s", schemaJSON)
	}
	schemaStream, _ := fixture.run(core.ExitUnaccepted, "--tools=off", "--json-stream", "--schema", yesNoSchema, "fake:json-invalid")
	if !strings.Contains(schemaStream, `"exit_code":7`) || !strings.Contains(schemaStream, `"cause":"schema.mismatch"`) {
		t.Fatalf("schema.mismatch missing from --json-stream: %s", schemaStream)
	}

	checked := setup(t)
	gitProject(t, checked, map[string]string{"state.txt": "fixed\n", ".agents/uio.toml": checkSettings + "attempts = 0\n"})
	server := newChatServer(t, func(count int, _, _ string) chatReply {
		if count == 1 {
			return chatReply{text: "editing via applypatch", commands: []string{"applypatch <<'EOF'\n*** Begin Patch\n*** Update File: state.txt\n@@\n-fixed\n+broken\n*** End Patch\nEOF"}}
		}
		return chatReply{text: "done"}
	})
	server.configure(checked, fmt.Sprintf(localModels, 100000)+"[tools]\napply_patch = true\n")
	checkStream, _ := checked.runReal(core.ExitUnaccepted, "--trust", "--json-stream", "break state")
	if !strings.Contains(checkStream, `"exit_code":7`) || !strings.Contains(checkStream, `"cause":"check.failed"`) {
		t.Fatalf("check.failed missing from --json-stream: %s", checkStream)
	}
	expectFiles(t, checked, map[string]string{"state.txt": "broken\n"})
}
