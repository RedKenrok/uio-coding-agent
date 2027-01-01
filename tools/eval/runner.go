package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash/bashcall"
)

// RunConfig configures one evaluation run against a single uio binary and model.
type RunConfig struct {
	Binary     string
	BuildLabel string
	Model      string
	ConfigHome string
	Timeout    time.Duration
	Tasks      []Task
	// Settings are KEY=VALUE pairs that every prompt gets through --set.
	Settings []string
	// HistoryDirectory receives the events of every conversation as BUILD-MODEL-TASK.json, because the data directory of a task is removed after it. Empty keeps nothing.
	HistoryDirectory string
}

// TaskResult records the outcome and resource usage of one task run.
type TaskResult struct {
	TaskID     string `json:"task_id"`
	Commit     string `json:"commit"`
	Model      string `json:"model"`
	Build      string `json:"build"`
	Passed     bool   `json:"passed"`
	ExitCode   int    `json:"exit_code"`
	Status     string `json:"status"`
	Cause      string `json:"cause,omitempty"`
	CheckError string `json:"check_error,omitempty"`
	// AnswerCorrect is the verdict on the answer alone, also when files outside the allowed set fail the task. It is nil when the task has no check of the answer, or when the run did not get that far.
	AnswerCorrect       *bool    `json:"answer_correct,omitempty"`
	Steps               int      `json:"steps"`
	InputTokens         *int64   `json:"input_tokens"`
	OutputTokens        *int64   `json:"output_tokens"`
	BilledTokens        *int64   `json:"billed_tokens"`
	CostUSD             *float64 `json:"estimated_cost_usd"`
	ElapsedMS           int64    `json:"elapsed_ms"`
	ChangedFiles        []string `json:"changed_files"`
	UnexpectedFiles     []string `json:"unexpected_files"`
	RereadsBeforeEdit   int      `json:"rereads_before_edit"`
	GutterPatchFailures int      `json:"gutter_patch_failures"`
	// RepeatedAfterCut counts commands that ran again with the same text after their output was cut, without an edit in between.
	RepeatedAfterCut int `json:"repeated_after_cut"`
	// EditCalls counts the calls to bash with a command that edits files. Calls to bash_session are left out, because their scripts run one after another.
	EditCalls int `json:"edit_calls"`
	// EditCallsWithMore counts the edit calls that list another command after the edit. The commands of a call start together, so the later one can read the old files.
	EditCallsWithMore int `json:"edit_calls_with_more"`
	// RepeatedChecks counts the steps that ran a command again which stood after an edit in the step before, without another edit first.
	RepeatedChecks int `json:"repeated_checks"`
	// RereadsAfterEdit counts how often the model read a file, or asked Git for the changes, after it had edited that file.
	RereadsAfterEdit int `json:"rereads_after_edit"`
	// SessionCalls counts the calls to the tool bash_session.
	SessionCalls int `json:"session_calls"`
	// SessionScripts counts the commands of bash that ran a script in bash_session, which no prompt mentions. It shows whether that fallback is still needed.
	SessionScripts int `json:"session_scripts"`
}

// SuiteReport holds every task result for one build and model pair.
type SuiteReport struct {
	Build   string       `json:"build"`
	Binary  string       `json:"binary"`
	Model   string       `json:"model"`
	Passed  int          `json:"passed"`
	Total   int          `json:"total"`
	Results []TaskResult `json:"results"`
}

// ModelComparison compares one model across a baseline build and a candidate build.
type ModelComparison struct {
	Model          string       `json:"model"`
	BaselineBuild  string       `json:"baseline_build"`
	CandidateBuild string       `json:"candidate_build"`
	BaselinePass   int          `json:"baseline_passed"`
	CandidatePass  int          `json:"candidate_passed"`
	Total          int          `json:"total"`
	Changes        []TaskChange `json:"changes"`
}

// TaskChange describes a task whose pass/fail outcome differed between two builds.
type TaskChange struct {
	TaskID          string `json:"task_id"`
	BaselinePassed  bool   `json:"baseline_passed"`
	CandidatePassed bool   `json:"candidate_passed"`
	BaselineStatus  string `json:"baseline_status"`
	CandidateStatus string `json:"candidate_status"`
}

// promptEnvelope decodes the fields of "uio --json" that the runner records.
type promptEnvelope struct {
	ConversationID string          `json:"conversation_id"`
	Status         string          `json:"status"`
	Cause          string          `json:"cause"`
	Message        string          `json:"message"`
	Response       string          `json:"response"`
	Output         json.RawMessage `json:"output"`
	Steps          int             `json:"steps"`
	Usage          struct {
		InputTokens  *int64   `json:"input_tokens"`
		OutputTokens *int64   `json:"output_tokens"`
		BilledTokens *int64   `json:"billed_tokens"`
		CostUSD      *float64 `json:"estimated_cost_usd"`
	} `json:"usage"`
}

// RunSuite executes config.Tasks sequentially against config.Binary and returns the aggregated SuiteReport.
func RunSuite(ctx context.Context, config RunConfig) (SuiteReport, error) {
	if config.Binary == "" {
		return SuiteReport{}, errors.New("binary path is required")
	}
	resolvedBinary, err := resolveBinaryPath(config.Binary)
	if err != nil {
		return SuiteReport{}, err
	}
	config.Binary = resolvedBinary
	if config.Timeout <= 0 {
		config.Timeout = 5 * time.Minute
	}
	label := config.BuildLabel
	if label == "" {
		label = filepath.Base(config.Binary)
	}
	tasks := config.Tasks
	if len(tasks) == 0 {
		tasks = BuiltinTasks()
	}
	report := SuiteReport{
		Build:   label,
		Binary:  config.Binary,
		Model:   config.Model,
		Total:   len(tasks),
		Results: make([]TaskResult, 0, len(tasks)),
	}
	// Run strictly one task at a time so low-memory local servers handle one request stream at a time.
	for _, task := range tasks {
		result, err := runTask(ctx, config, label, task)
		if err != nil {
			return report, err
		}
		if result.Passed {
			report.Passed++
		}
		report.Results = append(report.Results, result)
	}
	return report, nil
}

// runTask prepares an isolated Git workspace and data directory, executes task through uio, inspects history metrics, and checks the result.
func runTask(ctx context.Context, config RunConfig, label string, task Task) (TaskResult, error) {
	tempRoot, err := os.MkdirTemp("", "uio-eval-*")
	if err != nil {
		return TaskResult{}, err
	}
	defer func() { _ = os.RemoveAll(tempRoot) }()

	workspaceRoot := filepath.Join(tempRoot, "work")
	dataDirectory := filepath.Join(tempRoot, "data")
	repository, commitHash, baselineFiles, err := prepareWorkspace(workspaceRoot, task)
	if err != nil {
		return TaskResult{}, err
	}

	result := TaskResult{
		TaskID:          task.ID,
		Commit:          commitHash,
		Model:           config.Model,
		Build:           label,
		ChangedFiles:    []string{},
		UnexpectedFiles: []string{},
	}

	taskCtx, cancel := context.WithTimeout(ctx, config.Timeout)
	defer cancel()

	environment := buildTaskEnvironment(dataDirectory, config.ConfigHome, task.ID)
	started := time.Now()

	arguments := slices.Clone(task.Args)
	for _, setting := range config.Settings {
		arguments = append(arguments, "--set", setting)
	}
	conversationID := ""
	// keepHistory saves the conversation so far and returns its events. A failed setup or compaction needs it most, because nothing else shows the cause.
	keepHistory := func() ([]byte, error) {
		if conversationID == "" {
			return nil, nil
		}
		events := readHistoryEvents(ctx, config.Binary, repository, environment, conversationID)
		if config.HistoryDirectory == "" {
			return events, nil
		}
		return events, saveHistory(config.HistoryDirectory, label, config.Model, task.ID, events)
	}
	if task.SetupPrompt != "" {
		setupArgs := buildPromptArgs(config.Model, "", arguments, false, "")
		setupArgs = append(setupArgs, task.SetupPrompt)
		setupEnvelope, setupCode, setupErr := invokeUIO(taskCtx, config.Binary, repository, environment, "", setupArgs)
		result.Steps += setupEnvelope.Steps
		addUsage(&result, setupEnvelope)
		conversationID = setupEnvelope.ConversationID
		if setupErr != nil || setupCode != 0 || setupEnvelope.ConversationID == "" {
			result.ExitCode = setupCode
			result.Status = setupEnvelope.Status
			result.Cause = setupEnvelope.Cause
			result.ElapsedMS = time.Since(started).Milliseconds()
			result.CheckError = failureText("setup turn", setupCode, setupErr, setupEnvelope)
			_, err := keepHistory()
			return result, err
		}
		if task.CompactAfterSetup {
			compactArgs := []string{"compact", "-c", conversationID, "--json"}
			compactEnvelope, compactCode, compactErr := invokeUIO(taskCtx, config.Binary, repository, environment, "", compactArgs)
			addUsage(&result, compactEnvelope)
			if compactErr != nil || compactCode != 0 {
				result.ExitCode = compactCode
				result.Status = compactEnvelope.Status
				result.Cause = compactEnvelope.Cause
				result.ElapsedMS = time.Since(started).Milliseconds()
				result.CheckError = failureText("compaction", compactCode, compactErr, compactEnvelope)
				_, err := keepHistory()
				return result, err
			}
		}
	}

	mainArgs := buildPromptArgs(config.Model, conversationID, arguments, task.Schema != "", task.Schema)
	mainArgs = append(mainArgs, task.Prompt)
	envelope, exitCode, runErr := invokeUIO(taskCtx, config.Binary, repository, environment, task.Stdin, mainArgs)
	result.ElapsedMS = time.Since(started).Milliseconds()
	result.ExitCode = exitCode
	result.Status = envelope.Status
	result.Cause = envelope.Cause
	result.Steps += envelope.Steps
	addUsage(&result, envelope)
	if envelope.ConversationID != "" {
		conversationID = envelope.ConversationID
	}

	if conversationID != "" {
		events, err := keepHistory()
		if err != nil {
			return result, err
		}
		metrics := analyzeHistoryEvents(events)
		result.RereadsBeforeEdit = metrics.rereadsBeforeEdit
		result.GutterPatchFailures = metrics.gutterFailures
		result.RepeatedAfterCut = metrics.repeatedAfterCut
		result.EditCalls = metrics.editCalls
		result.EditCallsWithMore = metrics.editCallsWithMore
		result.RepeatedChecks = metrics.repeatedChecks
		result.RereadsAfterEdit = metrics.rereadsAfterEdit
		result.SessionCalls = metrics.sessionCalls
		result.SessionScripts = metrics.sessionScripts
	}

	afterFiles, err := snapshotWorkspaceFiles(repository)
	if err != nil {
		return result, err
	}
	result.ChangedFiles, result.UnexpectedFiles = diffWorkspaceFiles(baselineFiles, afterFiles, task.AllowedFiles)

	if runErr != nil && exitCode == 0 {
		result.CheckError = runErr.Error()
		return result, nil
	}
	if exitCode != 0 {
		result.CheckError = fmt.Sprintf("uio exited %d (%s)", exitCode, envelope.Cause)
		return result, nil
	}
	var answerErr error
	if task.CheckAnswer != nil {
		answerErr = task.CheckAnswer(TaskOutput{
			WorkDir:  repository,
			ExitCode: exitCode,
			Status:   envelope.Status,
			Cause:    envelope.Cause,
			Response: envelope.Response,
			Output:   envelope.Output,
		})
		correct := answerErr == nil
		result.AnswerCorrect = &correct
	}
	if len(result.UnexpectedFiles) > 0 {
		result.CheckError = fmt.Sprintf("modified files outside allowed set: %s", strings.Join(result.UnexpectedFiles, ", "))
		return result, nil
	}
	if task.CheckCommand != "" {
		if checkErr := runCheckCommand(taskCtx, repository, task.CheckCommand); checkErr != nil {
			result.CheckError = checkErr.Error()
			return result, nil
		}
	}
	if answerErr != nil {
		result.CheckError = answerErr.Error()
		return result, nil
	}
	result.Passed = true
	return result, nil
}

// failureText describes a step that uio could not finish, with the message uio gave for it. The message can quote a provider, so credentials are removed.
func failureText(step string, exitCode int, err error, envelope promptEnvelope) string {
	text := fmt.Sprintf("%s failed (exit %d)", step, exitCode)
	if envelope.Cause != "" {
		text += " " + envelope.Cause
	}
	if envelope.Message != "" {
		return text + ": " + textutil.Redact(envelope.Message)
	}
	if err != nil {
		return text + ": " + textutil.Redact(err.Error())
	}
	return text
}

// resolveBinaryPath turns a relative binary path into an absolute path so invoking uio from a temporary task directory always finds the binary.
func resolveBinaryPath(binary string) (string, error) {
	if strings.ContainsRune(binary, os.PathSeparator) || strings.HasPrefix(binary, ".") {
		return filepath.Abs(binary)
	}
	return exec.LookPath(binary)
}

// buildTaskEnvironment creates an isolated process environment for one task run, keeping provider credentials while isolating UIO_DATA_DIR and UIO_SHELL_KEY.
func buildTaskEnvironment(dataDirectory, configHome, taskID string) []string {
	filtered := make([]string, 0, len(os.Environ())+4)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "UIO_DATA_DIR=") || strings.HasPrefix(entry, "UIO_SHELL_KEY=") || strings.HasPrefix(entry, "UIO_CONVERSATION=") || strings.HasPrefix(entry, "UIO_PARENT=") {
			continue
		}
		if configHome != "" && strings.HasPrefix(entry, "XDG_CONFIG_HOME=") {
			continue
		}
		filtered = append(filtered, entry)
	}
	filtered = append(filtered, "UIO_DATA_DIR="+dataDirectory, "UIO_SHELL_KEY=eval-"+taskID)
	if configHome != "" {
		filtered = append(filtered, "XDG_CONFIG_HOME="+configHome)
	}
	return filtered
}

// buildPromptArgs builds the uio argument list for a prompt turn, always using --json and --new (or -c when continuing a setup conversation).
func buildPromptArgs(model, conversationID string, extraArgs []string, hasSchema bool, schema string) []string {
	arguments := []string{"--json"}
	if conversationID != "" {
		arguments = append(arguments, "-c", conversationID)
	} else {
		arguments = append(arguments, "--new")
	}
	if !slices.Contains(extraArgs, "--set=tools.enabled=false") {
		arguments = append(arguments, "--trust")
	}
	if model != "" {
		arguments = append(arguments, "--model", model)
	}
	if hasSchema {
		arguments = append(arguments, "--schema", schema)
	}
	arguments = append(arguments, extraArgs...)
	return arguments
}

// invokeUIO runs binary in directory with stdin from /dev/null unless stdinText is nonempty, returning the decoded JSON envelope and process exit code.
func invokeUIO(ctx context.Context, binary, directory string, environment []string, stdinText string, arguments []string) (promptEnvelope, int, error) {
	command := exec.CommandContext(ctx, binary, arguments...)
	// An interrupted uio still records its run and prints the envelope, which names the conversation to save. A kill would lose both.
	command.Cancel = func() error { return command.Process.Signal(os.Interrupt) }
	command.WaitDelay = 10 * time.Second
	command.Dir = directory
	command.Env = environment
	if stdinText != "" {
		command.Stdin = strings.NewReader(stdinText)
	} else {
		nullDevice, err := os.Open(os.DevNull)
		if err != nil {
			return promptEnvelope{}, 1, err
		}
		defer func() { _ = nullDevice.Close() }()
		command.Stdin = nullDevice
	}
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			return promptEnvelope{}, 1, err
		}
	}
	var envelope promptEnvelope
	if len(bytes.TrimSpace(stdout.Bytes())) > 0 {
		if decodeErr := json.Unmarshal(stdout.Bytes(), &envelope); decodeErr != nil && err == nil {
			return envelope, exitCode, fmt.Errorf("decode uio JSON: %w", decodeErr)
		}
	}
	return envelope, exitCode, err
}

// addUsage accumulates token and cost totals from envelope onto result, preserving nil when usage is unreported.
func addUsage(result *TaskResult, envelope promptEnvelope) {
	result.InputTokens = addInt64Ptr(result.InputTokens, envelope.Usage.InputTokens)
	result.OutputTokens = addInt64Ptr(result.OutputTokens, envelope.Usage.OutputTokens)
	result.BilledTokens = addInt64Ptr(result.BilledTokens, envelope.Usage.BilledTokens)
	result.CostUSD = addFloat64Ptr(result.CostUSD, envelope.Usage.CostUSD)
}

// addInt64Ptr adds two optional int64 counters, returning nil only when both are nil.
func addInt64Ptr(total, addition *int64) *int64 {
	if addition == nil {
		return total
	}
	sum := *addition
	if total != nil {
		sum += *total
	}
	return &sum
}

// addFloat64Ptr adds two optional float64 costs, returning nil only when both are nil.
func addFloat64Ptr(total, addition *float64) *float64 {
	if addition == nil {
		return total
	}
	sum := *addition
	if total != nil {
		sum += *total
	}
	return &sum
}

// runCheckCommand runs the task's verification shell command in directory with /dev/null stdin.
func runCheckCommand(ctx context.Context, directory, script string) error {
	command := exec.CommandContext(ctx, "sh", "-c", script)
	command.Dir = directory
	command.Stdin = strings.NewReader("")
	var combined bytes.Buffer
	command.Stdout = &combined
	command.Stderr = &combined
	if err := command.Run(); err != nil {
		output := strings.TrimSpace(combined.String())
		if len(output) > 200 {
			output = output[:200] + "..."
		}
		if output != "" {
			return fmt.Errorf("check failed: %s", output)
		}
		return fmt.Errorf("check failed: %w", err)
	}
	return nil
}

// diffWorkspaceFiles compares baseline and after snapshots and returns sorted lists of all changed files and files changed outside allowedFiles.
func diffWorkspaceFiles(baseline, after map[string]string, allowedFiles []string) ([]string, []string) {
	allowed := map[string]bool{}
	for _, path := range allowedFiles {
		allowed[filepath.ToSlash(path)] = true
	}
	allPaths := map[string]bool{}
	for path := range baseline {
		allPaths[path] = true
	}
	for path := range after {
		allPaths[path] = true
	}
	changed := []string{}
	unexpected := []string{}
	for path := range allPaths {
		beforeContent, hadBefore := baseline[path]
		afterContent, hasAfter := after[path]
		if hadBefore == hasAfter && beforeContent == afterContent {
			continue
		}
		changed = append(changed, path)
		if !allowed[path] {
			unexpected = append(unexpected, path)
		}
	}
	sort.Strings(changed)
	sort.Strings(unexpected)
	return changed, unexpected
}

// historyMetrics counts the habits of a model that cost extra requests.
type historyMetrics struct {
	// rereadsBeforeEdit counts how often the model read the same file again before it edited that file.
	rereadsBeforeEdit int
	// gutterFailures counts apply_patch commands that failed on a pasted line-number gutter.
	gutterFailures int
	// repeatedAfterCut counts commands that ran again with the same text after their output was cut. A command that runs again after an edit does not count, because its output can be new.
	repeatedAfterCut int
	// editCalls counts calls to bash with a command that edits files.
	editCalls int
	// editCallsWithMore counts the edit calls that list another command after the edit.
	editCallsWithMore int
	// repeatedChecks counts the steps that ran a command again which stood after an edit in the step before. It counts a step once, and only up to the first edit of that step, because a check after a new edit is a reasonable one. The first edit can also have been wrong, so the count is an upper limit for the steps that were lost.
	repeatedChecks int
	// rereadsAfterEdit counts how often the model read a file, or asked Git for the changes, after it had edited that file. Each edit counts once for a file.
	rereadsAfterEdit int
	// sessionCalls counts calls to the tool bash_session.
	sessionCalls int
	// sessionScripts counts commands of bash that ran a script in bash_session.
	sessionScripts int
}

// saveHistory writes the events of one conversation to directory, readable only by the user, because they hold whole prompts and outputs.
func saveHistory(directory, label, model, taskID string, events []byte) error {
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	name := strings.NewReplacer("/", "_", ":", "_").Replace(label + "-" + model + "-" + taskID + ".json")
	return os.WriteFile(filepath.Join(directory, name), events, 0o600)
}

// readHistoryEvents returns the output of "uio history --events -c ID --json", or nothing when the history cannot be read.
func readHistoryEvents(ctx context.Context, binary, directory string, environment []string, conversationID string) []byte {
	command := exec.CommandContext(ctx, binary, "history", "--events", "-c", conversationID, "--json")
	command.Dir = directory
	command.Env = environment
	var stdout bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = io.Discard
	if err := command.Run(); err != nil {
		return nil
	}
	return stdout.Bytes()
}

// fileReaders are the programs that print a file whose path is their last argument.
var fileReaders = []string{"cat", "nl", "head", "tail", "sed"}

// readTarget returns the file that a program prints, or nothing when it prints no file. A file that only other programs search or test does not count.
func readTarget(program bashcall.Program) string {
	if len(program.Words) < 2 || program.Edits() || !slices.Contains(fileReaders, program.Words[0]) {
		return ""
	}
	name := program.Words[0]
	paths := []string{}
	hasScript := name != "sed"
	for index := 1; index < len(program.Words); index++ {
		word := program.Words[index]
		switch {
		case (name == "head" || name == "tail") && (word == "-n" || word == "-c"):
			index++
		case name == "sed" && (word == "-e" || word == "-f"):
			hasScript = true
			index++
		case strings.HasPrefix(word, "-"):
		case !hasScript:
			hasScript = true
		default:
			paths = append(paths, word)
		}
	}
	if len(paths) == 0 {
		return ""
	}
	return strings.TrimPrefix(paths[len(paths)-1], "./")
}

// temporaryPrefixes start the paths of files that are not part of the work, such as the log of a check.
var temporaryPrefixes = []string{"/tmp/", "/private/tmp/", "$TMPDIR", "${TMPDIR"}

// changesWork reports whether a program edits files that are part of the work. A program that only sends its output to a temporary file does not.
func changesWork(program bashcall.Program) bool {
	program.Outputs = slices.DeleteFunc(slices.Clone(program.Outputs), func(output string) bool {
		return slices.ContainsFunc(temporaryPrefixes, func(prefix string) bool { return strings.HasPrefix(output, prefix) })
	})
	return program.Edits()
}

// editText returns the text of a command in which the names of edited files are looked up. It covers the whole command, because the name can stand in another program of the same pipe or loop. Programs that only print a file are left out, so that a file read next to the edit does not count as edited.
func editText(programs []bashcall.Program) string {
	var builder strings.Builder
	for _, program := range programs {
		if readTarget(program) == "" {
			builder.WriteString(strings.Join(slices.Concat(program.Words, program.Outputs), " ") + "\n" + program.Input)
		}
	}
	return builder.String()
}

// showsChanges reports whether a program prints the changes in the working tree.
func showsChanges(program bashcall.Program) bool {
	return len(program.Words) > 1 && program.Words[0] == "git" && slices.Contains(program.Words[1:], "diff")
}

// preparations are the programs that come before the one that a command is about.
var preparations = []string{"cd", "echo", "printf", "set", "export", "sleep", "true"}

// checkName returns the first program of a command that does more than prepare, with its arguments, or nothing when there is none. Two commands with the same name make the same check, also when they shorten its output in another way.
func checkName(programs []bashcall.Program) string {
	for _, program := range programs {
		if len(program.Words) > 0 && !slices.Contains(preparations, program.Words[0]) {
			return strings.Join(program.Words, " ")
		}
	}
	return ""
}

// gutterLinePattern matches pasted cat -n or nl -ba line-number gutters inside a patch hunk (for example "   12\tcode" or "  12  code").
var gutterLinePattern = regexp.MustCompile(`(?m)^[ +-]?\s*\d+(?:\t|\s{2,})\S`)

// cutPattern matches the marker that replaces the middle of a cut output.
var cutPattern = regexp.MustCompile(`(?m)^\[\S+ \S+ omitted, about \d+ tokens`)

// sessionPattern matches a command that calls bash_session with a script.
var sessionPattern = regexp.MustCompile(`(?m)(?:^|[;&|]\s*)bash_session\s+(?:<<|-c)`)

// deliveredResult is the part of a tool_result payload, or of one call in a late_results notice, that the metrics need.
type deliveredResult struct {
	CallID string `json:"call_id"`
	Result struct {
		ExitCode    int    `json:"exit_code"`
		Output      string `json:"output"`
		ModelOutput string `json:"model_output"`
	} `json:"result"`
	Commands []struct {
		Index   int    `json:"index"`
		Label   string `json:"label"`
		Running bool   `json:"running"`
	} `json:"commands"`
}

// cutCommands returns the positions, in the call, of the delivered commands whose output was cut. The excerpts stand one after another in the order of Commands, each below its label.
func (delivered deliveredResult) cutCommands() []int {
	var positions []int
	rest := delivered.Result.ModelOutput
	for index, command := range delivered.Commands {
		if command.Running {
			break
		}
		_, excerpt, found := strings.Cut(rest, "$ "+command.Label+" (")
		if !found {
			break
		}
		rest = excerpt
		if next := index + 1; next < len(delivered.Commands) && !delivered.Commands[next].Running {
			excerpt, _, _ = strings.Cut(excerpt, "\n$ "+delivered.Commands[next].Label+" (")
		}
		if cutPattern.MatchString(excerpt) {
			positions = append(positions, command.Index)
		}
	}
	return positions
}

// analyzeHistoryEvents parses the JSON output of "uio history --events --json" and counts the habits in it.
func analyzeHistoryEvents(eventsJSON []byte) historyMetrics {
	var parsed struct {
		Events []struct {
			Kind    string          `json:"kind"`
			Payload json.RawMessage `json:"payload"`
		} `json:"events"`
	}
	metrics := historyMetrics{}
	if err := json.Unmarshal(eventsJSON, &parsed); err != nil {
		return metrics
	}
	readCountByFile := map[string]int{}
	commandsByCall := map[string][]string{}
	cutTexts := map[string]bool{}
	recordCuts := func(delivered deliveredResult) {
		commands := commandsByCall[delivered.CallID]
		for _, position := range delivered.cutCommands() {
			if position < len(commands) {
				cutTexts[strings.TrimSpace(commands[position])] = true
			}
		}
	}
	pendingPatchWithGutter := map[string]bool{}
	// editTexts are the texts of all edits so far, and editsSeen is the number of them that a file had when the model last read it again.
	editTexts := []string{}
	editsSeen := map[string]int{}
	checksAfterEdit := map[string]bool{}
	for _, event := range parsed.Events {
		switch event.Kind {
		case "assistant_turn":
			var turn struct {
				Calls []core.Call `json:"calls"`
			}
			if err := json.Unmarshal(event.Payload, &turn); err != nil {
				continue
			}
			previousChecks := checksAfterEdit
			checksAfterEdit = map[string]bool{}
			editedInTurn, repeatedCheck := false, false
			for _, call := range turn.Calls {
				editedInCall, hasMore := false, false
				commands := bashcall.Commands(call)
				inSession := bashcall.IsSessionTool(call.Name)
				if inSession && len(commands) > 0 {
					metrics.sessionCalls++
				}
				commandsByCall[call.ID] = commands
				for _, commandText := range commands {
					trimmed := strings.TrimSpace(commandText)
					if !inSession && sessionPattern.MatchString(trimmed) {
						metrics.sessionScripts++
					}
					if cutTexts[trimmed] {
						metrics.repeatedAfterCut++
					}
					programs := bashcall.Programs(trimmed)
					check := checkName(programs)
					if editedInCall {
						hasMore = true
						if check != "" {
							checksAfterEdit[check] = true
						}
					}
					for _, program := range programs {
						if program.Edits() && !inSession {
							// The scripts of a session run one after another, so nothing can read the old files there.
							editedInCall = true
						}
						if changesWork(program) {
							clear(cutTexts)
							editedInTurn = true
							text := editText(programs)
							editTexts = append(editTexts, text)
							for filePath, reads := range readCountByFile {
								if reads > 1 && strings.Contains(text, filePath) {
									metrics.rereadsBeforeEdit += reads - 1
									readCountByFile[filePath] = 1
								}
							}
							if (strings.Contains(text, "apply_patch") || strings.Contains(text, "applypatch")) && gutterLinePattern.MatchString(text) {
								pendingPatchWithGutter[call.ID] = true
							}
							continue
						}
						target := readTarget(program)
						if target != "" {
							readCountByFile[target]++
						}
						if target == "" && !showsChanges(program) {
							continue
						}
						if slices.ContainsFunc(editTexts[editsSeen[target]:], func(text string) bool { return strings.Contains(text, target) }) {
							metrics.rereadsAfterEdit++
						}
						editsSeen[target] = len(editTexts)
					}
					if !editedInTurn && previousChecks[check] {
						repeatedCheck = true
					}
				}
				if editedInCall {
					metrics.editCalls++
				}
				if hasMore {
					metrics.editCallsWithMore++
				}
			}
			if repeatedCheck {
				metrics.repeatedChecks++
			}
		case "tool_result":
			var result deliveredResult
			if err := json.Unmarshal(event.Payload, &result); err != nil {
				continue
			}
			recordCuts(result)
			if result.Result.ExitCode != 0 && pendingPatchWithGutter[result.CallID] {
				// Builds that still store the full capture put the text in output as well, and a comparison can run one of them.
				text := result.Result.ModelOutput + result.Result.Output
				if strings.Contains(text, "no match") || strings.Contains(text, "could not find") || strings.Contains(text, "did not match") || strings.Contains(text, "failed") {
					metrics.gutterFailures++
				}
			}
		case "notice":
			// Commands that outlived the wait of their call are delivered in a notice.
			var late struct {
				Calls []deliveredResult `json:"calls"`
			}
			if err := json.Unmarshal(event.Payload, &late); err != nil {
				continue
			}
			for _, result := range late.Calls {
				recordCuts(result)
			}
		}
	}
	return metrics
}

// CompareReports compares matching models across baseline and candidate suite reports and returns per-model pass rates and changed task results.
func CompareReports(baseline, candidate []SuiteReport) []ModelComparison {
	candidateByModel := map[string]SuiteReport{}
	for _, report := range candidate {
		candidateByModel[report.Model] = report
	}
	comparisons := make([]ModelComparison, 0, len(baseline))
	for _, baseReport := range baseline {
		candReport, ok := candidateByModel[baseReport.Model]
		if !ok {
			continue
		}
		candByTask := map[string]TaskResult{}
		for _, taskResult := range candReport.Results {
			candByTask[taskResult.TaskID] = taskResult
		}
		comparison := ModelComparison{
			Model:          baseReport.Model,
			BaselineBuild:  baseReport.Build,
			CandidateBuild: candReport.Build,
			BaselinePass:   baseReport.Passed,
			CandidatePass:  candReport.Passed,
			Total:          baseReport.Total,
			Changes:        []TaskChange{},
		}
		for _, baseResult := range baseReport.Results {
			candResult, exists := candByTask[baseResult.TaskID]
			if !exists {
				continue
			}
			if baseResult.Passed != candResult.Passed {
				comparison.Changes = append(comparison.Changes, TaskChange{
					TaskID:          baseResult.TaskID,
					BaselinePassed:  baseResult.Passed,
					CandidatePassed: candResult.Passed,
					BaselineStatus:  outcomeLabel(baseResult),
					CandidateStatus: outcomeLabel(candResult),
				})
			}
		}
		comparisons = append(comparisons, comparison)
	}
	return comparisons
}

// outcomeLabel formats a compact pass/fail summary for one task result.
func outcomeLabel(result TaskResult) string {
	if result.Passed {
		return "PASS"
	}
	if result.Cause != "" {
		return "FAIL (" + result.Cause + ")"
	}
	if result.CheckError != "" {
		return "FAIL (" + result.CheckError + ")"
	}
	return "FAIL"
}

// FormatReport renders one SuiteReport as a readable plain-text summary table.
func FormatReport(report SuiteReport) string {
	var builder strings.Builder
	rate := 0.0
	if report.Total > 0 {
		rate = 100.0 * float64(report.Passed) / float64(report.Total)
	}
	fmt.Fprintf(&builder, "Build: %s  Model: %s  Pass rate: %d/%d (%.1f%%)\n", report.Build, report.Model, report.Passed, report.Total, rate)
	rightAnswers := 0
	builder.WriteString("Task                       Result  Steps  Billed  Cost      Time    Outside  Rereads  GutterFail  Repeats  Sessions  Fallback\n")
	for _, taskResult := range report.Results {
		verdict := "FAIL"
		if taskResult.Passed {
			verdict = "PASS"
		} else if taskResult.AnswerCorrect != nil && *taskResult.AnswerCorrect {
			rightAnswers++
		}
		billed := "-"
		if taskResult.BilledTokens != nil {
			billed = fmt.Sprint(*taskResult.BilledTokens)
		}
		cost := "-"
		if taskResult.CostUSD != nil {
			cost = fmt.Sprintf("$%.4f", *taskResult.CostUSD)
		}
		fmt.Fprintf(&builder, "%-26s %-6s  %-5d  %-6s  %-8s  %-6s  %-7d  %-7d  %-10d  %-7d  %-8d  %d\n",
			taskResult.TaskID, verdict, taskResult.Steps, billed, cost,
			fmt.Sprintf("%.1fs", float64(taskResult.ElapsedMS)/1000.0),
			len(taskResult.UnexpectedFiles), taskResult.RereadsBeforeEdit, taskResult.GutterPatchFailures, taskResult.RepeatedAfterCut, taskResult.SessionCalls, taskResult.SessionScripts)
	}
	editCalls, withMore, repeatedChecks, rereads := 0, 0, 0, 0
	for _, taskResult := range report.Results {
		editCalls += taskResult.EditCalls
		withMore += taskResult.EditCallsWithMore
		repeatedChecks += taskResult.RepeatedChecks
		rereads += taskResult.RereadsAfterEdit
	}
	if editCalls > 0 || rereads > 0 {
		fmt.Fprintf(&builder, "Calls with an edit: %d. With another command after the edit: %d. Steps that repeated such a command: %d. Files read again after an edit: %d\n", editCalls, withMore, repeatedChecks, rereads)
	}
	if rightAnswers > 0 {
		fmt.Fprintf(&builder, "Failed with a right answer: %d\n", rightAnswers)
	}
	return builder.String()
}

// FormatComparison renders two-build comparison results, showing pass rate per model and every task whose outcome changed.
func FormatComparison(comparisons []ModelComparison) string {
	var builder strings.Builder
	builder.WriteString("Build comparison:\n")
	for _, comparison := range comparisons {
		baseRate, candRate := 0.0, 0.0
		if comparison.Total > 0 {
			baseRate = 100.0 * float64(comparison.BaselinePass) / float64(comparison.Total)
			candRate = 100.0 * float64(comparison.CandidatePass) / float64(comparison.Total)
		}
		delta := comparison.CandidatePass - comparison.BaselinePass
		fmt.Fprintf(&builder, "  Model %s: %s %d/%d (%.1f%%) -> %s %d/%d (%.1f%%) (delta %+d)\n",
			comparison.Model,
			comparison.BaselineBuild, comparison.BaselinePass, comparison.Total, baseRate,
			comparison.CandidateBuild, comparison.CandidatePass, comparison.Total, candRate,
			delta)
		if len(comparison.Changes) == 0 {
			builder.WriteString("    No task results changed.\n")
			continue
		}
		for _, change := range comparison.Changes {
			direction := "improved"
			if change.BaselinePassed && !change.CandidatePassed {
				direction = "regressed"
			}
			fmt.Fprintf(&builder, "    %s (%s): %s -> %s\n", change.TaskID, direction, change.BaselineStatus, change.CandidateStatus)
		}
	}
	return builder.String()
}
