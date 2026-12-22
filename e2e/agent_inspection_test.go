package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAgentInspection runs through the actual shell tool with a different attached conversation in the same project.
func TestAgentInspection(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"tracked": "initial\n", ".env": "unrelated-secret\n", "AGENTS.md": "test instructions\n"})
	provider := delegateRecorder(t, "")
	provider.configure(fixture, "")
	fixture.runReal(0, "--trust", "private-other")
	foreign := fixture.status().ID
	fixture.runReal(0, "--name", "mine", "needle earlier decision")
	fixture.runReal(0, "-c", "mine", "needle second decision")
	writeProject(t, fixture, map[string]string{"tracked": "already dirty\n"})
	var script strings.Builder
	script.WriteString("echo in-progress >> tracked; echo fresh > new-file; ")
	for index, arguments := range []string{"last --json", "list --json", "search needle --limit 1 --json", "agent usage --json", "status --instructions --json", "agent checks --dry-run --json", "agent diff --json", "history --limit 1 --json", "usage cache --json", "history --runs mine " + foreign, "last -c " + foreign[:7], "usage --by project", "usage --json", "status --json", "search private-other --json"} {
		fmt.Fprintf(&script, "%q %s; printf 'inspect%d=%%s\\n' $?; ", binary, arguments, index)
	}
	provider.mutex.Lock()
	provider.command = script.String()
	provider.mutex.Unlock()
	fixture.runReal(0, "-c", "mine", "--max-steps", "8", "review")
	output := latestToolOutput(fixture)
	for index, code := range []int{0, 0, 0, 0, 0, 0, 0, 0, 0, 2, 2, 5, 0, 0, 0} {
		if !strings.Contains(output, fmt.Sprintf("inspect%d=%d", index, code)) {
			t.Fatalf("inspection %d: %s", index, output)
		}
	}
	for _, want := range []string{`"response":"parent done"`, `"next_cursor":"`, `"has_more":true`, `"steps_remaining":7`, `"available_tokens":`, `"status":"disabled"`, `+in-progress`, `+fresh`, `"matches":[]`} {
		if !strings.Contains(output, want) {
			t.Fatalf("missing %q: %s", want, output)
		}
	}
	for _, private := range []string{"private-other", "unrelated-secret", "-initial", "newer prompt has no successful answer", "test instructions"} {
		if strings.Contains(output, private) {
			t.Fatal(private, output)
		}
	}
	if fixture.status().ID != foreign {
		t.Fatal("attachment changed")
	}
	if staged := gitCommand(t, fixture, "diff", "--cached"); staged != "" {
		t.Fatal(staged)
	}
	assertTreeFinished(fixture)
}

// TestHistoryPagesAndChecks verifies stable cursors, recorded check outcomes and no re-execution on inspection.
func TestHistoryPagesAndChecks(t *testing.T) {
	fixture := setup(t)
	gitProject(t, fixture, map[string]string{"a": "old"})
	provider := delegateRecorder(t, "echo edit > a")
	provider.configure(fixture, "[checks]\ncommands = ['echo ran >> log']\n")
	fixture.runReal(0, "--trust", "edit")
	page, _ := fixture.run(0, "history", "--events", "--limit", "1", "--json")
	var first struct {
		Cursor string `json:"last_event_id"`
		More   bool   `json:"has_more"`
		Events []struct {
			Run string `json:"run_id"`
		}
	}
	if err := json.Unmarshal([]byte(page), &first); err != nil || !first.More || first.Cursor == "" || len(first.Events) != 1 {
		t.Fatal(page, err)
	}
	next, _ := fixture.run(0, "history", "--events", "--run", first.Events[0].Run, "--after", first.Cursor, "--json")
	if strings.Contains(next, first.Cursor) || !strings.Contains(next, "user_message") {
		t.Fatal(next)
	}
	runs, _ := fixture.run(0, "history", "--runs", "--json")
	if !strings.Contains(runs, `"status":"passed"`) || !strings.Contains(runs, `"attempts":1`) || !strings.Contains(runs, `"exit_code":0`) {
		t.Fatal(runs)
	}
	if data, err := os.ReadFile(filepath.Join(fixture.workingDirectory, "log")); err != nil || string(data) != "ran\n" {
		t.Fatal(string(data), err)
	}
}

// TestAgentSearchAndChildAnswer keeps raw command operands out of both matches and cursors. The child's successful answer survives the end of its run.
func TestAgentSearchAndChildAnswer(t *testing.T) {
	fixture := setup(t)
	provider := delegateRecorder(t, "echo never-return-this-operand")
	provider.configure(fixture, "")
	fixture.runReal(0, "--trust", "first")
	provider.mutex.Lock()
	provider.command = fmt.Sprintf(`%q --name reviewer review >/dev/null; %q last -c reviewer --json; %q search echo --commands --json; %q search never-return-this-operand --commands --json; %q list --active --name reviewer --json`, binary, binary, binary, binary, binary)
	provider.mutex.Unlock()
	fixture.runReal(0, "inspect")
	output := latestToolOutput(fixture)
	for _, want := range []string{`"response":"child done"`, `"role":"command"`, `"match":"echo"`, `"matches":[]`, `"runs":[]`} {
		if !strings.Contains(output, want) {
			t.Fatal(want, output)
		}
	}
	if strings.Contains(output, "never-return-this-operand") {
		t.Fatal(output)
	}
}
