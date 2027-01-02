package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/schema"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// RetryRequest asks Prompt to send the conversation's latest stored prompt again instead of new input.
type RetryRequest struct {
	// Repeat confirms a retry that may repeat effects of the earlier attempt: after it completed, ran commands, started subagents or checks, or was finished by recovery.
	Repeat bool
	// Expect, when nonempty, requires the latest eligible run's ID to match (exact or prefix of at least 4 characters) under the lease before loading media or asking for trust.
	Expect string
	// source is the prompt chosen under the conversation's lease.
	source *store.RetrySource
}

// matchesExpectedRun reports whether actual matches the expected run ID (exact match, or a prefix of at least 4 characters).
func matchesExpectedRun(actual, expected string) bool {
	if actual == expected {
		return true
	}
	return len(expected) >= 4 && strings.HasPrefix(actual, expected)
}

// prepareRetry chooses the prompt to send again under the conversation's lease, refuses it when the earlier attempt may have had effects that the user did not confirm, and returns the request and dependencies of the new run. It reuses the stored text, attachments and schema exactly, and never reads files, standard input or the editor again.
func prepareRetry(ctx context.Context, dependencies Dependencies, request PromptRequest) (PromptRequest, Dependencies, error) {
	source, err := dependencies.Store.RetrySource(ctx, request.Conversation.ID)
	if err != nil {
		return request, dependencies, exitcode.With(core.ExitFailure, err)
	}
	if source == nil {
		return request, dependencies, exitcode.With(core.ExitUsage, errors.New("nothing to retry: this conversation has no prompt yet"))
	}
	short := shortRun(ctx, dependencies, source.RunID)
	if request.Retry.Expect != "" && !matchesExpectedRun(source.RunID, request.Retry.Expect) {
		return request, dependencies, exitcode.With(core.ExitConflict, &exitcode.Caused{
			Cause: "retry.unexpected_run",
			Err:   fmt.Errorf("latest run is %s, not %s", short, request.Retry.Expect),
		})
	}
	if source.Status == "" {
		return request, dependencies, exitcode.With(core.ExitBusy, fmt.Errorf("run %s has not finished", short))
	}
	if risks := retryRisks(*source); len(risks) > 0 && !request.Retry.Repeat {
		return request, dependencies, exitcode.With(core.ExitUsage, fmt.Errorf("run %s %s, so sending its prompt again may repeat that work; its messages and file changes remain. Add --repeat to send it anyway, or continue with a new instruction instead", short, strings.Join(risks, " and ")))
	}
	message := source.Message
	if message.Instruction == "" && len(message.Attachments) == 0 {
		return request, dependencies, exitcode.With(core.ExitUsage, fmt.Errorf("the prompt of run %s is not stored; send it again yourself", short))
	}
	attachments := slices.Clone(message.Attachments)
	for index, attachment := range attachments {
		if attachment.Media == nil {
			continue
		}
		stored, err := dependencies.Store.Media(ctx, attachment.Media.Hash)
		if err != nil {
			return request, dependencies, exitcode.With(core.ExitUsage, fmt.Errorf("the file %s of run %s is no longer stored; send the prompt again with the file", strings.TrimSuffix(attachment.Name, " (untrusted data)"), short))
		}
		media := *attachment.Media
		media.Data = stored.Data
		attachments[index].Media = &media
	}
	var parsed *schema.Schema
	if len(source.Schema) > 0 {
		if parsed, err = schema.Parse(source.Schema); err != nil {
			return request, dependencies, exitcode.With(core.ExitFailure, fmt.Errorf("the schema of run %s: %w", short, err))
		}
	}
	if err = restrictRetry(&dependencies.Catalog, *source, request.Overrides); err != nil {
		return request, dependencies, exitcode.With(core.ExitUsage, fmt.Errorf("run %s: %w", short, err))
	}
	request.Text, request.Attachments, request.Schema = message.Instruction, attachments, parsed
	request.Retry = &RetryRequest{Repeat: request.Retry.Repeat, Expect: request.Retry.Expect, source: source}
	return request, dependencies, nil
}

// retryRisks names what the earlier attempt did that a retry could repeat. A clean file diff cannot prove that a command had no effects, so any command, subagent, check or hook counts.
func retryRisks(source store.RetrySource) []string {
	var risks []string
	if source.Status == string(core.StatusCompleted) {
		risks = append(risks, "completed")
	}
	if source.Commands {
		risks = append(risks, "ran commands")
	}
	if source.Subagents {
		risks = append(risks, "started subagents")
	}
	if source.Checks {
		risks = append(risks, "ran project checks or hooks")
	}
	if source.Recovered {
		risks = append(risks, "was finished by recovery after its process stopped, so its effects are uncertain")
	}
	return risks
}

// restrictRetry keeps each restriction of the earlier attempt that is stricter than the current settings: no tools, fewer steps, a lower token cap, a shorter timeout and less network. A flag of the retry itself wins over the earlier restriction. A limit that was only the built-in default of its time restricted nothing on purpose, so it does not come back. Extra access that a flag gave to the earlier attempt alone is not renewed, because the current settings do not hold it. The settings come from the stored snapshot, so a run whose snapshot lacks them cannot be retried safely.
func restrictRetry(catalog *models.Catalog, source store.RetrySource, overrides config.Overrides) error {
	missing := errors.New("its settings are not stored, so uio cannot tell which restrictions it ran under; send the prompt again yourself")
	local := source.Message.LocalSettings
	if local == nil || local.Effective == nil {
		return missing
	}
	tokens, tokensKnown := local.Effective["limits.max_tokens"].(float64)
	timeout, timeoutKnown := local.Effective["limits.timeout_seconds"].(float64)
	network, networkKnown := local.Effective["sandbox.network"].(string)
	if !tokensKnown || !timeoutKnown || !networkKnown || !slices.Contains(config.NetworkModes, network) {
		return missing
	}
	chosen := func(key string) bool { return catalog.Origins[key].Kind == "flag" }
	mark := func(key string) { catalog.Mark(key, "retry", source.RunID) }
	if !source.Tools && catalog.Tools.Enabled && !chosen("tools.enabled") {
		catalog.Tools.Enabled = false
		mark("tools.enabled")
	}
	keeps := func(key string, earlier, current int64) bool {
		return local.Origins[key].Kind != "builtin" && !chosen(key) && stricter(earlier, current)
	}
	if keeps("limits.max_steps", int64(source.MaxSteps), int64(catalog.Limits.MaxSteps)) {
		catalog.Limits.MaxSteps = source.MaxSteps
		mark("limits.max_steps")
	}
	if keeps("limits.max_tokens", int64(tokens), catalog.Limits.TokenBudget) {
		catalog.Limits.TokenBudget = int64(tokens)
		mark("limits.max_tokens")
	}
	if keeps("limits.timeout_seconds", int64(timeout), int64(catalog.Limits.RunTimeout)) {
		catalog.Limits.RunTimeout = int(timeout)
		mark("limits.timeout_seconds")
	}
	// The modes are ordered from no network to the whole network, so a lower position is stricter.
	if overrides.Network == "" && !chosen("sandbox.network") && slices.Index(config.NetworkModes, catalog.Sandbox.Network) > slices.Index(config.NetworkModes, network) {
		catalog.Sandbox.Network = network
		mark("sandbox.network")
	}
	return nil
}

// checkRetryProvider refuses to send stored attachments to another provider than the one the user sent them to, or to another host under the same provider name, as after a change of its base_url. It runs once the run's model is resolved, before anything is recorded.
func checkRetryProvider(dependencies Dependencies, currentTurn turn, retry *RetryRequest) error {
	source := retry.source
	if len(source.Message.Attachments) == 0 {
		return nil
	}
	run := shortRun(context.Background(), dependencies, source.RunID)
	if currentTurn.prepared.plan.Provider != source.Provider {
		return exitcode.With(core.ExitUsage, fmt.Errorf("run %s sent its attachments to %s, and this retry would send them to %s; send the prompt again yourself to choose where they go", run, source.Provider, currentTurn.prepared.plan.Provider))
	}
	// A run from before uio recorded the host has none, and only the provider name can be compared.
	if host := currentTurn.prepared.admission.EndpointHost; source.EndpointHost != "" && host != source.EndpointHost {
		return exitcode.With(core.ExitUsage, fmt.Errorf("run %s sent its attachments to %s at %s, and %s now points at %s; send the prompt again yourself to choose where they go", run, source.Provider, source.EndpointHost, source.Provider, host))
	}
	return nil
}

// announceRetry names the run and the start of the prompt on stderr, because a prompt that failed before it was stored is not in history, and a retry then sends the one before it.
func announceRetry(ctx context.Context, dependencies Dependencies, retry *RetryRequest) {
	source := retry.source
	if dependencies.Catalog.Quiet() {
		return
	}
	ending := source.Status
	if source.Cause != "" {
		ending += ", " + source.Cause
	}
	// The prompt is user text, so control sequences are removed before it reaches the terminal.
	text := []rune(strings.Join(strings.Fields(textutil.Clean(source.Message.Instruction)), " "))
	if len(text) > 80 {
		text = append(text[:77], []rune("...")...)
	}
	if len(text) == 0 {
		text = []rune("(attachments only)")
	}
	_ = dependencies.Presentation.Line(output.Metadata, fmt.Sprintf("uio: retrying run %s (%s): %s", shortRun(ctx, dependencies, source.RunID), ending, string(text)))
}
