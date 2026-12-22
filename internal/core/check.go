package core

import (
	"context"
	"fmt"
)

// CheckFailure is a project check command that failed after a final answer: the command as the settings name it, how it failed, and its output shortened the way a Bash result is shortened for the model.
type CheckFailure struct {
	// Hook is the hook setting the command comes from, such as after_edit, or empty for a check.
	Hook    string
	Command string
	// Outcome says how the check failed, such as "failed with exit 2" or "was stopped after 600 s".
	Outcome string
	Output  string
}

// Message is the text the model reads after a failed check. It names the command and repeats its output, because the model has to fix what the check reports, and it says that the checks run again, so the model does not stop after a fix without having it checked.
func (failure CheckFailure) Message() string {
	if failure.Hook != "" {
		return fmt.Sprintf("uio ran the %s hook %q after your edits. It %s:\n%s\nFix the cause, then give your final answer again. uio runs the hook again after it.", failure.Hook, failure.Command, failure.Outcome, block(failure.Output))
	}
	return fmt.Sprintf("uio ran the project check %q after your answer. It %s:\n%s\nFix the cause, then give your final answer again. uio runs the checks again after it.", failure.Command, failure.Outcome, block(failure.Output))
}

// CheckError is the reason a run ended because a project check kept failing.
type CheckError struct{ Failure CheckFailure }

// Error names the check and how it failed, which is what the user needs to run it again by hand.
func (checkError *CheckError) Error() string {
	if checkError.Failure.Hook != "" {
		return fmt.Sprintf("the %s hook %q still %s after the model's last attempt", checkError.Failure.Hook, checkError.Failure.Command, checkError.Failure.Outcome)
	}
	return fmt.Sprintf("the check %q still %s after the model's last attempt", checkError.Failure.Command, checkError.Failure.Outcome)
}

// CheckReport is the result of the project checks that ran once after a limit stopped the run. Passed is false when a check failed, and Command and Outcome then name that check and how it failed, as in CheckFailure.
type CheckReport struct {
	Passed  bool   `json:"passed"`
	Command string `json:"command,omitempty"`
	Outcome string `json:"outcome,omitempty"`
}

// Checker runs a run's project checks after a final answer. calledTools reports whether the run made any tool call, which tells a checker that cannot see file changes whether the run could have changed files. It returns nil when every check passed or no check had to run.
type Checker func(ctx context.Context, run Run, calledTools bool) (*CheckFailure, error)

// LimitChecker runs a run's project checks once after a limit stopped it, with calledTools as for Checker. It returns nil when no check had to run or the checks could not run.
type LimitChecker func(ctx context.Context, run Run, calledTools bool) *CheckReport

// CheckResult records only the last outcome and attempt count, not the command's output.
type CheckResult struct {
	// Hook names the hook setting of a hook command, such as after_edit; a project check has none.
	Hook     string `json:"hook,omitempty"`
	Command  string `json:"command"`
	Status   string `json:"status"`
	Attempts int    `json:"attempts"`
	ExitCode *int   `json:"exit_code"`
}
