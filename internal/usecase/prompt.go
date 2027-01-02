package usecase

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/measure"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/prompt"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/schema"
	"github.com/RedKenrok/uio-coding-agent/internal/session"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash"
)

// PromptRequest is one turn to send: the selected conversation, the prompt with the input read alongside it, and the command-line choices that shape the run.
type PromptRequest struct {
	Conversation store.Conversation
	// Implicit means the shell attachment or an inherited UIO_CONVERSATION chose the conversation rather than a reference the user typed, so a prompt in another project is refused rather than sent there.
	Implicit bool
	// Text is the prompt as the user or the primary agent wrote it.
	Text        string
	Attachments []store.Attachment
	Overrides   config.Overrides
	// Trust answers the trust question for the working directory up front, as --trust does.
	Trust bool
	// Snapshot is the settings snapshot the continued conversation pinned, or nil.
	Snapshot *store.LocalSettings
	// Reload loads the settings again for a conversation that another prompt started after this command loaded them.
	Reload func(conversationID string) (Reloaded, error)
	// Started is when the process started; -v reports local preparation time from it.
	Started time.Time
	// Schema is the checked --schema the final answer must match, or nil.
	Schema *schema.Schema
	// Admitted, when set, is called once the prompt is stored in the conversation, so a caller that kept the text elsewhere can let go of it. A run that fails after this point keeps the prompt in its history.
	Admitted func()
	// Retry, when set, sends the conversation's latest stored prompt again; Text, Attachments and Schema are then taken from it.
	Retry *RetryRequest
	// Wait is how long to wait for a busy conversation lease before failing with exit 3.
	Wait time.Duration
}

// Reloaded is what a prompt takes from the start of a conversation that another prompt made meanwhile.
type Reloaded struct {
	Dependencies Dependencies
	Conversation store.Conversation
	Snapshot     *store.LocalSettings
}

// followStart returns the request and dependencies that hold under the lease of the conversation. The settings are loaded before the lease is taken. Two prompts can create the same conversation at once, and then the second one loaded them before the first prompt chose the project file and the start values. So it loads them again, instead of starting the conversation a second time.
func followStart(ctx context.Context, dependencies Dependencies, request PromptRequest) (PromptRequest, Dependencies, error) {
	if request.Snapshot != nil || request.Reload == nil {
		return request, dependencies, nil
	}
	carried, err := dependencies.Store.Carried(ctx, request.Conversation.ID)
	if err != nil || !carried.Started {
		return request, dependencies, err
	}
	reloaded, err := request.Reload(request.Conversation.ID)
	if err != nil {
		return request, dependencies, err
	}
	request.Conversation, request.Snapshot = reloaded.Conversation, reloaded.Snapshot
	return request, reloaded.Dependencies, nil
}

// Prompt runs one turn under the conversation's lease.
func Prompt(ctx context.Context, dependencies Dependencies, request PromptRequest) error {
	conversation := request.Conversation
	// Only a person reads the transport trace, and only when asking for verbose output.
	var traces []transport.TraceAttempt
	defer func() { printTransportTraces(dependencies.Presentation, traces) }()
	if dependencies.Parent != nil {
		defer func() { _ = dependencies.Presentation.Line(output.Metadata, "uio: conversation "+conversation.ID) }()
	}
	if dependencies.Parent == nil && conversation.Origin == "subagent" {
		return exitcode.With(core.ExitRefused, errors.New("continue this subagent from its primary agent's Bash tool so it receives a root budget"))
	}
	attempt := func(heldLease *lease) error {
		// A retry chooses its prompt under the lease, so a prompt admitted meanwhile is never skipped.
		request, dependencies, err := followStart(ctx, dependencies, request)
		if err != nil {
			return err
		}
		if request.Retry != nil {
			if request, dependencies, err = prepareRetry(ctx, dependencies, request); err != nil {
				return err
			}
		}
		currentTurn, err := prepareTurn(ctx, dependencies, request, heldLease.run)
		if err != nil {
			return err
		}
		if request.Retry != nil {
			if err = checkRetryProvider(dependencies, currentTurn, request.Retry); err != nil {
				return err
			}
			announceRetry(ctx, dependencies, request.Retry)
		}
		// Another model cannot read an encrypted compaction, so the model that wrote it summarizes it first, under a lease of its own.
		if model, err := dependencies.Store.SummaryNeeded(ctx, currentTurn.prepared.admission); err != nil || model != "" {
			if err == nil {
				err = &store.SummaryNeededError{Model: model}
			}
			return err
		}
		currentTurn.prepared.instruction = request.Text
		if dependencies.Catalog.Verbose() && dependencies.Parent == nil && transportTraceEnabled() {
			currentTurn.prepared.traces = &traces
		}
		return runTurn(ctx, dependencies, request, heldLease, currentTurn)
	}
	err := withLeaseWait(ctx, dependencies, conversation.ID, true, request.Wait, attempt)
	var needed *store.SummaryNeededError
	if errors.As(err, &needed) {
		if err = summarizeForSwitch(ctx, dependencies, conversation, needed.Model); err == nil {
			err = withLeaseWait(ctx, dependencies, conversation.ID, true, request.Wait, attempt)
		}
	}
	var exitError *exitcode.Error
	if !errors.As(err, &exitError) && errors.Is(err, store.ErrNotFound) {
		return exitcode.With(core.ExitUsage, errors.New("conversation is deleted or no longer exists"))
	}
	if err != nil {
		return exitcode.With(exitcode.For(ctx, err, core.ExitFailure), err)
	}
	return nil
}

// turn is a prompt ready for admission: the message to record and the run it starts.
type turn struct {
	prepared preparedRun
	catalog  models.Catalog
	message  store.Message
	initial  *session.Context
	// grantedDiscovery holds commands and skills discovered when a conversation started with --tools=off enables tools on a later turn.
	grantedDiscovery *session.Context
	// schema is the run's --schema, or nil.
	schema *schema.Schema
	// keptCache is the warm history, in tokens, that the run keeps readable by sending its schema in the message instead of the native field, or 0 when it did not need to.
	keptCache int64
	// movedFork marks the first prompt of a fork pinned to another folder with --here, which appends a project-change notice instead of rewriting the opening context.
	movedFork bool
	// secretFlags names the --set keys of a first prompt that the conversation does not keep, because their value can hold a secret.
	secretFlags []string
}

// valueOr returns value, or fallback when it is empty.
func valueOr(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// remainingUntil converts a stored Unix-millisecond deadline into a monotonic duration from current, clamped to [0, limit] so a wall-clock jump backward cannot exceed the configured limit and a past deadline becomes zero.
func remainingUntil(deadlineMS int64, current time.Time, limit time.Duration) time.Duration {
	remaining := time.UnixMilli(deadlineMS).Sub(current)
	if remaining < 0 {
		return 0
	}
	if remaining > limit {
		return limit
	}
	return remaining
}

// runDeadline returns when a run with the given timeout must end: the stored deadline in Unix milliseconds and the time left until then. They are zero and nil when neither the timeout nor the root run sets a limit. A subagent never outlives the deadline of its root run.
func runDeadline(timeoutSeconds int, parent *store.Parent, current time.Time) (deadlineMS int64, remaining *time.Duration) {
	timeout := time.Duration(timeoutSeconds) * time.Second
	if timeout > 0 {
		deadlineMS, remaining = current.Add(timeout).UnixMilli(), &timeout
	}
	if parent == nil || parent.Deadline == 0 {
		return deadlineMS, remaining
	}
	if remaining == nil {
		left := max(0, time.UnixMilli(parent.Deadline).Sub(current))
		return parent.Deadline, &left
	}
	left := remainingUntil(parent.Deadline, current, timeout)
	return min(deadlineMS, parent.Deadline), &left
}

// timeoutSeconds returns the time that a run with the given timeout gets in whole seconds, rounded up and at least one, or zero when it has no limit.
func timeoutSeconds(configured int, parent *store.Parent, current time.Time) int {
	_, remaining := runDeadline(configured, parent, current)
	if remaining == nil {
		return 0
	}
	return max(1, int((*remaining+time.Second-1)/time.Second))
}

// withRunTimeout returns a context that ends after remaining, or only when it is cancelled if remaining is nil. Context timeouts use the monotonic clock inside this process, so wall-clock jumps cannot end a run early or extend it.
func withRunTimeout(ctx context.Context, remaining *time.Duration) (context.Context, context.CancelFunc) {
	if remaining == nil {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, *remaining)
}

// runTurn admits the turn, which hands the lease to the run, and runs the agent loop.
func runTurn(ctx context.Context, dependencies Dependencies, request PromptRequest, heldLease *lease, currentTurn turn) error {
	conversationStore, catalog, parent := dependencies.Store, currentTurn.catalog, dependencies.Parent
	admission, plan := currentTurn.prepared.admission, currentTurn.prepared.plan
	deadlineMS, runTimeout := runDeadline(catalog.Limits.RunTimeout, parent, time.Now())
	admission.DeadlineMS = deadlineMS
	runContext, cancelRun := withRunTimeout(ctx, runTimeout)
	defer cancelRun()
	admissionDone := measure.Begin(ctx, "admission")
	run, err := admitTurn(runContext, dependencies, admission, heldLease.owner, &currentTurn, runTimeout)
	admissionDone()
	if err != nil {
		return exitcode.With(exitcode.For(ctx, err, core.ExitFailure), err)
	}
	heldLease.admitted = true
	if request.Admitted != nil {
		request.Admitted()
	}
	tracker := trackFiles(dependencies, run, catalog.Tools.Enabled)
	if parent != nil {
		// Admission fixed the child's token cap from what its root's pool had left, which can be lower than the limit the child asked for.
		if admission.TokenLimit, err = conversationStore.TokenLimit(runContext, run.ID); err != nil {
			return exitcode.With(core.ExitFailure, err)
		}
		go watchRoot(runContext, cancelRun, conversationStore, parent.Run, parent.Owner)
	}
	// Close the answer pipe before maintenance so consumers receive EOF without waiting for cleanup.
	defer func() {
		// The operation's result is already determined; closing this handle is cleanup only.
		_ = dependencies.Presentation.CloseOutput()
		if parent == nil {
			maintenanceDone := measure.Begin(ctx, "maintenance")
			automaticCleanup(dependencies, catalog.Settings)
			maintenanceDone()
		}
	}()
	options := answerOptions(dependencies, catalog.Settings)
	options.Structured = currentTurn.schema != nil
	options.SubagentCommands = subagentCommandLookup(dependencies, run.ID)
	emitTurnNotices(dependencies, currentTurn, run)
	answer := dependencies.Presentation.NewAnswer(runContext, options)
	defer answer.Close()
	linkDirectory := linkCommands(dependencies, dependencies.Catalog)
	files, outputFolder, removeOutput := outputFiles(dependencies, dependencies.Catalog, run)
	defer removeOutput()
	shell, removeSandbox := shellSandbox(dependencies, dependencies.Catalog, run, linkDirectory, outputFolder)
	defer removeSandbox()
	tool := newTool(dependencies, currentTurn.prepared, linkDirectory, run.WorkDir, shell, files)
	modelTool, removeSession := forModel(dependencies, dependencies.Catalog, run, shell, tool)
	defer removeSession()
	loop := newLoop(dependencies, modelTool, admission, catalog, plan)
	if tracker != nil {
		if shell != nil && shell.Problem == "" {
			tracker.policy = &shell.Policy
		}
		loop.Tool = trackedTool{Tool: loop.Tool, tracker: tracker}
		tool = trackedTool{Tool: tool, tracker: tracker}
		loop.BeforeFinish = func() {
			_ = dependencies.at(context.Background(), "before_after_snapshot")
			tracker.finish(dependencies.Presentation)
		}
	}
	checks := newChecker(dependencies, catalog.Loaded, tool, tracker, shell)
	if checks != nil {
		// A run without checks keeps check_results out of its record, as before hooks existed.
		if len(checks.commands) > 0 {
			loop.CheckResults = func() []core.CheckResult { return checks.results }
		}
		loop.HookResults = checks.hookList
		if len(checks.afterEdit) > 0 && checks.userAfterEdit {
			// The model fixes what an after_edit hook reports, so it can read the whole output. No model reads that of an after_run hook.
			checks.afterEditTool = newTool(dependencies, currentTurn.prepared, linkDirectory, run.WorkDir, nil, files)
		}
		if checks.checksAfterAnswers() {
			loop.Check, loop.CheckAttempts, loop.CheckAfterLimit = checks.check, catalog.Checks.Attempts, checks.checkAfterLimit
		}
		if len(checks.afterRun) > 0 {
			if checks.userAfterRun {
				// User-configured after_run hooks run with the user's normal permissions (outside the sandbox) so notifiers and log writers work.
				checks.readOnly = newTool(dependencies, currentTurn.prepared, linkDirectory, run.WorkDir, nil, nil)
			} else {
				// Project-configured after_run hooks only observe inside the sandbox so they can read the project without writing it or reaching the network.
				checks.readOnly = newTool(dependencies, currentTurn.prepared, linkDirectory, run.WorkDir, &bash.Sandbox{Policy: shell.Policy.ReadOnly(), Proxy: shell.Proxy}, nil)
			}
			loop.AfterRun = checks.afterRunHooks
		}
	}
	loop.Provider = newProvider(dependencies, dependencies.Catalog, run, currentTurn.prepared, plan.MaxOutput, readyNotice(dependencies.Presentation, request.Started, catalog.Settings), connectionNotice(dependencies.Presentation, catalog.Settings))
	notices := automaticCompaction(dependencies, &loop, run, currentTurn.prepared)
	describeSession(&loop, modelTool)
	var observer core.Observer = answerObserver{Answer: answer, notices: notices, checks: checks}
	var streamer *streamObserver
	if dependencies.Stream != nil {
		var stopStream func() bool
		streamer, stopStream = newStreamObserver(runContext, cancelRun, dependencies, run, catalog.Model, currentTurn.message.RetryOf, currentTurn.schema != nil, keyVariables(catalog.Settings), observer)
		defer stopStream()
		observer = streamer
		if checks != nil {
			checks.finished = streamer.check
		}
	}
	loop.Observer = observer
	// value is the last answer that matched the schema, compact, which the run prints once it has finished.
	var value []byte
	if currentTurn.schema != nil {
		if catalog.Verbose() {
			_ = dependencies.Presentation.Line(output.Metadata, "uio: structured output: "+structuredMode(currentTurn))
		}
		loop.Answer = func(text string) (err error) {
			value, err = currentTurn.schema.Answer(text)
			return err
		}
	}
	started := time.Now()
	ending, err := loop.Run(runContext, run)
	answer.Close()
	if deliverErr := answer.Deliver(err == nil && ending.Status != core.StatusCancelled && ending.Cause != core.CauseCheckFailed); deliverErr != nil && err == nil {
		err = deliverErr
		ending = core.Ended(context.Background(), err)
	}
	// A subagent that ended after the last command, or was started by a check, is reported before the terminal record.
	if streamer != nil {
		streamer.finishSubagents()
	}
	// Checks after a limit run when the loop ends, after its last turn was shown.
	checks.report()
	if ending.Code != core.ExitSuccess {
		value = nil
	}
	if value != nil && !dependencies.JSON {
		if writeErr := answer.Value(value); writeErr != nil && err == nil {
			err = writeErr
			ending = core.Ended(context.Background(), err)
		}
	}
	var limit *core.LimitError
	if errors.As(err, &limit) && limit.Kind == core.LimitContext {
		err = contextLimit(conversationStore, run, plan, limit, parent != nil)
	}
	return reportRun(dependencies, currentTurn, run, runResult{ending: ending, err: err, started: started, response: answer.Response(), steps: answer.Steps(), compactions: notices.compactions, value: value, limitCheck: checks.limitCheck(), hooks: checks.hookList()})
}

// admitTurn records the message, composed from the conversation's latest message and the run's settings, and freezes the system prompt of a new conversation. Both reads of the conversation happen under the lease the run already holds. The text is rendered inside the admitting transaction, because a subagent's token cap is only fixed there and a changed cap is announced in the text.
func admitTurn(ctx context.Context, dependencies Dependencies, admission core.Admission, owner procinfo.Identity, currentTurn *turn, runTimeout *time.Duration) (core.Run, error) {
	conversationStore, tools := dependencies.Store, currentTurn.catalog.Tools.Enabled
	previous, recordedDirectory, err := conversationStore.AdmissionState(ctx, admission.Conversation)
	if err != nil {
		return admission.Run, err
	}
	pinned := admission
	pinned.WorkDir = currentTurn.message.Cwd
	if recordedDirectory != "" {
		pinned.WorkDir = recordedDirectory
	}
	configureTurnContext(dependencies, currentTurn, pinned, runTimeout)
	recordBash(ctx, currentTurn, previous)
	rules := turnRules(currentTurn, pinned)
	// Only the first message of a conversation freezes the prompt; later ones leave it alone.
	conversationStore.UsePrompt(prompt.ContractFor(prompt.ToolSchema(currentTurn.catalog.Tools.MaxParallel, currentTurn.catalog.Tools.BashSession), tools, rules))
	initial := currentTurn.initial
	if currentTurn.movedFork && initial != nil {
		sandboxed := previous != nil && previous.Context.Settings.Sandbox != ""
		notice := core.ProjectChangedNotice(prompt.ProjectChange(*initial, rules, sandboxed))
		currentTurn.message.ProjectNotice = &notice
		// The project change is carried by the notice event so the inherited prompt prefix stays byte-identical.
		initial = nil
	}
	message := currentTurn.message
	message.Render = func(admitted store.Message) (string, int) {
		return prompt.Request(prompt.Admission{Previous: previous, Message: admitted, Initial: initial, GrantedDiscovery: currentTurn.grantedDiscovery, Rules: rules, Settings: pinned, Tools: tools})
	}
	return conversationStore.Admit(ctx, admission, owner, message, tools)
}

// turnRules collects what the tool rules of the turn depend on. The available commands are known only to a turn that discovered them, which is every turn whose rules reach the model in full.
func turnRules(currentTurn *turn, pinned core.Admission) prompt.Rules {
	rules := prompt.Rules{Directory: pinned.WorkDir, Settings: currentTurn.message.Context.Settings, Role: pinned.Role, Subagents: pinned.SubagentSettings}
	if discovered := currentTurn.discovered(); discovered != nil {
		rules.Commands = discovered.Commands
	}
	return rules
}

// discovered is what the turn discovered in its folder, for a new conversation, a moved fork or a first grant of tools, or nil.
func (currentTurn *turn) discovered() *session.Context {
	if currentTurn.initial != nil {
		return currentTurn.initial
	}
	return currentTurn.grantedDiscovery
}

// recordBash records which Bash runs the commands of the turn. The version is looked up only for rules that name it and when another Bash has taken the place of the recorded one. A conversation whose rules never named a version records none, because its model has nothing to compare a change with.
func recordBash(ctx context.Context, currentTurn *turn, previous *store.Message) {
	settings := &currentTurn.message.Context.Settings
	var known store.ContextSettings
	if previous != nil {
		known = previous.Context.Settings
	}
	if !currentTurn.catalog.Tools.Enabled || currentTurn.discovered() == nil && known.BashPath == "" {
		settings.BashPath, settings.BashVersion = known.BashPath, known.BashVersion
		return
	}
	settings.BashPath, settings.BashVersion = session.BashPath(), known.BashVersion
	if settings.BashPath != known.BashPath {
		settings.BashVersion = session.BashVersion(ctx, settings.BashPath)
	}
}

// configureTurnContext records the settings of the turn in its message, for the model to read and for later turns to compare with.
func configureTurnContext(dependencies Dependencies, currentTurn *turn, admission core.Admission, runTimeout *time.Duration) {
	catalog, plan := currentTurn.catalog, currentTurn.prepared.plan
	settings := store.ContextSettings{
		Model: admission.Model, Effort: admission.Effort, MaxSteps: admission.MaxSteps,
		SubagentModel: admission.SubagentModel, SubagentEffort: admission.SubagentEffort, SubagentBudget: admission.SubagentTokenLimit, MaxSubagents: admission.MaxSubagents,
		RunTimeout: catalog.Limits.RunTimeout, ToolTimeout: catalog.Tools.TimeoutSeconds, MaxParallel: catalog.Tools.MaxParallel,
		ToolOutput: catalog.Tools.OutputTokens, ToolTotal: catalog.Limits.ToolTotal,
		Window: plan.Capability.Context, Tokenizer: plan.Capability.Tokenizer, MaxOutput: plan.MaxOutput, EditFormat: runEditFormat(catalog.Settings, plan), CheckAdvice: catalog.Tools.CheckOrder == "advice", Images: plan.Capability.ImageInput == "supported", PDFs: plan.Capability.PDFInput == "supported", Sandbox: sandboxSummary(dependencies.Catalog.Settings),
	}
	if dependencies.Parent == nil && catalog.Tools.Enabled {
		settings.Checks = catalog.Checks.Commands
	}
	if dependencies.Parent != nil && runTimeout != nil {
		settings.RunTimeout = int((*runTimeout + time.Second - 1) / time.Second)
	}
	currentTurn.message.Context = store.TurnContext{Settings: settings}
}

// emitLimitsNote writes the limits that uio assumes on stderr, when preparing the run could not find them out.
func emitLimitsNote(dependencies Dependencies, prepared preparedRun) {
	if dependencies.Presentation == nil || dependencies.JSON || prepared.catalog.Quiet() || prepared.limitsNote == "" {
		return
	}
	_ = dependencies.Presentation.Line(output.Metadata, prepared.limitsNote)
}

// emitTurnNotices writes stderr metadata notices about the turn: the start values that still apply, a credential-selected default model, assumed model limits and omitted earlier media.
func emitTurnNotices(dependencies Dependencies, currentTurn turn, run core.Run) {
	catalog, plan, autoModelNote := currentTurn.catalog, currentTurn.prepared.plan, currentTurn.prepared.autoModelNote
	if dependencies.Presentation == nil || dependencies.JSON || catalog.Quiet() {
		return
	}
	if autoModelNote != "" {
		_ = dependencies.Presentation.Line(output.Metadata, autoModelNote)
	}
	emitLimitsNote(dependencies, currentTurn.prepared)
	if notice := startNotice(catalog, currentTurn.prepared.carried); notice != "" {
		_ = dependencies.Presentation.Line(output.Metadata, notice)
	}
	for _, key := range currentTurn.secretFlags {
		_ = dependencies.Presentation.Line(output.Metadata, "uio: --set "+textutil.Redact(key)+" counts for this prompt only, because its value can hold a secret; use uio settings set to keep it")
	}
	if run.OmittedMedia > 0 {
		_ = dependencies.Presentation.Line(output.Metadata, omittedMediaNotice(plan.Model, run.OmitImages, run.OmitDocuments, run.OmittedMedia))
	}
}

// startNotice names the start values that apply to a later prompt of a conversation, so a value that wins over the settings files does not go unnoticed. It leaves out a value that a flag, a retry or the root run replaces for this prompt, and the verbosity, whose effect is visible.
func startNotice(catalog models.Catalog, carried store.Carried) string {
	if !carried.Started {
		return ""
	}
	var arguments []string
	for _, value := range carried.Start {
		if value.Key != "output.verbosity" && catalog.Origins[value.Key].Kind == "conversation_start" {
			arguments = append(arguments, value.Argument())
		}
	}
	if len(arguments) == 0 {
		return ""
	}
	return "uio: this conversation started with " + strings.Join(arguments, " ")
}

// omittedMediaNotice builds the one-time stderr note shown when continuing a conversation with earlier images or PDFs on a model that does not read them.
func omittedMediaNotice(model string, omitImages, omitDocuments bool, count int) string {
	kinds := "images or PDFs"
	switch {
	case omitImages && !omitDocuments:
		kinds = "images"
	case !omitImages && omitDocuments:
		kinds = "PDFs"
	}
	noun := "file"
	if count != 1 {
		noun = "files"
	}
	return fmt.Sprintf("uio: %s does not read %s; replaced %d earlier %s with a note in this run's context (original files stay stored for models that read them)", model, kinds, count, noun)
}
