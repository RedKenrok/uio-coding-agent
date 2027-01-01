package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/bashsession"
	"github.com/RedKenrok/uio-coding-agent/internal/compaction"
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/prompt"
	"github.com/RedKenrok/uio-coding-agent/internal/session"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/summary"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash"
)

// Compact compacts the conversation now, by the same mechanism a run uses when its context window fills. An optional focus note is added to the summary request so the model preserves details relevant to that note.
func Compact(ctx context.Context, dependencies Dependencies, conversation store.Conversation, overrides config.Overrides, focus string) error {
	if conversation.Origin == "subagent" {
		return exitcode.With(core.ExitRefused, errors.New("compact a subagent from its primary agent's run, which compacts it when its window fills"))
	}
	attempt := func(heldLease *lease) error {
		prepared, err := prepareRun(ctx, dependencies, overrides, conversation, heldLease.run)
		if err != nil {
			return err
		}
		if err = checkFrozenTools(ctx, dependencies.Store, prepared.admission.Run, conversation.ID); err != nil {
			return err
		}
		emitLimitsNote(dependencies, prepared)
		return compactNow(ctx, dependencies, heldLease, prepared, core.CompactManualCause, focus)
	}
	err := withLease(ctx, dependencies, conversation.ID, true, attempt)
	var needed *store.SummaryNeededError
	if errors.As(err, &needed) {
		// The compaction would rebuild the history for another model, which cannot read the latest compaction, so the model that can writes a summary first.
		if err = summarizeForSwitch(ctx, dependencies, conversation, needed.Model); err == nil {
			err = withLease(ctx, dependencies, conversation.ID, true, attempt)
		}
	}
	var exitError *exitcode.Error
	switch {
	case errors.As(err, &exitError):
		return err
	case errors.Is(err, store.ErrNothingToCompact), errors.Is(err, store.ErrNotFound):
		return exitcode.With(core.ExitUsage, store.ErrNothingToCompact)
	case err != nil:
		return exitcode.With(exitcode.For(ctx, err, core.ExitFailure), err)
	}
	return nil
}

// summarizeForSwitch has model write a readable summary of a conversation whose latest compaction is encrypted and readable only by model, so another model can continue from it. It is a compaction run of its own, under a lease of its own and without the provider's compaction. It shows only its compaction notice: the command that needed it reports its own run.
func summarizeForSwitch(ctx context.Context, dependencies Dependencies, conversation store.Conversation, model string) error {
	// The catalog holds the --model flag of the command, so the model that wrote the compaction replaces it there, where a model override reads it. The effort is left to the conversation's stored choice, which that model last ran with.
	dependencies.Catalog.Model = model
	return withLease(ctx, dependencies, conversation.ID, true, func(heldLease *lease) error {
		prepared, err := prepareRun(ctx, dependencies, config.Overrides{Model: &model}, conversation, heldLease.run)
		if err != nil {
			return err
		}
		return compactNow(ctx, dependencies, heldLease, prepared, core.CompactSwitchCause, "")
	})
}

// compactNow admits a run without a user message and compacts once under its lease. cause is core.CompactManualCause for "uio compact", which reports the run like a prompt, or core.CompactSwitchCause for the summary written before a model switch, which reports only its notice.
func compactNow(ctx context.Context, dependencies Dependencies, heldLease *lease, prepared preparedRun, cause, focus string) error {
	conversationStore, catalog, plan := dependencies.Store, prepared.catalog, prepared.plan
	admission := prepared.admission
	admission.Tools = catalog.Tools.Enabled
	admission.MaxSteps = 0
	timeout := time.Duration(catalog.Limits.RunTimeout) * time.Second
	admission.DeadlineMS = time.Now().Add(timeout).UnixMilli()
	runContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	run, err := conversationStore.AdmitCompaction(runContext, admission, heldLease.owner)
	if err != nil {
		return err
	}
	heldLease.admitted = true
	// A compaction run takes no steps, so it never runs a command. A disabled tool refuses any call that still arrives, and it needs no sandbox, proxy or walk of the project, which would only slow the command down and could print a sandbox warning that does not apply.
	loop := newLoop(dependencies, bash.Tool{}, admission, catalog, plan)
	loop.Provider = newProvider(dependencies, dependencies.Catalog, run, prepared, plan.MaxOutput, nil, nil)
	notices := automaticCompaction(dependencies, &loop, run, prepared)
	if focus != "" {
		if compactor, ok := loop.Compactor.(*compaction.Compactor); ok {
			compactor.SetFocus(focus)
		}
		// A focus note belongs in uio's text summary request rather than an opaque provider checkpoint.
		loop.Checkpoints = nil
	}
	loop.Observer = notices
	if cause == core.CompactSwitchCause {
		// The summary is for another model, which cannot read the provider's compaction.
		loop.Checkpoints = nil
	}
	started := time.Now()
	ending, err := loop.CompactNow(runContext, run, cause)
	if err != nil {
		var limit *core.LimitError
		if errors.As(err, &limit) && limit.Kind == core.LimitContext {
			err = contextLimit(conversationStore, run, plan, limit, dependencies.Parent != nil)
		}
	}
	if cause == core.CompactSwitchCause {
		if err != nil {
			return fmt.Errorf("summarizing the encrypted compaction with %s before switching models: %w", plan.Model, err)
		}
		return nil
	}
	currentTurn := turn{prepared: prepared, catalog: catalog}
	return reportRun(dependencies, currentTurn, run, runResult{ending: ending, err: err, started: started, compactions: notices.compactions})
}

// automaticCompaction lets loop compact the run's history when its context window fills. It returns the notices that report each compaction, which the caller makes part of the loop's observer.
func automaticCompaction(dependencies Dependencies, loop *core.Loop, run core.Run, prepared preparedRun) *compactionNotices {
	plan := prepared.plan
	loop.Window, loop.WindowAssumed = plan.Capability.Context, plan.WindowAssumed
	compactor := compaction.NewCompactor(dependencies.Store, run, plan.Capability.Context, loop.Density)
	compactor.SetAccess(func(state compaction.State) (string, error) { return accessChange(dependencies, run, state) })
	loop.Compactor = compactor
	// A summary runs no tools, so its request keeps no room for tool output, and it needs no more output than a summary may take.
	summarySettings := dependencies.Catalog
	summarySettings.Tools.Enabled = false
	// The verbose trace lists the attempts of the run's own requests, so a summary request does not add to it or use up its limit.
	summaryPrepared := prepared
	summaryPrepared.traces = nil
	// A summary has its own JSON format, so the run's schema must not constrain it. When the model supports native structured output, send the summary JSON Schema so the provider enforces the shape.
	summaryPrepared.schema = nil
	if plan.Capability.StructuredOutput == "native" {
		summaryPrepared.schema = summary.Schema()
	}
	summaryOutput := plan.OutputCeiling(int(core.SummaryOutputFor(plan.Capability.Context)))
	loop.SummaryProvider = newProvider(dependencies, summarySettings, run, summaryPrepared, summaryOutput, nil, nil)
	// The checkpoint request runs without tools and writes a summary-sized compaction block, not a JSON summary document, so it clears any structured output schema.
	if plan.Capability.Compaction == "native" {
		checkpointPrepared := summaryPrepared
		checkpointPrepared.schema = nil
		if checkpoints, ok := newProvider(dependencies, summarySettings, run, checkpointPrepared, summaryOutput, nil, nil).(core.CheckpointProvider); ok {
			loop.Checkpoints = checkpoints
		}
	}
	return &compactionNotices{presentation: dependencies.Presentation, quiet: prepared.catalog.Quiet()}
}

// accessChange returns the notices about tool access and the sandbox that a compacted start repeats, because the frozen system prompt describes the first message of the conversation. It describes the latest message rather than the present settings, so the next prompt, which compares itself with that message, still announces a later change once.
func accessChange(dependencies Dependencies, run core.Run, state compaction.State) (string, error) {
	latest := state.Latest
	access := prompt.Access{Tools: latest.Context.Tools, Discovery: session.Context{}}
	if latest.LocalSettings != nil && len(latest.LocalSettings.Captured) > 0 {
		if err := json.Unmarshal(latest.LocalSettings.Captured, &access.Discovery); err != nil {
			return "", err
		}
	}
	access.Discovery.Dir = run.WorkDir
	skills, err := dependencies.Store.SkillCatalog(context.Background(), run.Conversation)
	if err != nil {
		return "", err
	}
	for _, skill := range skills {
		if !skill.DisableModelInvocation {
			access.Discovery.Skills = append(access.Discovery.Skills, skill)
		}
	}
	role := core.RolePrimary
	if run.RootRunID != "" {
		role = core.RoleSubagent
	}
	access.Rules = prompt.Rules{
		Directory: run.WorkDir,
		Commands:  access.Discovery.Commands,
		Settings:  latest.Context.Settings,
		Role:      role,
		Subagents: core.SubagentSettings{MaxSubagents: latest.Context.Settings.MaxSubagents},
	}
	return prompt.AccessChange(state.Frozen, state.Notes, access), nil
}

// describeSession makes each compaction during the run repeat what the run's bash_session holds. The compaction removes the scripts that made the state from the history, but the state itself stays. Secrets are removed as from the output of a command, because a directory can have one in its name.
func describeSession(loop *core.Loop, modelTool core.Tool) {
	compactor, ok := loop.Compactor.(*compaction.Compactor)
	tool, real := modelTool.(bash.Tool)
	if !ok || !real || tool.Session == "" {
		return
	}
	compactor.SetSession(func() string {
		note := bashsession.Note(tool.Session)
		if note == "" || tool.Secrets == nil {
			return note
		}
		return textutil.RedactSecrets(note, tool.Secrets())
	})
}

// compactionNotices reports each compaction on stderr and keeps the list the run's result reports. It ignores every other event, so an explicit compaction, which shows no answer, uses it as the loop's whole observer.
type compactionNotices struct {
	core.NoObserver
	presentation *output.Presentation
	quiet        bool
	compactions  []core.Compaction
}

// Compacted keeps the compaction for the run's result and shows its notice.
func (notices *compactionNotices) Compacted(compacted core.Compaction) {
	notices.compactions = append(notices.compactions, compacted)
	if !notices.quiet {
		_ = notices.presentation.Line(output.Metadata, compactionNotice(compacted))
	}
}

// compactionView is one entry of the compactions field of a run's JSON result. CheckpointBytes is null without a provider compaction, and CheckpointReason is null unless a model that enables provider compaction compacted without one.
type compactionView struct {
	EventID          string  `json:"event_id"`
	Cause            string  `json:"cause"`
	EstimateBefore   int64   `json:"estimate_before"`
	EstimateAfter    int64   `json:"estimate_after"`
	CheckpointBytes  *int    `json:"checkpoint_bytes"`
	CheckpointReason *string `json:"checkpoint_reason"`
}

// compactionsJSON is the compactions field of a run's JSON result: always a list, so a consumer can count compactions without checking for a missing field.
func compactionsJSON(compactions []core.Compaction) []compactionView {
	views := make([]compactionView, len(compactions))
	for index, compaction := range compactions {
		view := compactionView{EventID: compaction.EventID, Cause: compaction.Cause, EstimateBefore: compaction.EstimateBefore, EstimateAfter: compaction.EstimateAfter}
		if compaction.CheckpointBytes > 0 {
			view.CheckpointBytes = &compaction.CheckpointBytes
		}
		if compaction.CheckpointReason != "" {
			view.CheckpointReason = &compaction.CheckpointReason
		}
		views[index] = view
	}
	return views
}
