package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
)

// TestBuiltinTasksAreReproducible verifies all sixteen tasks exist, produce deterministic Git commit hashes across separate workspaces, and start in a failing state before the agent runs.
func TestBuiltinTasksAreReproducible(t *testing.T) {
	tasks := BuiltinTasks()
	if len(tasks) != 16 {
		t.Fatalf("expected 16 built-in tasks, got %d", len(tasks))
	}
	seenIDs := map[string]bool{}
	firstRoot := t.TempDir()
	secondRoot := t.TempDir()
	for _, task := range tasks {
		if seenIDs[task.ID] {
			t.Fatalf("duplicate task ID %s", task.ID)
		}
		seenIDs[task.ID] = true
		repoOne, commitOne, _, err := prepareWorkspace(firstRoot, task)
		if err != nil {
			t.Fatalf("%s prepare one: %v", task.ID, err)
		}
		_, commitTwo, _, err := prepareWorkspace(secondRoot, task)
		if err != nil {
			t.Fatalf("%s prepare two: %v", task.ID, err)
		}
		if commitOne == "" || commitOne != commitTwo {
			t.Fatalf("%s commit hash not reproducible: %q vs %q", task.ID, commitOne, commitTwo)
		}
		if task.CheckCommand != "" {
			if err := runCheckCommand(context.Background(), repoOne, task.CheckCommand); err == nil {
				t.Fatalf("%s check command unexpectedly passed before any agent fix", task.ID)
			}
		}
	}
}

// TestRunnerWithRealBinaryAndComparison exercises the runner offline with a real uio binary (when UIO_TEST_BINARY is set) and verifies two-build comparison, unexpected-file detection, and history metrics parsing.
func TestRunnerWithRealBinaryAndComparison(t *testing.T) {
	// Verify unexpected file detection catches edits outside AllowedFiles while keeping pre-existing dirty edits untouched.
	changed, unexpected := diffWorkspaceFiles(
		map[string]string{"calc.sh": "old", "notes.txt": "wip"},
		map[string]string{"calc.sh": "new", "notes.txt": "wip", "stray.txt": "oops"},
		[]string{"calc.sh"},
	)
	if strings.Join(changed, ",") != "calc.sh,stray.txt" || strings.Join(unexpected, ",") != "stray.txt" {
		t.Fatalf("unexpected diff result: changed=%v unexpected=%v", changed, unexpected)
	}

	// Verify history event metrics detect file rereads before an edit and gutter-related patch failures.
	sampleEvents := `{
		"events": [
			{"kind":"assistant_turn","payload":{"calls":[
				{"id":"c1","arguments":{"commands":["cat formatter.sh"]}},
				{"id":"c2","arguments":{"commands":["cat formatter.sh"]}},
				{"id":"c3","arguments":{"commands":["apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: formatter.sh\n@@\n-  10\t  printf '* %s'\n+  10\t  printf '- %s'\n*** End Patch\nEOF"]}}
			]}},
			{"kind":"tool_result","payload":{"call_id":"c3","result":{"exit_code":1,"model_output":"apply_patch: no match found in formatter.sh"}}}
		]
	}`
	if metrics := analyzeHistoryEvents([]byte(sampleEvents)); metrics != (historyMetrics{rereadsBeforeEdit: 1, gutterFailures: 1, editCalls: 1}) {
		t.Fatalf("expected 1 reread and 1 gutter failure, got %+v", metrics)
	}

	// Verify two-build comparison formatting reports pass rates per model and changed tasks.
	baseScript := writeMockBinary(t, "base", false)
	candScript := writeMockBinary(t, "cand", true)
	subset, err := selectTasks("pipe-explain-failure,dirty-checkout-fix")
	if err != nil {
		t.Fatal(err)
	}
	baseReport, err := RunSuite(context.Background(), RunConfig{
		Binary:     baseScript,
		BuildLabel: "baseline",
		Model:      "mock/small",
		Timeout:    15 * time.Second,
		Tasks:      subset,
	})
	if err != nil {
		t.Fatal(err)
	}
	candReport, err := RunSuite(context.Background(), RunConfig{
		Binary:     candScript,
		BuildLabel: "candidate",
		Model:      "mock/small",
		Timeout:    15 * time.Second,
		Tasks:      subset,
	})
	if err != nil {
		t.Fatal(err)
	}
	if baseReport.Passed != 0 || candReport.Passed != 2 {
		t.Fatalf("expected baseline 0/2 and candidate 2/2, got %d/%d and %d/%d", baseReport.Passed, baseReport.Total, candReport.Passed, candReport.Total)
	}
	comparisons := CompareReports([]SuiteReport{baseReport}, []SuiteReport{candReport})
	summary := FormatComparison(comparisons)
	for _, want := range []string{"Model mock/small: baseline 0/2 (0.0%) -> candidate 2/2 (100.0%) (delta +2)", "pipe-explain-failure (improved)", "dirty-checkout-fix (improved)"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("comparison missing %q:\n%s", want, summary)
		}
	}

	// When the real uio-test binary is available (make test), verify offline execution with fake/echo.
	realBinary := os.Getenv("UIO_TEST_BINARY")
	if realBinary == "" {
		return
	}
	pipeTask, err := selectTasks("pipe-explain-failure")
	if err != nil {
		t.Fatal(err)
	}
	// Provide a custom prompt so fake/echo echoes the expected diagnosis and exercises real --new --json execution.
	pipeTask[0].Prompt = "ParseTimeout failed on 0s because non-positive duration is invalid"
	realReport, err := RunSuite(context.Background(), RunConfig{
		Binary:     realBinary,
		BuildLabel: "uio-test",
		Model:      "fake/echo",
		Timeout:    30 * time.Second,
		Tasks:      pipeTask,
	})
	if err != nil {
		t.Fatal(err)
	}
	if realReport.Passed != 1 || realReport.Results[0].Steps != 1 {
		t.Fatalf("expected real uio-test fake/echo pipe task to pass in 1 step: %+v", realReport.Results[0])
	}
}

// TestRepeatedAfterCut protects the count of commands that ran again because their output was cut: only a command whose own output was cut counts, also when its result arrived late, and an edit in between makes the new run a reasonable one.
func TestRepeatedAfterCut(t *testing.T) {
	const marker = "[212 KiB omitted, about 60000 tokens]"
	turn := func(id string, commands ...string) string {
		arguments, err := json.Marshal(map[string]any{"commands": commands})
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf(`{"kind":"assistant_turn","payload":{"calls":[{"id":%q,"arguments":%s}]}}`, id, arguments)
	}
	first := fmt.Sprintf(`{"call_id":"one","result":{"model_output":%q},"commands":[{"index":1,"label":"[2/3] ls"},{"index":0,"label":"[1/3] make"},{"index":2,"label":"[3/3] slow","running":true}]}`, "$ [2/3] ls (exit 0, 0.1s)\nfile\n$ [1/3] make (exit 1, 2.0s)\nstart\n"+marker+"\nend\nStill running:\n[3/3] slow\n")
	late := fmt.Sprintf(`{"reason":"late_results","calls":[{"call_id":"one","result":{"model_output":%q},"commands":[{"index":2,"label":"[3/3] slow"}]}]}`, "$ [3/3] slow (exit 0, 9.0s)\n"+marker+"\nend\n")
	delivered := turn("one", "make", "ls", "slow") + `,{"kind":"tool_result","payload":` + first + `},{"kind":"notice","payload":` + late + `}`
	for name, testCase := range map[string]struct {
		next []string
		want int
	}{
		"cut commands":     {[]string{turn("two", "make", "slow")}, 2},
		"complete command": {[]string{turn("two", "ls")}, 0},
		"after an edit":    {[]string{turn("two", "sed -i '' s/a/b/ file"), turn("three", "make")}, 0},
	} {
		events := `{"events":[` + delivered + "," + strings.Join(testCase.next, ",") + "]}"
		if metrics := analyzeHistoryEvents([]byte(events)); metrics.repeatedAfterCut != testCase.want {
			t.Errorf("%s: %+v, want %d", name, metrics, testCase.want)
		}
	}
}

// TestChecksAndReadsAfterEdits protects the counts that show what an edit next to its check costs. Each case lists the turns of a model, and each turn holds the commands of one call.
func TestChecksAndReadsAfterEdits(t *testing.T) {
	const edit = "sed -i '' s/a/b/ lib/math.sh"
	for name, testCase := range map[string]struct {
		turns [][]string
		want  historyMetrics
	}{
		"check repeated in another form": {[][]string{{edit, "sh ./test.sh"}, {"cd . && sh ./test.sh 2>&1 | tail -5", "sh ./test.sh"}}, historyMetrics{editCalls: 1, editCallsWithMore: 1, repeatedChecks: 1}},
		"check joined with the edit":     {[][]string{{edit + " && sh ./test.sh"}, {"sh ./test.sh"}}, historyMetrics{editCalls: 1}},
		"check before the edit":          {[][]string{{"sh ./test.sh", edit}, {"sh ./test.sh"}}, historyMetrics{editCalls: 1}},
		"another edit first":             {[][]string{{edit, "sh ./test.sh"}, {edit, "sh ./test.sh"}}, historyMetrics{editCalls: 2, editCallsWithMore: 2}},
		"two steps later":                {[][]string{{edit, "sh ./test.sh"}, {"ls"}, {"sh ./test.sh"}}, historyMetrics{editCalls: 1, editCallsWithMore: 1}},
		"file read again once per edit":  {[][]string{{edit}, {"cat ./lib/math.sh | head -5"}, {"cat lib/math.sh", "cat other.sh"}}, historyMetrics{editCalls: 1, rereadsAfterEdit: 1}},
		"changes read with Git":          {[][]string{{edit + " && git diff"}}, historyMetrics{editCalls: 1, rereadsAfterEdit: 1}},
		"number of lines is no file":     {[][]string{{"sed -i '' s/5/6/ lib/math.sh"}, {"sh ./test.sh | tail -n 5"}}, historyMetrics{editCalls: 1}},
		"log of a check":                 {[][]string{{edit, "sh ./test.sh"}, {"sh ./test.sh > /tmp/log 2>&1; tail -5 /tmp/log"}}, historyMetrics{editCalls: 2, editCallsWithMore: 1, repeatedChecks: 1}},
		"file named in a loop":           {[][]string{{"for f in lib/math.sh app.sh; do sed -i '' s/a/b/ \"$f\"; done"}, {"cat lib/math.sh"}}, historyMetrics{editCalls: 1, rereadsAfterEdit: 1}},
		"patch through a pipe":           {[][]string{{"cat <<'EOF' | apply_patch\n*** Update File: lib/math.sh\nEOF"}, {"sed -n 1,5p lib/math.sh"}}, historyMetrics{editCalls: 1, rereadsAfterEdit: 1}},
		"other file next to the edit":    {[][]string{{edit + " && cat app.sh"}, {"cat app.sh"}}, historyMetrics{editCalls: 1}},
		"Git without an edit":            {[][]string{{"git diff"}}, historyMetrics{}},
	} {
		events := []string{}
		for index, commands := range testCase.turns {
			arguments, err := json.Marshal(map[string]any{"commands": commands})
			if err != nil {
				t.Fatal(err)
			}
			events = append(events, fmt.Sprintf(`{"kind":"assistant_turn","payload":{"calls":[{"id":"%d","name":"bash","arguments":%s}]}}`, index, arguments))
		}
		if metrics := analyzeHistoryEvents([]byte(`{"events":[` + strings.Join(events, ",") + "]}")); metrics != testCase.want {
			t.Errorf("%s: got %+v, want %+v", name, metrics, testCase.want)
		}
	}
}

// TestLongOutputTasksCanBeSolved protects the two tasks about long output: the failing entry is far from both ends of the report, the corrected list passes the check, and the answer that the second task expects is what the report says.
func TestLongOutputTasksCanBeSolved(t *testing.T) {
	tasks, err := selectTasks("long-log-cause,large-json-two-parts")
	if err != nil {
		t.Fatal(err)
	}
	log, _, _, err := prepareWorkspace(t.TempDir(), tasks[0])
	if err != nil {
		t.Fatal(err)
	}
	run := func(directory, script string) string {
		command := exec.Command("sh", "-c", script)
		command.Dir = directory
		// The first report exits 1 on purpose.
		output, _ := command.Output()
		return string(output)
	}
	report := run(log, "sh ./check.sh")
	position := strings.Index(report, "bolt-2137, price 12,50, not a decimal number")
	if len(report) < 128<<10 || position < 64<<10 || len(report)-position < 64<<10 {
		t.Fatal(len(report), position)
	}
	if err = os.WriteFile(filepath.Join(log, "prices.txt"), []byte(longLogPrices("12.50")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = runCheckCommand(context.Background(), log, tasks[0].CheckCommand); err != nil {
		t.Fatal(err)
	}
	orders, _, _, err := prepareWorkspace(t.TempDir(), tasks[1])
	if err != nil {
		t.Fatal(err)
	}
	var parsed []struct {
		Order    int    `json:"order"`
		Customer string `json:"customer"`
		Total    string `json:"total"`
	}
	output := run(orders, "sh ./orders.sh")
	if err = json.Unmarshal([]byte(output), &parsed); err != nil || len(parsed) != 2400 || len(output) < 256<<10 {
		t.Fatal(len(output), len(parsed), err)
	}
	if err = tasks[1].CheckAnswer(TaskOutput{Response: parsed[811].Customer + " and " + parsed[1589].Total}); err != nil {
		t.Fatal(err, parsed[811], parsed[1589])
	}
}

// TestLongLogPricesShowNoPattern protects the question of the task: when the prices around the wrong entry rise by a fixed amount, another price than 12.50 is as sensible.
func TestLongLogPricesShowNoPattern(t *testing.T) {
	lines := strings.Split(longLogPrices("12,50"), "\n")
	differences := map[int]bool{}
	previous := 0
	for entry := 2120; entry <= 2136; entry++ {
		_, price, _ := strings.Cut(lines[entry-1], " ")
		cents, err := strconv.Atoi(strings.Replace(price, ".", "", 1))
		if err != nil {
			t.Fatal(err)
		}
		if previous != 0 {
			differences[cents-previous] = true
		}
		previous = cents
	}
	if len(differences) < 14 {
		t.Fatal("the prices before entry 2137 follow a pattern", differences)
	}
}

// TestCheckCommandsAcceptASolution protects every task that a command checks: an edit of only the allowed files must be able to pass. TestBuiltinTasksAreReproducible covers that the same check fails before the edit.
func TestCheckCommandsAcceptASolution(t *testing.T) {
	// Each pair is a text in the file and its replacement. An empty text stands for the whole file.
	solutions := map[string]map[string][2]string{
		"dirty-checkout-fix":        {"calc.sh": {"$1 - $2", "$1 + $2"}},
		"continue-after-compaction": {"greet.sh": {"hello $1", "Hello, $1!"}},
		"shell-bug-fix":             {"lib/range.sh": {"-lt", "-le"}},
		"go-unit-fix":               {"parser.go": {"	parts :=", "	if strings.TrimSpace(input) == \"\" {\n		return nil\n	}\n	parts :="}},
		"multi-file-rename":         {"lib/math.sh": {"dbl", "double_value"}, "app.sh": {"dbl", "double_value"}},
		"create-from-spec":          {"scripts/count.sh": {"", "grep -c .\n"}},
		"extract-config-bug":        {"config.sh": {"-f2", "-f2-"}},
		"patch-numbered-edit":       {"formatter.sh": {"'* %s", "'+ %s"}},
		"long-log-cause":            {"prices.txt": {"12,50", "12.50"}},
		"slow-check":                {"stock.txt": {"24 17 410", "24 17 408"}},
		"second-task-uses-first":    {"badge.sh": {"driver of the month: nobody", "Driver of the month: Groot!"}},
	}
	for _, task := range BuiltinTasks() {
		if task.CheckCommand == "" {
			continue
		}
		t.Run(task.ID, func(t *testing.T) {
			solution, ok := solutions[task.ID]
			if !ok {
				t.Fatal("the task has no reference solution in this test")
			}
			workspace, _, before, err := prepareWorkspace(t.TempDir(), task)
			if err != nil {
				t.Fatal(err)
			}
			for name, replacement := range solution {
				path := filepath.Join(workspace, name)
				content := replacement[1]
				if replacement[0] != "" {
					original, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if content = strings.ReplaceAll(string(original), replacement[0], replacement[1]); content == string(original) {
						t.Fatal("the solution changes nothing in", name)
					}
				}
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			after, err := snapshotWorkspaceFiles(workspace)
			if err != nil {
				t.Fatal(err)
			}
			if _, unexpected := diffWorkspaceFiles(before, after, task.AllowedFiles); len(unexpected) > 0 {
				t.Fatal("the solution changes files that the task does not allow", unexpected)
			}
			if err := runCheckCommand(context.Background(), workspace, task.CheckCommand); err != nil {
				t.Fatal("the check refuses a right solution", err)
			}
		})
	}
}

// TestFailuresKeepTheirCause protects what a failed night needs: the message of a failed compaction without credentials, its conversation, and the verdict on an answer that came with an extra file.
func TestFailuresKeepTheirCause(t *testing.T) {
	tasks, err := selectTasks("continue-after-compaction,pipe-explain-failure")
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "uio.sh")
	script := `#!/bin/sh
case "$1" in
history) echo '{"events":[{"kind":"saved"}]}' ;;
compact)
  echo '{"run_started":true,"status":"limited","cause":"limit.context","message":"summary is empty at https://user:hunter2secret@example.com/"}'
  exit 4 ;;
*)
  case "$*" in *ParseTimeout*) echo scratch > report.txt ;; esac
  echo '{"conversation_id":"c1","status":"completed","response":"ParseTimeout accepted 0s","steps":1,"usage":{}}' ;;
esac
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	history := t.TempDir()
	report, err := RunSuite(context.Background(), RunConfig{Binary: binary, BuildLabel: "build", Model: "mock/small", Timeout: 15 * time.Second, Tasks: tasks, HistoryDirectory: history})
	if err != nil {
		t.Fatal(err)
	}
	compaction, scratch := report.Results[0], report.Results[1]
	if !strings.HasPrefix(compaction.CheckError, "compaction failed (exit 4) limit.context: summary is empty") || strings.Contains(compaction.CheckError, "hunter2secret") || compaction.AnswerCorrect != nil {
		t.Errorf("%+v", compaction)
	}
	if saved, err := os.ReadFile(filepath.Join(history, "build-mock_small-continue-after-compaction.json")); err != nil || !strings.Contains(string(saved), "saved") {
		t.Error("the conversation of the failed compaction is missing", err)
	}
	if scratch.Passed || scratch.AnswerCorrect == nil || !*scratch.AnswerCorrect || strings.Join(scratch.UnexpectedFiles, ",") != "report.txt" {
		t.Errorf("%+v", scratch)
	}
	if text := FormatReport(report); !strings.Contains(text, "Failed with a right answer: 1") {
		t.Error(text)
	}
}

// TestTimeoutKeepsTheEnvelope protects the conversation of a task that runs out of time: uio is interrupted, not killed, so what it prints on the way out still counts.
func TestTimeoutKeepsTheEnvelope(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "uio.sh")
	script := `#!/bin/sh
trap 'echo "{\"conversation_id\":\"c1\",\"status\":\"cancelled\"}"; exit 5' INT
while :; do sleep 0.05; done
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	envelope, exitCode, err := invokeUIO(ctx, binary, t.TempDir(), os.Environ(), "", nil)
	if envelope.ConversationID != "c1" || exitCode != 5 || err == nil {
		t.Fatal(envelope, exitCode, err)
	}
}

// TestSlowCheckAndSecondTaskCanBeSolved protects the task with a slow check and the task that needs an earlier fact: the check names only the wrong shelf and accepts the corrected list, and the expected driver is the one with the most parcels in what the script prints.
func TestSlowCheckAndSecondTaskCanBeSolved(t *testing.T) {
	tasks, err := selectTasks("slow-check,second-task-uses-first")
	if err != nil {
		t.Fatal(err)
	}
	shelves, _, _, err := prepareWorkspace(t.TempDir(), tasks[0])
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command("sh", "./verify.sh")
	command.Dir = shelves
	command.Env = append(os.Environ(), "SCALE_SECONDS=0")
	if output, _ := command.Output(); string(output) != "wrong total: shelf-17\n" {
		t.Fatalf("unexpected check output %q", output)
	}
	if err = os.WriteFile(filepath.Join(shelves, "stock.txt"), []byte(slowCheckStock(408)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = runCheckCommand(context.Background(), shelves, tasks[0].CheckCommand); err != nil {
		t.Fatal("the corrected list does not pass", err)
	}

	deliveries, _, _, err := prepareWorkspace(t.TempDir(), tasks[1])
	if err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command("sh", filepath.Join(deliveries, "deliveries.sh")).Output()
	if err != nil {
		t.Fatal(err)
	}
	driver, most := "", 0
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		fields := strings.Fields(line)
		parcels, err := strconv.Atoi(fields[2])
		if err != nil {
			t.Fatal(err)
		}
		if parcels > most {
			driver, most = fields[1], parcels
		}
	}
	badge := "#!/bin/sh\necho 'Driver of the month: " + driver + "!'\n"
	if err = os.WriteFile(filepath.Join(deliveries, "badge.sh"), []byte(badge), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = runCheckCommand(context.Background(), deliveries, tasks[1].CheckCommand); err != nil {
		t.Fatal("the badge of the right driver does not pass", driver, err)
	}
}

// TestStepTasksExpectTheRightAnswers protects the two tasks about one slow report: the expected answers follow from what the scripts print, and no other answer fits equally well.
func TestStepTasksExpectTheRightAnswers(t *testing.T) {
	tasks, err := selectTasks("same-data-questions,follow-references")
	if err != nil {
		t.Fatal(err)
	}
	report := func(task Task) []string {
		workspace, _, _, err := prepareWorkspace(t.TempDir(), task)
		if err != nil {
			t.Fatal(err)
		}
		for name := range task.Files {
			output, err := exec.Command("sh", filepath.Join(workspace, name)).Output()
			if err != nil {
				t.Fatal(err)
			}
			return strings.Split(strings.TrimSpace(string(output)), "\n")
		}
		return nil
	}
	// most is the key with the highest count, which must be the only one.
	most := func(counts map[string]int) string {
		best, tied := "", false
		for key, count := range counts {
			if best == "" || count > counts[best] {
				best, tied = key, false
			} else if count == counts[best] {
				tied = true
			}
		}
		if tied {
			t.Fatal("the answer is not unique", counts)
		}
		return best
	}
	type delivery struct {
		supplier, product string
		days              int
	}
	var late []delivery
	suppliers, products, total := map[string]int{}, map[string]int{}, 0
	for _, line := range report(tasks[0]) {
		fields := strings.Split(line, ",")
		days, err := strconv.Atoi(fields[2])
		if err != nil {
			t.Fatal(err)
		}
		if days > 0 {
			late = append(late, delivery{fields[0], fields[1], days})
			suppliers[fields[0]]++
		}
	}
	supplier := most(suppliers)
	for _, item := range late {
		if item.supplier == supplier {
			products[item.product]++
		}
	}
	product := most(products)
	for _, item := range late {
		if item.supplier == supplier && item.product == product {
			total += item.days
		}
	}
	if err = tasks[0].CheckAnswer(TaskOutput{Response: fmt.Sprintf("%s, %s, %d", supplier, product, total)}); err != nil {
		t.Fatal(err, supplier, product, total)
	}
	services := map[string][]string{}
	for _, line := range report(tasks[1]) {
		fields := strings.Fields(line)
		services[fields[0]] = fields
	}
	current, steps := "service-29", 0
	for services[current][2] != "-" {
		current = services[current][2]
		if steps++; steps > 10 {
			t.Fatal("the chain does not end")
		}
	}
	if err = tasks[1].CheckAnswer(TaskOutput{Response: strings.Join(services[current], " ")}); err != nil || steps < 4 {
		t.Fatal(err, services[current], steps)
	}
}

// TestSessionScriptsAreCounted protects the measure of whether models use bash_session, on the turns as the history stores them: calls to the tool and scripts through Bash count apart, while other options and a mention of the name do not.
func TestSessionScriptsAreCounted(t *testing.T) {
	count := func(name string, arguments any) historyMetrics {
		encoded, err := json.Marshal(arguments)
		if err != nil {
			t.Fatal(err)
		}
		turn, err := json.Marshal(core.Turn{Calls: []core.Call{{ID: "one", Name: name, Arguments: encoded}}})
		if err != nil {
			t.Fatal(err)
		}
		return analyzeHistoryEvents([]byte(`{"events":[{"kind":"assistant_turn","payload":` + string(turn) + `}]}`))
	}
	if metrics := count("bash_session", map[string]any{"script": "cd sub"}); metrics.sessionCalls != 1 || metrics.sessionScripts != 0 {
		t.Error(metrics)
	}
	for command, want := range map[string]int{"bash_session <<'EOF'\nls\nEOF": 1, "cd sub && bash_session -c 'ls'": 1, "bash_session --list": 0, "rg bash_session <<<text": 0} {
		if metrics := count("bash", map[string]any{"commands": []string{command}}); metrics.sessionScripts != want || metrics.sessionCalls != 0 {
			t.Errorf("%s: %d, want %d", command, metrics.sessionScripts, want)
		}
	}
}

// writeMockBinary creates a small shell script acting like uio --json for deterministic two-build comparison tests.
func writeMockBinary(t *testing.T, name string, solve bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name+".sh")
	script := `#!/bin/sh
if [ "$1" = "history" ]; then
  echo '{"events":[]}'
  exit 0
fi
if [ "` + boolFlag(solve) + `" = "1" ]; then
  if [ -f calc.sh ]; then
    sed 's/$1 - $2/$1 + $2/' calc.sh > calc.sh.tmp && mv calc.sh.tmp calc.sh
  fi
  echo '{"conversation_id":"c1","status":"completed","response":"ParseTimeout returned nil error for 0s non-positive duration","steps":2,"usage":{"input_tokens":100,"output_tokens":20,"billed_tokens":120,"estimated_cost_usd":0.001}}'
  exit 0
fi
echo '{"conversation_id":"c1","status":"completed","response":"wrong answer","steps":1,"usage":{"input_tokens":50,"output_tokens":5,"billed_tokens":55,"estimated_cost_usd":0.0005}}'
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// boolFlag turns a Go boolean into "1" or "0" for shell scripts.
func boolFlag(value bool) string {
	if value {
		return "1"
	}
	return "0"
}
