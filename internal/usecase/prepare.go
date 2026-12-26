package usecase

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/baseurl"
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/models/listing"
	"github.com/RedKenrok/uio-coding-agent/internal/prompt"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/openaiauth"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// preparedRun is a run resolved from settings but not yet admitted: the admission to record and the plan, effort and endpoint that build its provider.
type preparedRun struct {
	catalog   models.Catalog
	admission core.Admission
	plan      models.RunPlan
	effort    string
	endpoint  config.Endpoint
	// instruction is the prompt the scripted fake provider answers; a compaction has none.
	instruction string
	// traces collects the transport attempts that verbose output prints after the run; nil collects nothing.
	traces *[]transport.TraceAttempt
	// schema is the canonical --schema that requests carry in the protocol's structured output field, or nil when the run has none or the model reads it from the message.
	schema []byte
	// autoModelNote is printed once on stderr when uio picked a default provider from available credentials because no model was explicitly configured.
	autoModelNote string
	// carried is what the conversation keeps from its earlier prompts.
	carried store.Carried
	// keys holds the credentials that the run's providers resolved. Copies of the prepared run share it, so the Bash tool also knows those of a compaction request.
	keys *resolvedKeys
}

// prepareRun resolves the model, limits and delegation policy of the next run on the leased run. A subagent inherits its root's limits and may not delegate further.
func prepareRun(ctx context.Context, dependencies Dependencies, overrides config.Overrides, conversation store.Conversation, run core.Run) (preparedRun, error) {
	return prepareRunWithLookup(ctx, dependencies, overrides, conversation, run, true)
}

// prepareRunWithLookup resolves the model, limits and delegation policy of a run. allowModelLookup permits querying oiu's /v1/models endpoint when oiu is auto-selected and has no fresh cached listing yet; --dry-run sets it to false so previews never contact a provider.
func prepareRunWithLookup(ctx context.Context, dependencies Dependencies, overrides config.Overrides, conversation store.Conversation, run core.Run, allowModelLookup bool) (preparedRun, error) {
	admission := core.Admission{Run: run}
	catalog, parent := dependencies.Catalog, dependencies.Parent
	if parent != nil && parent.Model == "" {
		return preparedRun{}, exitcode.With(core.ExitRefused, errors.New("verified root selection policy is missing"))
	}
	var previousModel, previousEffort string
	var carried store.Carried
	var err error
	if dependencies.Store != nil && conversation.ID != "" {
		previousModel, previousEffort, err = dependencies.Store.Choice(ctx, conversation.ID)
		if err == nil {
			carried, err = dependencies.Store.Carried(ctx, conversation.ID)
		}
		if err != nil {
			return preparedRun{}, exitcode.With(core.ExitFailure, err)
		}
	}
	PrimaryChoice(&catalog.Loaded, overrides, previousModel, previousEffort, carried.Subagents, conversation.ID, parent)
	autoModelNote := ""
	if parent == nil && previousModel == "" && overrides.Model == nil && !catalog.Present("model") {
		chosenModel, reason, fromCredentials := config.ChooseDefaultModel(catalog.Loaded, openaiauth.HasCredentials(dependencies.DataDirectory))
		if fromCredentials {
			if chosenModel == config.OIUProviderName+"/" {
				resolvedModel, err := resolveOIUDefaultModel(ctx, &catalog, allowModelLookup)
				if err != nil {
					return preparedRun{}, err
				}
				chosenModel = resolvedModel
			}
			catalog.Model = chosenModel
			catalog.Mark("model", "credentials", reason)
			autoModelNote = fmt.Sprintf("uio: using %s (from %s); pin it with: uio settings set model %s", chosenModel, reason, chosenModel)
		}
	}
	effort := catalog.Effort
	plan, err := catalog.Plan(catalog.Model, effort)
	if err != nil {
		if parent != nil && !errors.Is(err, models.ErrCacheTTL) {
			err = fmt.Errorf("%w; supply a supported --effort or start a fresh child", err)
		}
		return preparedRun{}, exitcode.With(core.ExitUsage, err)
	}
	model, capability := plan.Model, plan.Capability
	endpoint := catalog.Providers[plan.Provider]
	admission.Protocol = plan.Protocol
	if admission.Protocol != core.ProtocolResponses && admission.Protocol != core.ProtocolChat && admission.Protocol != core.ProtocolAnthropic && admission.Protocol != core.ProtocolGemini {
		return preparedRun{}, exitcode.With(core.ExitUsage, fmt.Errorf("unsupported protocol %s", admission.Protocol))
	}
	if catalog.Tools.Enabled && capability.ToolSupport == "unsupported" {
		return preparedRun{}, exitcode.With(core.ExitUsage, errors.New("this model profile does not support tools; use --tools=off"))
	}
	admission.Model = model
	admission.Effort = effort
	admission.EndpointHost = baseurl.Host(endpoint.URL)
	admission.Cache = plan.CachePolicy()
	admission.ToolsDeclared = models.DeclaresTools(capability)
	admission.ToolNamespace = endpoint.Auth == config.AuthChatGPT
	admission.AllowUnknownUsage = endpoint.Chat.IncludeUsage != nil && !*endpoint.Chat.IncludeUsage
	if admission.AllowUnknownUsage && (catalog.Limits.TokenBudget > 0 || parent != nil) {
		return preparedRun{}, exitcode.With(core.ExitUsage, errors.New("include_usage=false requires an unbudgeted primary run"))
	}
	admission.TokenLimit = catalog.Limits.TokenBudget
	admission.MaxSteps = catalog.Limits.MaxSteps
	admission.Role = core.RolePrimary
	admission.SubagentTokenLimit = catalog.Subagents.MaxTokens
	admission.MaxSubagents = catalog.Subagents.MaxCount
	if admission.AllowUnknownUsage {
		admission.MaxSubagents = 0
	}
	if parent == nil {
		admission.SubagentModel, admission.SubagentEffort, err = catalog.SubagentChoice(model, effort)
		if err != nil {
			return preparedRun{}, exitcode.With(core.ExitUsage, err)
		}
	} else {
		admission.Role = core.RoleSubagent
		admission.RootRunID = parent.Run
		admission.SubagentTokenLimit = 0
		admission.MaxSubagents = 0
	}

	admission.OmitImages = capability.ImageInput != "supported"
	admission.OmitDocuments = capability.PDFInput != "supported"
	admission.ReplayFingerprint = catalog.ReplayFingerprint(model, capability)
	return preparedRun{catalog: catalog, admission: admission, plan: plan, effort: effort, endpoint: endpoint, autoModelNote: autoModelNote, carried: carried, keys: &resolvedKeys{}}, nil
}

// resolveOIUDefaultModel picks the first model served by oiu when oiu is auto-selected from discovery. It reuses a fresh cached listing when available and otherwise queries oiu's /v1/models endpoint and caches the result so deployed limits apply on the first prompt.
func resolveOIUDefaultModel(ctx context.Context, catalog *models.Catalog, allowModelLookup bool) (string, error) {
	listed := catalog.ListedModels(config.OIUProviderName)
	if generation, saved := catalog.ListingObservation(config.OIUProviderName); saved && !generation.Stale(time.Now()) && len(listed) > 0 {
		return config.OIUProviderName + "/" + listed[0], nil
	}
	if !allowModelLookup {
		if len(listed) > 0 {
			return config.OIUProviderName + "/" + listed[0], nil
		}
		return config.OIUProviderName + "/(first-listed-model)", nil
	}
	endpoint := catalog.Providers[config.OIUProviderName]
	key, err := config.ResolveAPIKey(ctx, config.OIUProviderName, endpoint)
	if err != nil {
		return "", exitcode.With(core.ExitProviderAccess, err)
	}
	generation, err := listing.Fetch(ctx, models.ProviderSource(config.OIUProviderName, endpoint), key, nil)
	if err != nil {
		return "", exitcode.With(core.ExitProviderRetry, err)
	}
	if len(generation.Models) == 0 {
		return "", exitcode.With(core.ExitUsage, errors.New("oiu lists no models; load a model in oiu or pass --model"))
	}
	if catalog.Path != "" && models.ValidateProviderData(generation) == nil {
		if writeErr := listing.Write(ctx, filepath.Dir(catalog.Path), generation, models.CatalogValidation()); writeErr == nil {
			if reloaded, loadErr := models.Load(catalog.Loaded); loadErr == nil {
				*catalog = reloaded
			}
		}
	}
	return config.OIUProviderName + "/" + generation.Models[0].ID, nil
}

// checkFrozenTools refuses a conversation whose frozen tool schema this build cannot honor. Requests declare the schema even while tool access is revoked, so the check applies to every run that declares tools. Summary generation sends no tools and does not call it.
func checkFrozenTools(ctx context.Context, conversationStore *store.Store, run core.Run, conversation string) error {
	if !run.ToolsDeclared {
		return nil
	}
	version, tools, err := conversationStore.FrozenTools(ctx, conversation)
	// A conversation without a frozen prompt freezes this build's contract at admission.
	if err == nil && version != 0 {
		err = prompt.CheckTools(version, tools)
	}
	if err != nil {
		return exitcode.With(core.ExitUsage, err)
	}
	return nil
}
