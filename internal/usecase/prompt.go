package usecase

import (
	"context"
	"errors"
	"fmt"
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
		request, dependencies := request, dependencies
		if request.Retry != nil {
			var err error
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
	// grantedDiscovery holds commands and skills discovered when a conversation started with --no-tools enables tools on a later turn.
	grantedDiscovery *session.Context
	// schema is the run's --schema, or nil.
	schema *schema.Schema
	// keptCache is the warm history, in tokens, that the run keeps readable by sending its schema in the message instead of the native field, or 0 when it did not need to.
	keptCache int64
	// movedFork marks the first prompt of a fork pinned to another folder with --here, which appends a project-change notice instead of rewriting the opening context.
	movedFork bool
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

// runTurn admits the turn, which hands the lease to the run, and runs the agent loop.
func runTurn(ctx context.Context, dependencies Dependencies, request PromptRequest, heldLease *lease, currentTurn turn) error {
	conversationStore, catalog, parent := dependencies.Store, currentTurn.catalog, dependencies.Parent
	admission, plan := currentTurn.prepared.admission, currentTurn.prepared.plan
	timeout := time.Duration(catalog.Limits.RunTimeout) * time.Second
	nowTime := time.Now()
	admission.DeadlineMS = nowTime.Add(timeout).UnixMilli()
	runTimeout := timeout
	if parent != nil {
		admission.DeadlineMS = min(admission.DeadlineMS, parent.Deadline)
		runTimeout = remainingUntil(parent.Deadline, nowTime, timeout)
	}
	// Context timeouts use the monotonic clock inside this process so wall-clock jumps cannot end a run early or extend it.
	runContext, cancelRun := context.WithTimeout(ctx, runTimeout)
	defer cancelRun()
	initial := configureTurnContext(dependencies, &currentTurn, catalog, plan, runTimeout)
	// Freeze the system prompt with the selected model's edit format and the bash_session setting before admitting a new conversation.
	conversationStore.UsePrompt(prompt.ContractFor(catalog.Tools.MaxParallel, currentTurn.message.Context.Settings.EditFormat, catalog.Tools.BashSession))
	admissionDone := measure.Begin(ctx, "admission")
	run, err := admit(runContext, conversationStore, admission, heldLease.owner, currentTurn.message, initial, currentTurn.grantedDiscovery, catalog.Tools.Enabled)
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
	emitTurnNotices(dependencies, catalog, plan, currentTurn.prepared.autoModelNote, run)
	answer := dependencies.Presentation.NewAnswer(runContext, options)
	defer answer.Close()
	linkDirectory := linkCommands(dependencies, dependencies.Catalog)
	files, outputFolder, removeOutput := outputFiles(dependencies, dependencies.Catalog, run)
	defer removeOutput()
	shell, removeSandbox := shellSandbox(dependencies, dependencies.Catalog, run, linkDirectory, outputFolder)
	defer removeSandbox()
	tool := newTool(dependencies, currentTurn.prepared, linkDirectory, run.WorkDir, shell, files)
	modelTool, removeSession := withSession(dependencies, dependencies.Catalog, run, shell, tool)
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

// admit records the message, composed from the conversation's latest message and the run's settings. Both reads happen under the lease the run already holds. The text is rendered inside the admitting transaction, because a subagent's token cap is only fixed there and a changed cap is announced in the text.
func admit(ctx context.Context, conversationStore *store.Store, admission core.Admission, owner procinfo.Identity, message store.Message, initial *session.Context, grantedDiscovery *session.Context, tools bool) (core.Run, error) {
	message.Context.Settings.Model = admission.Model
	message.Context.Settings.Effort = admission.Effort
	message.Context.Settings.MaxSteps = admission.MaxSteps
	message.Context.Settings.SubagentModel = admission.SubagentModel
	message.Context.Settings.SubagentEffort = admission.SubagentEffort
	message.Context.Settings.SubagentBudget = admission.SubagentTokenLimit
	message.Context.Settings.MaxSubagents = admission.MaxSubagents
	previous, recordedDirectory, err := conversationStore.AdmissionState(ctx, admission.Conversation)
	if err != nil {
		return admission.Run, err
	}
	pinned := admission
	pinned.WorkDir = message.Cwd
	if recordedDirectory != "" {
		pinned.WorkDir = recordedDirectory
	}
	message.Render = func(admitted store.Message) (string, int) {
		return prompt.Request(prompt.Admission{Previous: previous, Message: admitted, Initial: initial, GrantedDiscovery: grantedDiscovery, Settings: pinned, Tools: tools})
	}
	return conversationStore.Admit(ctx, admission, owner, message, tools)
}

// configureTurnContext populates the turn's recorded context settings and prepares a project_changed notice for forks moved with --here.
func configureTurnContext(dependencies Dependencies, currentTurn *turn, catalog models.Catalog, plan models.RunPlan, runTimeout time.Duration) *session.Context {
	currentTurn.message.Context = store.TurnContext{Settings: store.ContextSettings{
		RunTimeout: catalog.Limits.RunTimeout, ToolTimeout: catalog.Tools.TimeoutSeconds, MaxParallel: catalog.Tools.MaxParallel,
		ToolOutput: catalog.Tools.OutputTokens, ToolTotal: catalog.Limits.ToolTotal,
		Window: plan.Capability.Context, Tokenizer: plan.Capability.Tokenizer, MaxOutput: plan.MaxOutput, EditFormat: runEditFormat(catalog.Settings, plan), Images: plan.Capability.ImageInput == "supported", PDFs: plan.Capability.PDFInput == "supported", Sandbox: sandboxSummary(dependencies.Catalog.Settings),
	}}
	if dependencies.Parent == nil && catalog.Tools.Enabled {
		currentTurn.message.Context.Settings.Checks = catalog.Checks.Commands
	}
	if dependencies.Parent != nil {
		currentTurn.message.Context.Settings.RunTimeout = min(catalog.Limits.RunTimeout, int((runTimeout+time.Second-1)/time.Second))
	}
	initial := currentTurn.initial
	if currentTurn.movedFork && currentTurn.initial != nil {
		moved := *currentTurn.initial
		moved.EditFormat = currentTurn.message.Context.Settings.EditFormat
		moved.Images = currentTurn.message.Context.Settings.Images
		moved.PDFs = currentTurn.message.Context.Settings.PDFs
		notice := core.ProjectChangedNotice(prompt.ProjectChange(moved, currentTurn.message.Context.Settings.Sandbox, catalog.Tools.Enabled))
		currentTurn.message.ProjectNotice = &notice
		// The project change is carried by the notice event so the inherited prompt prefix stays byte-identical.
		initial = nil
	}
	return initial
}

// emitTurnNotices writes one-time stderr metadata notices for credential-selected default models and omitted earlier media.
func emitTurnNotices(dependencies Dependencies, catalog models.Catalog, plan models.RunPlan, autoModelNote string, run core.Run) {
	if dependencies.Presentation == nil || dependencies.JSON || catalog.Quiet() {
		return
	}
	if autoModelNote != "" {
		_ = dependencies.Presentation.Line(output.Metadata, autoModelNote)
	}
	if run.OmittedMedia > 0 {
		_ = dependencies.Presentation.Line(output.Metadata, omittedMediaNotice(plan.Model, run.OmitImages, run.OmitDocuments, run.OmittedMedia))
	}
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
