package app

import (
	"errors"

	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/prompt"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/openaiauth"
	"github.com/RedKenrok/uio-coding-agent/internal/usecase"
)

// agentStatusHint follows the status that an agent's "uio" without a task prints.
const agentStatusHint = `Start a subagent with uio --name NAME "TASK".`

// remedy pairs an error that lower packages return, with its explanation only, with the advice that fits each reader.
type remedy struct {
	cause        error
	human, agent string
}

// remedies lists the errors that carry advice, in the order advise checks them.
var remedies = []remedy{
	{prompt.ErrFrozenTools, usecase.HumanClear, usecase.AgentRestart},
	{prompt.ErrSkillNotInCatalog, "check the name or use uio clear to discover skills again", "check the name; a new subagent (another --name) sees skills added since this one started"},
	{openaiauth.ErrNotSignedIn, "run uio login chatgpt", "ask the user to sign in with ChatGPT"},
	// OpenAI asks apps not to retry a plan usage limit and to send the user to the usage page, which also shows when usage returns.
	{openaiauth.ErrPlanUsageLimit, "see your usage and when it resets at " + openaiauth.UsageURL + ", or use an API key with --model openai/MODEL", "stop and tell the user that their ChatGPT plan usage limit was reached; do not retry"},
	{openaiauth.ErrPlanNotEligible, "set OPENAI_API_KEY and use --model openai/MODEL instead", "stop and tell the user that their ChatGPT account cannot be used for plan usage; do not retry"},
	{openaiauth.ErrPlanNotGranted, "run uio login chatgpt again and allow ChatGPT plan usage, or set OPENAI_API_KEY and use --model openai/MODEL", "ask the user to sign in with ChatGPT again and allow ChatGPT plan usage"},
}

// advised appends a remedy to an error's message while keeping the error itself, so callers can still match it with errors.Is.
type advised struct {
	cause  error
	remedy string
}

// Error is the cause followed by the remedy.
func (advice *advised) Error() string { return advice.cause.Error() + "; " + advice.remedy }

// Unwrap exposes the cause, so callers can still match it.
func (advice *advised) Unwrap() error { return advice.cause }

// advise appends the remedy for the reader of err: an agent when agent is set, a person otherwise. The exit code stays the one the command chose.
func advise(err error, agent bool) error {
	for _, candidate := range remedies {
		if !errors.Is(err, candidate.cause) {
			continue
		}
		text := candidate.human
		if agent {
			text = candidate.agent
		}
		var exitError *exitcode.Error
		if errors.As(err, &exitError) {
			if exitError.Err == nil {
				return err
			}
			return &exitcode.Error{Code: exitError.Code, Err: &advised{exitError.Err, text}}
		}
		return &advised{err, text}
	}
	return err
}
