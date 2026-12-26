package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash"
)

// checkCallID names the call that a check command runs under. A check answers no model call, but the Bash tool runs every command as part of a call, and the ID shows up in the command's UIO_PARENT.
const checkCallID = "check"

// hookCallID names the call that a hook command runs under, for the same reason as checkCallID.
const hookCallID = "hook"

// Hook names, as the settings and every report name them.
const (
	hookAfterEdit = "after_edit"
	hookAfterRun  = "after_run"
)

// maxHookPaths bounds the changed paths a hook receives, so a run that rewrote a whole tree cannot make the input unbounded; paths_truncated tells the hook that the list is incomplete.
const maxHookPaths = 1000

// checkRunner runs the project checks (checks.commands) and the hooks (hooks.after_edit and hooks.after_run) of one primary run. The after_edit hooks run before the checks, because a formatter must have run before a check that reads its output.
type checkRunner struct {
	results  []core.CheckResult
	commands []string
	timeout  int
	attempts int
	tool     core.Tool
	// afterEdit and afterRun are the hook commands; hookTimeout is hooks.timeout_seconds. userAfterEdit and userAfterRun mark hooks from user settings (or flags), which run outside the shell sandbox with the user's normal permissions.
	afterEdit     []string
	afterRun      []string
	userAfterEdit bool
	userAfterRun  bool
	hookTimeout   int
	// hookResults holds one result per after_edit hook, followed by the after_run hooks once they ran.
	hookResults []core.CheckResult
	// temporary is the sandbox's temporary folder, where each hook's input is written; empty falls back to the user's temp directory for unsandboxed user hooks.
	temporary string
	// hookBase is the tree that the next edit batch is compared with: empty until the first after_edit hooks ran, then the tree they left behind.
	hookBase string
	// hookFailed is set while the last after_edit attempt failed, so the hooks run again after the model's fix, even when the fix left the files unchanged.
	hookFailed bool
	// afterEditTool runs after_edit hooks (unsandboxed for user hooks, sandboxed for project hooks).
	afterEditTool core.Tool
	// readOnly runs after_run hooks (unsandboxed for user hooks, read-only sandbox for project hooks); nil without after_run hooks.
	readOnly core.Tool
	// tracker holds the run's first file snapshot, which tells whether the run changed files; nil without Git.
	tracker      *fileTracker
	presentation *output.Presentation
	// failures counts the failed checks of this run, so the progress line can say whether the model gets another attempt.
	failures int
	// lines are the progress lines of the last checks, held back until the answer they checked has been shown, so the output reads in the order things happened.
	lines []checkLine
	// ran is set once check runs a command, which tells a run without changes apart from one whose checks passed.
	ran bool
	// ended is set once the model gets no further attempt: while the checks run after a limit stopped the run, and while the after_run hooks run.
	ended bool
	// limitReport is the result of the checks after a limit, which the JSON envelope reports; nil when none ran.
	limitReport *core.CheckReport
	// finished receives each check's and hook's outcome as it is known, for --json-stream; nil reports nothing.
	finished func(core.CheckResult)
}

// checkLine is one progress line of a check and its role.
type checkLine struct {
	role output.Role
	text string
}

// report writes the held-back progress lines. It is safe on a nil runner, which a run without checks has.
func (runner *checkRunner) report() {
	if runner == nil {
		return
	}
	for _, line := range runner.lines {
		_ = runner.presentation.Line(line.role, line.text)
	}
	runner.lines = nil
}

// isUserHook reports whether key ("hooks.after_edit" or "hooks.after_run") comes from the user's own configuration or a command-line flag, also one that started the conversation, rather than a project settings file.
func isUserHook(loaded config.Loaded, key string) bool {
	origin := loaded.EffectiveOrigin(strings.Split(key, ".")).Kind
	return origin == "user_config" || origin == "flag" || origin == "conversation_start"
}

// newChecker returns the run's check runner, or nil when the run has no checks and no hooks to run. A subagent runs none: its changes are part of the primary run, whose checks and hooks cover them. A run without tools changes no files. Hooks from user settings run outside the shell sandbox with the user's normal permissions (even when the sandbox is off); hooks from a project settings file require an enforced sandbox and are skipped with a warning without one.
func newChecker(dependencies Dependencies, loaded config.Loaded, tool core.Tool, tracker *fileTracker, shell *bash.Sandbox) *checkRunner {
	settings := loaded.Settings
	if dependencies.Parent != nil || !settings.Tools.Enabled {
		return nil
	}
	afterEdit, afterRun := settings.Hooks.AfterEdit, settings.Hooks.AfterRun
	userAfterEdit := isUserHook(loaded, "hooks.after_edit")
	userAfterRun := isUserHook(loaded, "hooks.after_run")
	sandboxReady := shell != nil && shell.Problem == ""
	skippedProject := false
	if !sandboxReady {
		if len(afterEdit) > 0 && !userAfterEdit {
			afterEdit = nil
			skippedProject = true
		}
		if len(afterRun) > 0 && !userAfterRun {
			afterRun = nil
			skippedProject = true
		}
	}
	if skippedProject {
		_ = dependencies.Presentation.Line(output.Warning, "uio: hooks did not run: they need the shell sandbox (sandbox.enabled = true) to work here")
	}
	if len(settings.Checks.Commands)+len(afterEdit)+len(afterRun) == 0 {
		return nil
	}
	results := make([]core.CheckResult, len(settings.Checks.Commands))
	for index, command := range settings.Checks.Commands {
		results[index] = core.CheckResult{Command: textutil.Redact(command), Status: "skipped"}
	}
	runner := &checkRunner{results: results, commands: settings.Checks.Commands, timeout: settings.Checks.TimeoutSeconds, attempts: settings.Checks.Attempts, tool: tool, afterEditTool: tool, tracker: tracker, presentation: dependencies.Presentation,
		afterEdit: afterEdit, afterRun: afterRun, userAfterEdit: userAfterEdit, userAfterRun: userAfterRun, hookTimeout: settings.Hooks.TimeoutSeconds}
	if shell != nil {
		runner.temporary = shell.Policy.Temporary
	}
	for _, command := range afterEdit {
		runner.hookResults = append(runner.hookResults, core.CheckResult{Hook: hookAfterEdit, Command: textutil.Redact(command), Status: "skipped"})
	}
	return runner
}

// checksAfterAnswers reports whether the runner has anything to run after a final answer: checks or after_edit hooks.
func (runner *checkRunner) checksAfterAnswers() bool {
	return len(runner.commands)+len(runner.afterEdit) > 0
}

// hookList returns the results of the hooks that ran. It is safe on a nil runner, and it returns an empty list rather than nil, because the JSON result always holds an array.
func (runner *checkRunner) hookList() []core.CheckResult {
	if runner == nil {
		return []core.CheckResult{}
	}
	var ran []core.CheckResult
	for _, result := range runner.hookResults {
		if result.Attempts > 0 {
			ran = append(ran, result)
		}
	}
	if ran == nil {
		return []core.CheckResult{}
	}
	return ran
}

// check runs every check in order once the run has changed files, and stops at the first that fails. After a failure the checks always run again, because the model was asked to fix what failed, even when its fix left the files as they were before the run.
func (runner *checkRunner) check(ctx context.Context, run core.Run, calledTools bool) (*core.CheckFailure, error) {
	tree, known := runner.tree(ctx)
	changed := calledTools
	if known {
		changed = tree != runner.tracker.before.Tree
	}
	if runner.failures == 0 && !changed {
		return nil, nil
	}
	runner.ran = true
	if failure, err := runner.editHooks(ctx, run, tree, known); err != nil || failure != nil {
		return failure, err
	}
	for index, command := range runner.commands {
		failure, err := runner.runOne(ctx, run, checkCommand{command: command, script: command, timeout: runner.timeout, tool: runner.tool}, &runner.results[index])
		if err != nil || failure != nil {
			return failure, err
		}
	}
	return nil, nil
}

// editHooks runs the after_edit hooks once for each edit batch: the changes since the tree the previous hooks left behind, or since the run's first snapshot. A formatter's own changes therefore never start another batch, but a later model edit does. Without a snapshot uio cannot see a batch, so the hooks run every time the checks would.
func (runner *checkRunner) editHooks(ctx context.Context, run core.Run, tree string, known bool) (*core.CheckFailure, error) {
	if len(runner.afterEdit) == 0 {
		return nil, nil
	}
	input := hookInput{Version: 1, Event: hookAfterEdit, Run: run.ID, Conversation: run.Conversation}
	if known {
		base := runner.hookBase
		if base == "" {
			base = runner.tracker.before.Tree
		}
		if tree == base && !runner.hookFailed {
			return nil, nil
		}
		input.Root = runner.tracker.snapshots.ProjectRoot()
		input.Paths, input.Truncated = runner.changedPaths(ctx, base, tree)
	}
	path, remove, err := runner.writeInput(input)
	if err != nil {
		return nil, err
	}
	defer remove()
	for index, command := range runner.afterEdit {
		failure, err := runner.runOne(ctx, run, checkCommand{hook: hookAfterEdit, command: command, script: hookScript(command, path), timeout: runner.hookTimeout, tool: runner.afterEditTool}, &runner.hookResults[index])
		if err != nil || failure != nil {
			runner.hookFailed = failure != nil
			return failure, err
		}
	}
	runner.hookFailed = false
	if after, ok := runner.tree(ctx); ok {
		runner.hookBase = after
	}
	return nil, nil
}

// afterRunHooks runs each after_run hook once the run's ending is known. They only observe: their sandbox blocks project writes, and a failure is a warning that never changes how the run ended. Each hook runs even when an earlier one failed, because they do not depend on each other.
func (runner *checkRunner) afterRunHooks(ctx context.Context, run core.Run, ending core.Ending) {
	runner.ended = true
	input := hookInput{Version: 1, Event: hookAfterRun, Run: run.ID, Conversation: run.Conversation, Status: string(ending.Status), Cause: string(ending.Cause)}
	if tree, known := runner.tree(ctx); known {
		input.Root = runner.tracker.snapshots.ProjectRoot()
		input.Paths, input.Truncated = runner.changedPaths(ctx, runner.tracker.before.Tree, tree)
	} else if runner.tracker != nil && !runner.tracker.started.Load() {
		input.Paths = []string{}
		if root, err := sandbox.ProjectRoot(run.WorkDir); err == nil {
			input.Root = root
		}
	}
	path, remove, err := runner.writeInput(input)
	if err != nil {
		runner.lines = append(runner.lines, checkLine{output.Warning, "uio: the after_run hooks did not run: " + err.Error()})
		return
	}
	defer remove()
	for _, command := range runner.afterRun {
		runner.hookResults = append(runner.hookResults, core.CheckResult{Hook: hookAfterRun, Command: textutil.Redact(command), Status: "skipped"})
		record := &runner.hookResults[len(runner.hookResults)-1]
		if _, err := runner.runOne(ctx, run, checkCommand{hook: hookAfterRun, command: command, script: hookScript(command, path), timeout: runner.hookTimeout, tool: runner.readOnly}, record); err != nil {
			if ctx.Err() != nil {
				return
			}
			runner.lines = append(runner.lines, checkLine{output.Warning, "uio: " + err.Error()})
		}
	}
}

// hookInput is the JSON object a hook reads on stdin. It holds no prompt, model output or secret, only what a hook needs to find its work. Root and Paths are omitted or null when uio has no snapshot to compare; Status and Cause only belong to after_run.
type hookInput struct {
	Version      int    `json:"version"`
	Event        string `json:"event"`
	Run          string `json:"run_id"`
	Conversation string `json:"conversation_id"`
	// Root is the project root the paths are relative to, which can be above the folder the hook runs in.
	Root      string   `json:"project_root,omitempty"`
	Paths     []string `json:"paths"`
	Truncated bool     `json:"paths_truncated"`
	Status    string   `json:"status,omitempty"`
	Cause     string   `json:"cause,omitempty"`
}

// changedPaths lists the paths that differ between two trees, at most maxHookPaths of them, and whether more were left out. A failed comparison gives nil, which the hook reads as unknown.
func (runner *checkRunner) changedPaths(ctx context.Context, before, after string) ([]string, bool) {
	if before == after {
		return []string{}, false
	}
	changes, err := runner.tracker.snapshots.Changes(ctx, before, after)
	if err != nil {
		return nil, false
	}
	paths := []string{}
	for _, change := range changes {
		if len(paths) == maxHookPaths {
			return paths, true
		}
		paths = append(paths, change.Path)
	}
	return paths, false
}

// writeInput writes a hook's input to a private file in the sandbox's temporary folder, which the hook's shell reads as stdin, and returns the cleanup that removes it.
func (runner *checkRunner) writeInput(input hookInput) (string, func(), error) {
	data, err := json.Marshal(input)
	if err != nil {
		return "", nil, err
	}
	inputFile, err := os.CreateTemp(runner.temporary, "uio-hook-*.json")
	if err != nil {
		return "", nil, fmt.Errorf("the hook input could not be written: %w", err)
	}
	_, err = inputFile.Write(append(data, '\n'))
	if closeErr := inputFile.Close(); err == nil {
		err = closeErr
	}
	remove := func() { _ = os.Remove(inputFile.Name()) }
	if err != nil {
		remove()
		return "", nil, fmt.Errorf("the hook input could not be written: %w", err)
	}
	return inputFile.Name(), remove, nil
}

// hookScript runs a hook command with its input file as stdin. The braces group the whole command, so a hook made of several commands reads the same input, and the path is quoted as one shell word: a file name never becomes shell code.
func hookScript(command, inputPath string) string {
	return "{\n" + command + "\n} < '" + strings.ReplaceAll(inputPath, "'", `'\''`) + "'"
}

// checkCommand is one check or hook command and how to run it.
type checkCommand struct {
	// hook is the hook setting the command comes from, or empty for a check.
	hook string
	// command is the text from the settings, which every report shows; script is what the shell runs.
	command, script string
	timeout         int
	tool            core.Tool
}

// noun names the command in progress lines and errors: "check" or "hook after_edit".
func (item checkCommand) noun() string {
	if item.hook == "" {
		return "check"
	}
	return "hook " + item.hook
}

// checkAfterLimit runs the checks once after a limit stopped the run and reports the result, or nil when no check had to run. A check that cannot run is shown as a warning and not reported, because the run has already ended for another reason.
func (runner *checkRunner) checkAfterLimit(ctx context.Context, run core.Run, calledTools bool) *core.CheckReport {
	runner.ended, runner.ran = true, false
	failure, err := runner.check(ctx, run, calledTools)
	if err != nil {
		if ctx.Err() == nil {
			runner.lines = append(runner.lines, checkLine{output.Warning, "uio: the checks after the limit did not run: " + err.Error()})
		}
		return nil
	}
	if !runner.ran {
		return nil
	}
	runner.limitReport = &core.CheckReport{Passed: failure == nil}
	if failure != nil {
		runner.limitReport.Command, runner.limitReport.Outcome = failure.Command, failure.Outcome
	}
	return runner.limitReport
}

// limitCheck returns the result of the checks after a limit. It is safe on a nil runner, which a run without checks has.
func (runner *checkRunner) limitCheck() *core.CheckReport {
	if runner == nil {
		return nil
	}
	return runner.limitReport
}

// tree takes a snapshot of the project files and returns its tree, or false when no command has started file tracking or no snapshot is available. Without one, check counts any run that called a tool as changed: running a check too often is cheaper than skipping one that would have failed.
func (runner *checkRunner) tree(ctx context.Context) (string, bool) {
	if runner.tracker == nil || !runner.tracker.started.Load() {
		return "", false
	}
	runner.tracker.ensureStarted()
	if runner.tracker.err != nil {
		return "", false
	}
	current, err := runner.tracker.snapshots.Take(ctx, "", "")
	if err != nil {
		return "", false
	}
	return current.Tree, true
}

// runOne runs one check or hook through a Bash tool, so it gets the same sandbox, environment, output capture and secret redaction as the model's commands, and reports a failure with the output the model would see for that command. A command that runs too long or prints too much is stopped and counts as failed; an interrupted run ends with its own error.
func (runner *checkRunner) runOne(ctx context.Context, run core.Run, item checkCommand, record *core.CheckResult) (*core.CheckFailure, error) {
	if runner.finished != nil {
		// A command that could not run is reported too, with the status unavailable, so a consumer sees every attempt end.
		defer func() { runner.finished(*record) }()
	}
	record.Attempts++
	record.Status, record.ExitCode = "unavailable", nil
	arguments, err := json.Marshal(map[string]any{"commands": []string{item.script}, "timeout_seconds": item.timeout})
	if err != nil {
		return nil, err
	}
	callID := checkCallID
	if item.hook != "" {
		callID = hookCallID
	}
	call := core.Call{ID: callID, Name: "bash", Arguments: arguments}
	// Commands refuses to run anything while the sandbox the user asked for cannot start; that refusal is meant for the model, so here it becomes the run's error.
	if _, err = item.tool.Commands(call); err != nil {
		var refused *core.ArgumentError
		if errors.As(err, &refused) {
			err = errors.New(refused.Message)
		}
		return nil, fmt.Errorf("the %s %q cannot run: %w", item.noun(), item.command, err)
	}
	started := time.Now()
	// A check or hook is not a model call, so there is no call to record its process under. Recovery does not need the record either: the supervisor stops the process group as soon as this process ends, for whatever reason, because its liveness pipe closes then.
	authorize := func(core.Process) error { return nil }
	result, err := item.tool.Launch(ctx, run, core.Command{Call: call, Count: 1, Text: item.script}, authorize, func(string) error { return nil })
	if err == nil {
		record.Status = "failed"
		if result.Status == core.ToolCompleted || result.Status == core.ToolExited {
			record.ExitCode = &result.ExitCode
		}
	}
	setting, kind := "checks.timeout_seconds", "check"
	if item.hook != "" {
		setting, kind = "hooks.timeout_seconds", "hook"
	}
	failure := &core.CheckFailure{Hook: item.hook, Command: item.command}
	excerpt := result.ModelOutput
	if excerpt == "" {
		excerpt = result.Output
	}
	// A stopped command keeps what it printed until then, which is often what explains why it hung or flooded.
	stopped := func(sentence string) string {
		if excerpt == "" {
			return sentence
		}
		return sentence + " Its output until then:\n" + excerpt
	}
	switch {
	case err != nil:
		return nil, err
	case result.Status == core.ToolTimedOut:
		failure.Outcome = fmt.Sprintf("was stopped after %ds", item.timeout)
		failure.Output = stopped("The " + kind + " took longer than " + setting + " allows.")
	case result.Status == core.ToolOutputLimit:
		failure.Outcome = "was stopped because it printed too much output"
		failure.Output = stopped("The " + kind + " printed more output than a command may.")
	case result.Status == core.ToolDeadline:
		failure.Outcome = "was stopped at the run deadline"
		failure.Output = stopped("The run reached its deadline while the " + kind + " ran.")
	case result.ExitCode == 0:
		record.Status = "passed"
		runner.lines = append(runner.lines, checkLine{output.Metadata, fmt.Sprintf("uio: %s %s passed (%s)", item.noun(), item.command, textutil.Duration(time.Since(started)))})
		return nil, nil
	default:
		failure.Outcome = fmt.Sprintf("failed with exit %d", result.ExitCode)
		failure.Output = excerpt
	}
	line := "uio: " + item.noun() + " " + item.command + " " + failure.Outcome
	if !runner.ended {
		runner.failures++
		if runner.failures <= runner.attempts {
			line += "; the model continues"
		}
	}
	runner.lines = append(runner.lines, checkLine{output.Warning, line})
	return failure, nil
}
