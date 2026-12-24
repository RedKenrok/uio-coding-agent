package main

import (
	"crypto/sha256"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/measure"
)

// The fixture is embedded so the recorder works from any working directory, without a checkout beside it.
//
//go:embed testdata/task
var taskFiles embed.FS

const taskPrompt = "Add a multiply function to the calculator in this repository and make sh test.sh pass."

// taskCall is one scripted Bash command. marker must appear in the next request's tool results, which proves the command really ran against the restored fixture. Markers avoid quotes, backslashes, newlines and HTML characters, so they read the same inside the doubly encoded result. Edits print nothing; the following test run proves they happened.
type taskCall struct {
	command string
	marker  string
}

// taskStep is one scripted model response: either Bash calls or the final text answer. list sends the calls as the command list of one Bash call instead of separate calls.
type taskStep struct {
	calls  []taskCall
	answer string
	list   bool
}

// taskScript is identical for every protocol and arm, so the request sequence differs only in how each adapter encodes it. The edit and fix write whole files through heredocs because sed -i differs between BSD and GNU systems. Output that depends on directory order is sorted so every filesystem produces the same bytes.
var taskScript = []taskStep{
	{calls: taskPool[:3]},
	{calls: []taskCall{{"cat test.sh", "check multiply 12 multiply 3 4"}}},
	{calls: []taskCall{{"sh scripts/build.sh", "build finished: 4000 modules"}}},
	{calls: []taskCall{{"cat > lib/multiply.sh <<'EOF'\nmultiply() {\n  echo $(( $1 + $2 ))\n}\nEOF", ""}}},
	{calls: []taskCall{{"sh test.sh", "FAIL multiply: got '7', want '12'"}}},
	{calls: []taskCall{{"cat lib/multiply.sh", "echo $(( $1 + $2 ))"}}},
	{calls: []taskCall{{"cat > lib/multiply.sh <<'EOF'\nmultiply() {\n  echo $(( $1 * $2 ))\n}\nEOF", ""}}},
	{calls: []taskCall{{"sh test.sh", "all checks passed"}}},
	{calls: []taskCall{{"grep -rn multiply lib test.sh | sort", "lib/multiply.sh:1:multiply() {"}}},
	{answer: "Added multiply in lib/multiply.sh. The first version added its arguments; after the fix sh test.sh passes all checks."},
}

// taskPool holds the independent read-only commands of the first step. The default script uses the first three as separate calls; --task-commands selects how many the first step runs, and --task-list sends them as one command list.
var taskPool = []taskCall{
	{"ls -R", "build.sh"},
	{"grep -rn '()' lib | sort", "lib/calc.sh:6:subtract() {"},
	{"cat README.md", "A tiny shell calculator"},
	{"head -n 3 scripts/build.sh", "Stands in for a noisy build"},
	{"cat lib/calc.sh", "echo $(( $1 - $2 ))"},
}

// taskVariant selects the first step. A zero variant is the default script, whose first step makes three separate calls that each sleep the full scripted latency.
type taskVariant struct {
	commands int
	list     bool
}

// script returns the steps of the variant. A selected first step staggers its commands' latency (see taskLatency), so the commands finish in index order whether they run one after another or at the same time, and every sample delivers the same results in the same requests.
func (variant taskVariant) script() []taskStep {
	if variant.commands == 0 {
		return taskScript
	}
	steps := append([]taskStep(nil), taskScript...)
	steps[0] = taskStep{calls: taskPool[:variant.commands], list: variant.list}
	return steps
}

// taskLatency is the scripted sleep of one command. In a selected first step, command i of n sleeps (i+1)/n of the configured latency, so the slowest takes the full latency.
func (variant taskVariant) taskLatency(step, index int, latency time.Duration) time.Duration {
	if variant.commands == 0 || step != 1 {
		return latency
	}
	return latency * time.Duration(index+1) / time.Duration(variant.commands)
}

// taskCommand prefixes the optional scripted latency. The sleep is part of the model-visible command, so batches with different latencies are separate experiments.
func taskCommand(command string, latency time.Duration) string {
	if latency <= 0 {
		return command
	}
	return fmt.Sprintf("sleep %.3f; %s", latency.Seconds(), command)
}

// taskCallID builds the tool call identifier used by the scripted task, so the verifier can find each call's result in a later request.
func taskCallID(step, index int) string {
	return fmt.Sprintf("task-call-%d-%d", step, index)
}

// taskFixture returns the scripted response to the step-th POST of a task invocation. lists reports whether the measured binary declares the command list schema; a list step needs it.
func taskFixture(protocol string, step int, latency time.Duration, variant taskVariant, lists bool) (string, error) {
	script := variant.script()
	if step < 1 || step > len(script) {
		return "", fmt.Errorf("task has no step %d", step)
	}
	current := script[step-1]
	if current.answer != "" {
		return textResponse(protocol, current.answer)
	}
	var calls []fixtureCall
	for i, call := range current.calls {
		command := taskCommand(call.command, variant.taskLatency(step, i, latency))
		if current.list && i > 0 {
			calls[0].commands = append(calls[0].commands, command)
			continue
		}
		calls = append(calls, fixtureCall{id: taskCallID(step, i), commands: []string{command}})
	}
	return callResponse(protocol, calls, lists)
}

// verifyTaskRequest checks the step-th request of a task. The first carries the task prompt; each later one must keep the previous request as an unchanged prefix and append a result for every call the previous step made. Each command's output marker must appear too, except that a command list may deliver the results of commands that were still running one request later. pending lists those markers: they must all appear in this request, and the returned list names the ones this request still lacks.
func verifyTaskRequest(previous, current []json.RawMessage, step int, script []taskStep, pending []string) ([]string, bool) {
	if step == 1 {
		for _, item := range current {
			if strings.Contains(string(item), taskPrompt) {
				return nil, true
			}
		}
		return nil, false
	}
	if step > len(script) || len(current) <= len(previous) {
		return nil, false
	}
	for i := range previous {
		if string(current[i]) != string(previous[i]) {
			return nil, false
		}
	}
	var added strings.Builder
	for _, item := range current[len(previous):] {
		added.Write(item)
	}
	text := added.String()
	for _, marker := range pending {
		if !strings.Contains(text, marker) {
			return nil, false
		}
	}
	prior := script[step-2]
	var missing []string
	for i, call := range prior.calls {
		id := taskCallID(step-1, i)
		if prior.list {
			id = taskCallID(step-1, 0)
		}
		if !strings.Contains(text, id) {
			return nil, false
		}
		if strings.Contains(text, call.marker) {
			continue
		}
		// The first command of a list finishes first, so its result is always delivered.
		if !prior.list || i == 0 {
			return nil, false
		}
		missing = append(missing, call.marker)
	}
	return missing, true
}

// restoreTaskRepository replaces the working directory with a fresh copy of the fixture, so edits from one sample cannot change the next sample's tool output.
func restoreTaskRepository(directory string) error {
	if err := os.RemoveAll(directory); err != nil {
		return err
	}
	return fs.WalkDir(taskFiles, "testdata/task", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(directory, filepath.FromSlash(strings.TrimPrefix(path, "testdata/task")))
		if entry.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		content, err := taskFiles.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, content, 0600)
	})
}

// taskManifest records what a task batch executed, so batches from different builds or latencies can be checked for the same script before their numbers are compared.
func taskManifest(latency time.Duration, variant taskVariant) (map[string]any, error) {
	var names []string
	err := fs.WalkDir(taskFiles, "testdata/task", func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			names = append(names, path)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	digest := sha256.New()
	for _, name := range names {
		content, err := taskFiles.ReadFile(name)
		if err != nil {
			return nil, err
		}
		_, _ = fmt.Fprintf(digest, "%s\x00%d\x00", name, len(content))
		_, _ = digest.Write(content)
	}
	var steps [][]string
	for index, step := range variant.script() {
		var commands []string
		for i, call := range step.calls {
			commands = append(commands, taskCommand(call.command, variant.taskLatency(index+1, i, latency)))
		}
		steps = append(steps, commands)
	}
	return map[string]any{"prompt": taskPrompt, "fixture_sha256": fmt.Sprintf("%x", digest.Sum(nil)), "tool_latency_ms": latency.Milliseconds(), "expected_posts": len(taskScript), "tool_calls": variant.calls(), "first_step_commands": variant.commands, "first_step_list": variant.list, "steps": steps}, nil
}

// Measured tool durations and the private temporary directory are the model-visible values that change between otherwise identical task samples. Masking both gives a chain that must stay equal across samples and batches of one build. Durations appear as a JSON field in older tool results and as "(exit N, 1.2s)" in command labels. Releases up to v0.1.0 write a space before the unit, and a comparison can run one of them.
var (
	durationField = regexp.MustCompile(`,\\*"duration_ms\\*":[0-9]+`)
	durationLabel = regexp.MustCompile(`\((exit -?[0-9]+), [0-9]+\.[0-9] ?s\)`)
)

// normalizedRequestHash hashes a request after removing everything that legitimately differs between samples (cache key, durations, temporary root path). Two samples of the same task must produce the same hash, so a change means the request chain really changed.
func normalizedRequestHash(body []byte, root string) (string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return "", err
	}
	delete(fields, "prompt_cache_key")
	canonical, err := json.Marshal(fields)
	if err != nil {
		return "", err
	}
	canonical = durationField.ReplaceAll(canonical, nil)
	canonical = durationLabel.ReplaceAll(canonical, []byte("($1)"))
	if root != "" {
		canonical = []byte(strings.ReplaceAll(string(canonical), root, "$ROOT"))
	}
	return fmt.Sprintf("%x", sha256.Sum256(canonical)), nil
}

// calls counts the Bash calls the variant's script makes; a command list is one call.
func (variant taskVariant) calls() int {
	calls := 0
	for _, step := range variant.script() {
		if step.list {
			calls++
			continue
		}
		calls += len(step.calls)
	}
	return calls
}

// toolTime sums the time the invocation waited for tool results: one tool_execution span per call, until its result was delivered, plus tool_wait spans, in which a run whose model answered waits for commands that were still running. Calls run one after another, so the sum is wall time. Only tool_execution spans are counted as calls.
func toolTime(report measure.Report) (*float64, *int) {
	var total int64
	calls := 0
	for _, event := range report.Events {
		if (event.Stage == "tool_execution" || event.Stage == "tool_wait") && event.DurationNS != nil {
			total += *event.DurationNS
			if event.Stage == "tool_execution" {
				calls++
			}
		}
	}
	milliseconds := float64(total) / 1e6
	return &milliseconds, &calls
}

// taskSummary keeps the task metrics that later experiments compare: whole-process time is in the enclosing summary, and these add tool time and request size per POST and in total.
type taskSummary struct {
	Posts               int       `json:"posts"`
	ToolCalls           int       `json:"tool_calls"`
	ToolMedian          float64   `json:"tool_median_ms"`
	ToolP95             float64   `json:"tool_p95_ms"`
	RequestBytesMedian  float64   `json:"request_bytes_median"`
	RequestBytesPerPost []float64 `json:"request_bytes_per_post_median"`
	DroppedEvents       int       `json:"dropped_events"`
	NormalizedChain     string    `json:"normalized_request_sha256"`
}

// summarizeTask uses successful measured samples only; failures keep their raw rows. Each POST position gets its own median, because durations change a few digits between samples.
func summarizeTask(rows []sample, binary int) *taskSummary {
	var tools, totals []float64
	var perPost [][]float64
	report := &taskSummary{}
	for _, row := range rows {
		if row.Binary != binary || row.Warmup || row.Exit != row.ExpectedExit {
			continue
		}
		if row.Metrics != nil {
			report.DroppedEvents += row.Metrics.Dropped
		}
		if row.ToolMS != nil {
			tools = append(tools, *row.ToolMS)
		}
		if row.ToolCalls != nil {
			report.ToolCalls = *row.ToolCalls
		}
		report.Posts, report.NormalizedChain = row.Requests, row.NormalizedHash
		totals = append(totals, float64(row.RequestBytes))
		for i, size := range row.PostBytes {
			if i == len(perPost) {
				perPost = append(perPost, nil)
			}
			perPost[i] = append(perPost[i], float64(size))
		}
	}
	report.ToolMedian, report.ToolP95 = quantiles(tools)
	report.RequestBytesMedian, _ = quantiles(totals)
	for _, sizes := range perPost {
		median, _ := quantiles(sizes)
		report.RequestBytesPerPost = append(report.RequestBytesPerPost, median)
	}
	return report
}

// printTaskSummary writes one line of totals and one of per-POST sizes, so two batches can be compared with a plain diff.
func printTaskSummary(writer io.Writer, report *taskSummary) {
	chain := report.NormalizedChain
	if len(chain) > 12 {
		chain = chain[:12]
	}
	_, _ = fmt.Fprintf(writer, "  task posts=%d tool_calls=%d tool_median_ms=%.3f tool_p95_ms=%.3f request_bytes_median=%.0f dropped_events=%d chain=%s\n", report.Posts, report.ToolCalls, report.ToolMedian, report.ToolP95, report.RequestBytesMedian, report.DroppedEvents, chain)
	sizes := make([]string, len(report.RequestBytesPerPost))
	for i, size := range report.RequestBytesPerPost {
		sizes[i] = fmt.Sprintf("%.0f", size)
	}
	_, _ = fmt.Fprintf(writer, "  task request_bytes_per_post_median=%s\n", strings.Join(sizes, ","))
}
