// Package usecase holds what uio does for a command: sending a prompt, compacting, forking, deleting, restoring and cleaning up old conversations. Each use case takes the resources the application layer opened as explicit dependencies, decides the exit code of its own failures, and writes its result through the invocation's presentation.
package usecase

import (
	"context"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/report"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// Advice for an agent never names a command it cannot run: a refused command costs the agent a step and teaches it nothing. Errors read by an agent come from a subagent run, because subagents cannot send prompts, so the remedies speak to the primary agent.
const (
	AgentRestart     = "this subagent cannot continue; start a new subagent with another --name"
	AgentContextFull = "start a new subagent with another --name and give it what this one found"
	AgentElsewhere   = "start a new subagent with another --name to work here"
)

// HumanClear is the remedy a person reads for a conversation that cannot continue.
const HumanClear = "use uio clear to start a new conversation"

// Dependencies are the resources the application layer opened for one invocation. A use case reads the ones it needs, and none of them outlives the invocation.
type Dependencies struct {
	Store *store.Store
	// Catalog holds the invocation's settings with the command-line overrides applied and the model records those settings select.
	Catalog      models.Catalog
	Presentation *output.Presentation
	// Parent is the verified run whose Bash tool started this process, or nil when a person runs uio. A use case words its advice and limits for that reader.
	Parent *store.Parent
	// Reach are the folders that the sandboxed command which started this process can change, or nil when no sandboxed command did. The project of a prompt must lie in one of them.
	Reach []string
	// DataDirectory holds the subscription sign-in that a provider refreshes and the apply_patch links of a run's Bash commands.
	DataDirectory string
	// Pause waits at a named crash boundary when a test selected one; nil never waits.
	Pause core.PauseFunc
	// JSON selects the machine-readable result, as --json asks. --json-stream sets it too, so the run writes nothing else to stdout.
	JSON bool
	// Stream receives the events of a prompt run with --json-stream, or is nil.
	Stream *output.Stream
	// FakeProvider answers runs of the fake provider. The caller supplies it, so this package does not link the fake into every build that imports it.
	FakeProvider func(options transport.Options, instruction string) core.Provider
	// FakeTool, when set, replaces Bash in runs of the fake provider, so tests can stop a real child process without running user commands.
	FakeTool core.Tool
}

// at waits at a named crash boundary when a test selected it.
func (dependencies Dependencies) at(ctx context.Context, name string) error {
	return core.PauseOr(dependencies.Pause)(ctx, name)
}

// reporter writes results the way every command does: JSON with --json, text otherwise.
func (dependencies Dependencies) reporter() report.Reporter {
	return report.Reporter{Store: dependencies.Store, Presentation: dependencies.Presentation, JSON: dependencies.JSON, Subscription: dependencies.Catalog.Subscription}
}

// inspectionReporter applies the primary tool's output budget only to file reports, not a delegated prompt's answer.
func (dependencies Dependencies) inspectionReporter() report.Reporter {
	reporter := dependencies.reporter()
	reporter.Parent = dependencies.Parent
	return reporter
}
