package main

import (
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/measure"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/anthropic"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/gemini"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/openaichat"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/openairesponses"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
)

// The markers are only useful if the scripted commands really print them, in order, against a freshly restored fixture; this also proves the edit, failing test and fix sequence.
func TestTaskScriptRunsAgainstFixture(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("the Bash tool needs bash")
	}
	directory := t.TempDir()
	if err := restoreTaskRepository(directory); err != nil {
		t.Fatal(err)
	}
	for i, step := range taskScript {
		for _, call := range step.calls {
			if strings.ContainsAny(call.marker, "\"\\\n<>&") {
				t.Fatalf("marker %q changes when encoded", call.marker)
			}
			command := exec.Command("bash", "-c", taskCommand(call.command, time.Millisecond))
			command.Dir = directory
			output, err := command.CombinedOutput()
			// Only the deliberately failing test run may exit non-zero.
			if wantFailure := i == 4; (err != nil) != wantFailure {
				t.Fatalf("step %d %q: %v\n%s", i+1, call.command, err, output)
			}
			if !strings.Contains(string(output), call.marker) {
				t.Fatalf("step %d %q lacks %q:\n%s", i+1, call.command, call.marker, output)
			}
		}
	}
	if last := taskScript[len(taskScript)-1]; last.answer == "" || len(last.calls) != 0 {
		t.Fatal("the task must end with a text answer")
	}
}

// Every adapter must decode the parallel first step as three separate Bash calls.
func TestTaskFixtureDecodesParallelCalls(t *testing.T) {
	for _, protocol := range []string{"openai-chat", "openai-responses", "anthropic", "gemini"} {
		t.Run(protocol, func(t *testing.T) {
			recorder, err := newRecorder(protocol, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer recorder.server.Close()
			recorder.begin("task")
			options := transport.Options{Client: recorder.server.Client(), URL: recorder.server.URL, Key: "synthetic-benchmark", Model: "fixture", MaxOutput: 128}
			var provider core.Provider
			segments := []core.Segment{{Role: "system", JSON: []byte(`"synthetic system"`)}}
			prompt, _ := json.Marshal(taskPrompt)
			switch protocol {
			case "openai-chat":
				provider = &openaichat.Provider{Options: options}
				segments = append(segments, core.Segment{Role: "user", JSON: []byte(`[{"role":"user","content":` + string(prompt) + `}]`)})
			case "openai-responses":
				provider = &openairesponses.Provider{Options: options}
				segments = append(segments, core.Segment{Role: "user", JSON: []byte(`[{"type":"message","role":"user","content":[{"type":"input_text","text":` + string(prompt) + `}]}]`)})
			case "anthropic":
				provider = &anthropic.Provider{Options: options}
				segments = append(segments, core.Segment{Role: "user", JSON: []byte(`[{"role":"user","content":[{"type":"text","text":` + string(prompt) + `}]}]`)})
			case "gemini":
				provider = &gemini.Provider{Options: options}
				segments = append(segments, core.Segment{Role: "user", JSON: []byte(`[{"role":"user","parts":[{"text":` + string(prompt) + `}]}]`)})
			}
			turn, err := provider.Next(context.Background(), core.Request{Segments: segments}, func(string) {})
			if err != nil || len(turn.Calls) != len(taskScript[0].calls) {
				t.Fatal(turn, err)
			}
			for i, call := range turn.Calls {
				var arguments struct{ Command string }
				if err := json.Unmarshal(call.Arguments, &arguments); err != nil || call.Name != "bash" || arguments.Command != taskScript[0].calls[i].command {
					t.Fatal(call, err)
				}
			}
			if counts := recorder.snapshot(); counts.failures != 0 || len(counts.postBytes) != 1 || counts.normalizedHash == "" {
				t.Fatal(counts)
			}
		})
	}
}

// TestTaskRequestRequiresPrefixResultsAndMarkers protects the task request verification: a continuation must keep the earlier prefix unchanged and carry a result for every parallel call with its marker text.
func TestTaskRequestRequiresPrefixResultsAndMarkers(t *testing.T) {
	previous := []json.RawMessage{json.RawMessage(`{"role":"user","content":"x"}`)}
	call := json.RawMessage(`{"role":"assistant","tool_calls":[{"id":"task-call-1-0"},{"id":"task-call-1-1"},{"id":"task-call-1-2"}]}`)
	results := json.RawMessage(`{"role":"tool","content":"task-call-1-0 build.sh task-call-1-1 lib/calc.sh:6:subtract() { task-call-1-2 A tiny shell calculator"}`)
	if _, ok := verifyTaskRequest(previous, []json.RawMessage{previous[0], call, results}, 2, taskScript, nil); !ok {
		t.Fatal("valid continuation refused")
	}
	if _, ok := verifyTaskRequest(previous, []json.RawMessage{previous[0], call, json.RawMessage(`{"content":"task-call-1-0 build.sh"}`)}, 2, taskScript, nil); ok {
		t.Fatal("missing parallel results accepted")
	}
	if _, ok := verifyTaskRequest(previous, []json.RawMessage{json.RawMessage(`{"role":"user","content":"y"}`), call, results}, 2, taskScript, nil); ok {
		t.Fatal("changed prefix accepted")
	}
	if _, ok := verifyTaskRequest(nil, previous, 1, taskScript, nil); ok {
		t.Fatal("first request without the task prompt accepted")
	}
}

// A command list may deliver the results of commands that were still running one request later, but never later than that, and its first command's result is always on time.
func TestTaskRequestAcceptsLateListResultsOnce(t *testing.T) {
	script := taskVariant{commands: 3, list: true}.script()
	previous := []json.RawMessage{json.RawMessage(`{"role":"user","content":"x"}`)}
	early := []json.RawMessage{previous[0], json.RawMessage(`{"content":"task-call-1-0 build.sh still running"}`)}
	pending, ok := verifyTaskRequest(previous, early, 2, script, nil)
	if !ok || len(pending) != 2 {
		t.Fatal(pending, ok)
	}
	if _, ok := verifyTaskRequest(previous, []json.RawMessage{previous[0], json.RawMessage(`{"content":"task-call-1-0 still running"}`)}, 2, script, nil); ok {
		t.Fatal("a list without its first result accepted")
	}
	late := append(append([]json.RawMessage(nil), early...), json.RawMessage(`{"content":"task-call-2-0 check multiply 12 multiply 3 4"}`))
	if _, ok := verifyTaskRequest(early, late, 3, script, pending); ok {
		t.Fatal("results missing a second time accepted")
	}
	late = append(late, json.RawMessage(`{"content":"lib/calc.sh:6:subtract() { A tiny shell calculator"}`))
	if rest, ok := verifyTaskRequest(early, late, 3, script, pending); !ok || len(rest) != 0 {
		t.Fatal(rest, ok)
	}
}

// TestNormalizedHashIgnoresDurationAndRoot checks that the normalized request hash does not change with the measured duration or the temporary directory, which differ in every sample.
func TestNormalizedHashIgnoresDurationAndRoot(t *testing.T) {
	body := func(root, duration string) []byte {
		result := `{\"status\":\"completed\",\"output\":\"` + root + `/project\",\"exit_code\":0` + duration + `}`
		return []byte(`{"model":"fixture","prompt_cache_key":"` + root + `","messages":[{"role":"tool","content":"` + result + `"}]}`)
	}
	first, err := normalizedRequestHash(body("/tmp/a", `,\"duration_ms\":12`), "/tmp/a")
	if err != nil {
		t.Fatal(err)
	}
	second, err := normalizedRequestHash(body("/tmp/b", ""), "/tmp/b")
	if err != nil || first != second {
		t.Fatal("duration or root changed the normalized hash", err)
	}
	changed, err := normalizedRequestHash([]byte(strings.Replace(string(body("/tmp/a", "")), "exit_code\\\":0", "exit_code\\\":1", 1)), "/tmp/a")
	if err != nil || changed == first {
		t.Fatal("a changed result kept the normalized hash", err)
	}
}

// TestToolTimeSumsToolSpans checks that only tool execution spans count towards tool time and that the number of calls matches.
func TestToolTimeSumsToolSpans(t *testing.T) {
	one, two := int64(1500000), int64(2500000)
	milliseconds, calls := toolTime(measure.Report{Events: []measure.Event{{Stage: "tool_execution", DurationNS: &one}, {Stage: "history_projection", DurationNS: &two}, {Stage: "tool_execution", DurationNS: &two}}})
	if *milliseconds != 4 || *calls != 2 {
		t.Fatal(*milliseconds, *calls)
	}
}

// Command labels carry measured durations too; masking them keeps the chain stable while a changed exit status still changes it.
func TestNormalizedHashIgnoresLabelDurations(t *testing.T) {
	body := func(label string) []byte {
		return []byte(`{"model":"fixture","messages":[{"role":"tool","content":"{\"output\":\"[1/2] ls -R ` + label + `\\nbuild.sh\\n\"}"}]}`)
	}
	first, err := normalizedRequestHash(body("(exit 0, 0.1s)"), "")
	if err != nil {
		t.Fatal(err)
	}
	if second, err := normalizedRequestHash(body("(exit 0, 12.7s)"), ""); err != nil || second != first {
		t.Fatal("label duration changed the normalized hash", err)
	}
	if spaced, err := normalizedRequestHash(body("(exit 0, 0.1 s)"), ""); err != nil || spaced != first {
		t.Fatal("the label duration of v0.1.0 changed the normalized hash", err)
	}
	if failed, err := normalizedRequestHash(body("(exit 1, 0.1s)"), ""); err != nil || failed == first {
		t.Fatal("a changed exit kept the normalized hash", err)
	}
}
