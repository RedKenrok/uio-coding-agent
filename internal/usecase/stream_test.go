package usecase

import (
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestCommandLabel extracts redacted program labels for command.started without leaking arguments or secrets.
func TestCommandLabel(t *testing.T) {
	cases := []struct {
		name    string
		command core.Command
		secrets []string
		want    string
	}{
		{
			name:    "go command",
			command: core.Command{Call: core.Call{Name: "bash"}, Text: "go test ./..."},
			want:    "go",
		},
		{
			name:    "env prefix stripped",
			command: core.Command{Call: core.Call{Name: "bash"}, Text: "API_KEY=supersecretvalue123 CGO_ENABLED=0 go build ./cmd/uio"},
			want:    "go",
		},
		{
			name:    "apply_patch bash command",
			command: core.Command{Call: core.Call{Name: "bash"}, Text: "apply_patch <<'EOF'\n*** Begin Patch\n*** End Patch\nEOF"},
			want:    "apply_patch",
		},
		{
			name:    "uio apply_patch command",
			command: core.Command{Call: core.Call{Name: "bash"}, Text: "uio apply_patch --check <<'EOF'\nEOF"},
			want:    "apply_patch",
		},
		{
			name:    "apply_patch tool call",
			command: core.Command{Call: core.Call{Name: "apply_patch"}, Text: "*** Begin Patch\n*** End Patch"},
			want:    "apply_patch",
		},
		{
			name:    "uio subagent command",
			command: core.Command{Call: core.Call{Name: "bash"}, Text: "uio --name helper 'check tests'"},
			want:    "uio",
		},
		{
			name:    "full path reduced to basename",
			command: core.Command{Call: core.Call{Name: "bash"}, Text: "/usr/local/bin/rg secret_arg"},
			want:    "rg",
		},
		{
			name:    "secret in command word redacted",
			command: core.Command{Call: core.Call{Name: "bash"}, Text: "SUPER_SECRET_CMD_VALUE arg1"},
			secrets: []string{"SUPER_SECRET_CMD_VALUE"},
			want:    "[redacted]",
		},
		{
			name:    "credential url redacted",
			command: core.Command{Call: core.Call{Name: "bash"}, Text: "https://user:pass123@example.com/run.sh"},
			want:    "https://example.com/run.sh",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := commandLabel(testCase.command, testCase.secrets...)
			if got != testCase.want {
				t.Fatalf("commandLabel(%q) = %q, want %q", testCase.command.Text, got, testCase.want)
			}
			if strings.Contains(got, "supersecretvalue123") || strings.Contains(got, "SUPER_SECRET_CMD_VALUE") || strings.Contains(got, "pass123") {
				t.Fatalf("secret leaked in label: %q", got)
			}
		})
	}
}
