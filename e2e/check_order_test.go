package e2e

import (
	"fmt"
	"strings"
	"testing"
)

// TestCheckWaitsForEdit protects tools.check_order through the whole program: with wait, a check in the same list as a slow edit reads the new file and gets its full timeout after the edit, and with advice the system prompt holds the advice. By default the check starts at once and the prompt keeps its warning.
func TestCheckWaitsForEdit(t *testing.T) {
	const advice, warning = "Put an edit and its check in one command, joined with", "Do not edit one file from parallel commands."
	for order, testCase := range map[string]struct{ content, prompt string }{
		"parallel": {"old", warning},
		"advice":   {"old", advice},
		"wait":     {"new", warning},
	} {
		t.Run(order, func(t *testing.T) {
			fixture := setup(t)
			var result string
			server := newChatServer(t, func(count int, _, last string) chatReply {
				if count == 1 {
					return chatReply{calls: []chatCall{{"bash", map[string]any{"commands": []string{"echo old > file; sleep 1.2; echo new > file", "sleep 0.9; echo \"content=$(cat file)\""}, "timeout_seconds": 2}}}}
				}
				result = last
				return chatReply{text: "done"}
			})
			server.configure(fixture, fmt.Sprintf(localModels, 100000)+"\n[tools]\ncheck_order = \""+order+"\"\n")
			fixture.runReal(0, "--trust", "start")
			if !strings.Contains(result, "content="+testCase.content) || strings.Contains(result, "stopped at its timeout") {
				t.Errorf("want the %s file in:\n%s", testCase.content, result)
			}
			if _, messages := requestParts(t, server.snapshot()[0]); !strings.Contains(messages, testCase.prompt) {
				t.Errorf("the prompt does not say %q:\n%s", testCase.prompt, messages)
			}
		})
	}
}
