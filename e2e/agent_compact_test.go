package e2e

import (
	"fmt"
	"strings"
	"testing"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// bigOutput fills a conversation with output that a compaction can drop. The marker is computed, so it appears in the output but not in the command.
const bigOutput = "for number in $(seq 1 1500); do echo \"filler $((number + 700000)) line\"; done"

// latestRequest returns the body of the last request that the recorder received for a model whose name starts with prefix.
func latestRequest(t *testing.T, recorder *delegationRecorder, prefix string) string {
	t.Helper()
	recorder.mutex.Lock()
	defer recorder.mutex.Unlock()
	for index := len(recorder.requests) - 1; index >= 0; index-- {
		if body := string(recorder.requests[index]); strings.Contains(body, `"model":"`+prefix) {
			return body
		}
	}
	t.Fatal("no request for", prefix)
	return ""
}

// TestAgentCompactsItsOwnHistory protects "uio agent compact" for a primary agent, inside and outside the shell sandbox. The next request of the same run starts from the agent's summary, the user's latest message and the step that asked, and no summary request is sent. The first message never mentions the command.
func TestAgentCompactsItsOwnHistory(t *testing.T) {
	for _, sandboxed := range []bool{true, false} {
		t.Run(fmt.Sprintf("sandbox=%v", sandboxed), func(t *testing.T) {
			fixture := setup(t)
			provider := delegateRecorder(t, bigOutput)
			provider.configure(fixture, fmt.Sprintf("[sandbox]\nenabled = %v\n", sandboxed))
			fixture.runReal(0, "--trust", "first task")
			before := latestRequest(t, provider, "parent")
			if !strings.Contains(before, "filler 700001 line") || strings.Contains(before, "agent compact") {
				t.Fatal("first run", before)
			}
			provider.mutex.Lock()
			provider.command = fmt.Sprintf("%q agent compact --json <<'SUMMARY'\nDecision: keep the parser.\nSUMMARY\necho same-step-result", binary)
			provider.mutex.Unlock()
			output, notices := fixture.runReal(0, "--json", "second task")
			result := decodeEnvelope(t, output)
			if len(result.Compactions) != 1 || result.Compactions[0].Cause != core.CompactRequestedCause {
				t.Fatal(output, latestToolOutput(fixture))
			}
			if !strings.Contains(notices, "compacted at the agent's request (kept the last step)") {
				t.Fatal(notices)
			}
			after := latestRequest(t, provider, "parent")
			for _, want := range []string{"Requested compaction:", "Decision: keep the parser.", "second task", "same-step-result", `\"status\":\"requested\"`} {
				if !strings.Contains(after, want) {
					t.Fatalf("missing %q: %s", want, after)
				}
			}
			if strings.Contains(after, "filler 700001 line") {
				t.Fatal("the old output is still sent", after)
			}
			provider.mutex.Lock()
			requests := len(provider.requests)
			provider.command = ""
			provider.mutex.Unlock()
			// Two steps in each run and nothing else: the summary cost no request of its own.
			if requests != 4 {
				t.Fatal("requests", requests)
			}
			rows, _ := fixture.runReal(0, "status", "--requests", "--json")
			if strings.Contains(rows, `"intent":"compaction"`) || strings.Count(rows, `"intent":"turn"`) != 4 {
				t.Fatal(rows)
			}
			history, _ := fixture.runReal(0, "history")
			if !strings.Contains(history, "with the agent's own summary]") || !strings.Contains(history, "first task") {
				t.Fatal(history)
			}
			// The next run continues on the compacted history.
			fixture.runReal(0, "third task")
			if next := latestRequest(t, provider, "parent"); !strings.Contains(next, "Decision: keep the parser.") || strings.Contains(next, "filler 700001 line") {
				t.Fatal(next)
			}
			assertTreeFinished(fixture)
		})
	}
}

// TestAgentCompactRefusals protects what is not applied: a missing, oversized or binary summary is a usage error, a person cannot use the command, and a compaction that would save nothing leaves the history as it is and tells the model.
func TestAgentCompactRefusals(t *testing.T) {
	fixture := setup(t)
	fixture.run(2, "agent", "compact")
	provider := delegateRecorder(t, fmt.Sprintf(`test -e asked && exit 0; touch asked; %q agent compact; printf 'none=%%s\n' $?; head -c 70000 /dev/zero | tr '\0' 'a' | %q agent compact; printf 'large=%%s\n' $?; printf '\377' | %q agent compact; printf 'binary=%%s\n' $?; echo short | %q agent compact; printf 'short=%%s\n' $?`, binary, binary, binary, binary))
	// The recorder answers the notice about the skipped compaction with the same command, which then does nothing.
	provider.configure(fixture, "")
	output, _ := fixture.runReal(0, "--trust", "--json", "task")
	if result := decodeEnvelope(t, output); len(result.Compactions) != 0 {
		t.Fatal(output)
	}
	results := toolOutput(fixture)
	for _, want := range []string{"none=2", "large=2", "binary=2", "short=0"} {
		if !strings.Contains(results, want) {
			t.Fatalf("missing %q: %s", want, results)
		}
	}
	if request := latestRequest(t, provider, "parent"); !strings.Contains(request, "The compaction you asked for was not applied: ") {
		t.Fatal(request)
	}
	if countKind(fixture, core.EventContextCompacted) != 0 {
		t.Fatal("a marker was written")
	}
	assertTreeFinished(fixture)
}

// TestSubagentCompactsOnlyItself protects the scope of a subagent's compaction: its own history shrinks and its primary agent's stays.
func TestSubagentCompactsOnlyItself(t *testing.T) {
	fixture := setup(t)
	provider := delegateRecorder(t, fmt.Sprintf("%q --name worker 'child task'", binary))
	provider.childCommand = bigOutput
	provider.configure(fixture, "")
	fixture.runReal(0, "--trust", "first")
	provider.mutex.Lock()
	provider.childCommand = fmt.Sprintf("echo 'Finding: the lexer is fine.' | %q agent compact", binary)
	provider.mutex.Unlock()
	fixture.runReal(0, "second")
	var origin string
	if err := fixture.database().QueryRow(`SELECT c.origin FROM events e JOIN conversations c ON c.id=e.conversation_id WHERE e.kind='context_compacted'`).Scan(&origin); err != nil || origin != "subagent" {
		t.Fatal(origin, err)
	}
	if request := latestRequest(t, provider, "child"); !strings.Contains(request, "Finding: the lexer is fine.") || strings.Contains(request, "filler 700001 line") {
		t.Fatal(request)
	}
	assertTreeFinished(fixture)
}
