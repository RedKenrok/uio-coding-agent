package usecase

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/applypatch"
	"github.com/RedKenrok/uio-coding-agent/internal/bashsession"
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/netproxy"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/prompt"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/anthropic"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/gemini"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/openaiauth"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/openaichat"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/openairesponses"
	"github.com/RedKenrok/uio-coding-agent/internal/provider/transport"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/tokens"
	"github.com/RedKenrok/uio-coding-agent/internal/tools/bash"
)

// maxTracedAttempts bounds the transport attempts kept for verbose output, so a run that retries without end cannot grow memory without limit.
const maxTracedAttempts = 1024

// newProvider builds the provider adapter of prepared's protocol for the run. catalog is passed apart from the dependencies because a summary request uses the same settings with tools disabled.
func newProvider(dependencies Dependencies, catalog models.Catalog, run core.Run, prepared preparedRun, maxOutput int, readyCallback func(), connectionCallback func(time.Duration)) core.Provider {
	dataDirectory, conversationStore := dependencies.DataDirectory, dependencies.Store
	endpoint, providerName, modelID, effort, capability := prepared.endpoint, prepared.plan.Provider, prepared.plan.ModelID, prepared.effort, prepared.plan.Capability
	options := transport.Options{
		URL:           endpoint.URL,
		Key:           os.Getenv(endpoint.KeyEnv),
		KeyEnv:        endpoint.KeyEnv,
		KeyCommand:    endpoint.KeyCommand != "",
		Model:         modelID,
		ProviderName:  providerName,
		Effort:        effort,
		MaxOutput:     maxOutput,
		ResponseBytes: catalog.Limits.ResponseBytes,
		ContextWindow: capability.Context,
		Density:       effectiveDensity(conversationStore, prepared.plan.Model, capability.Tokenizer),
		Tools:         catalog.Tools.Enabled,
		WireEffort:    capability.EffortMap[effort],
		Schema:        prepared.schema,
		Ready:         readyCallback,
		Connection:    connectionCallback,
		Pause:         dependencies.at,
	}
	if endpoint.KeyCommand != "" || (endpoint.KeyEnv == "" && endpoint.KeyFile != "") {
		options.Key = ""
		options.KeyFunc = func(resolveCtx context.Context) (string, error) {
			return prepared.keys.resolve(resolveCtx, providerName, endpoint)
		}
	}
	if presentation := dependencies.Presentation; presentation != nil {
		options.Retrying = func(reason string, delay time.Duration, next, total int) {
			// Whole seconds, rounded up, because a wait shown as 0s would look like no wait at all.
			seconds := int((delay + time.Second - 1) / time.Second)
			_ = presentation.Line(output.Warning, fmt.Sprintf("uio: %s; retrying in %ds (attempt %d of %d)", reason, seconds, next, total))
		}
	}
	options.ReadsImages, options.ReadsDocuments = capability.ImageInput == "supported", capability.PDFInput == "supported"
	if (options.ReadsImages || options.ReadsDocuments) && conversationStore != nil {
		options.Media = conversationStore.Media
		options.MediaMeta = conversationStore.MediaMeta
		options.MediaStream = conversationStore.OpenMedia
	}
	if traces := prepared.traces; traces != nil {
		options.Trace = func(trace transport.TraceAttempt) {
			if len(*traces) < maxTracedAttempts {
				*traces = append(*traces, trace)
			}
		}
	}
	if providerName == models.FakeProvider && dependencies.FakeProvider != nil {
		return dependencies.FakeProvider(options, prepared.instruction)
	}
	switch run.Protocol {
	case core.ProtocolChat:
		return &openaichat.Provider{
			Options:           options,
			ParallelToolCalls: endpoint.Chat.ParallelToolCalls,
			IncludeUsage:      endpoint.Chat.IncludeUsage,
			ReplayFields:      endpoint.ReplayFields,
			EffortParameter:   endpoint.Chat.EffortField(),
			OutputTokenField:  endpoint.Chat.OutputField(),
			CacheTTL:          prepared.plan.CacheTTL,
			CacheBreakpoints:  capability.CacheBreakpoints,
			SendCacheKey:      endpoint.Chat.CacheKeyField() == "standard",
			DocumentPart:      endpoint.Chat.DocumentField(),
			GeminiUsage:       endpoint.Chat.UnreportedCache == "zero",
		}
	case core.ProtocolAnthropic:
		return &anthropic.Provider{Options: options, Thinking: capability.Thinking, ToolChoice: capability.ToolChoice, CacheTTL: prepared.plan.CacheTTL, CacheBreakpoints: capability.CacheBreakpoints}
	case core.ProtocolGemini:
		return &gemini.Provider{Options: options, ReasoningSummary: catalog.Output.ReasoningSummary}
	}
	responses := &openairesponses.Provider{Options: options, Subscription: endpoint.Auth == config.AuthChatGPT, ReasoningSummary: catalog.Output.ReasoningSummary}
	if responses.Subscription {
		manager := openaiauth.Manager{Dir: dataDirectory, Store: conversationStore, Obtained: func(access, refresh string) {
			prepared.keys.add("ChatGPT access token", access)
			prepared.keys.add("ChatGPT refresh token", refresh)
		}}
		responses.Token = manager.Access
	}
	return responses
}

// newTool builds the Bash tool of a run. A run of the fake provider uses the dependencies' fake tool instead when there is one.
func newTool(dependencies Dependencies, prepared preparedRun, linkDirectory, workDirectory string, shell *bash.Sandbox, files *bash.OutputFiles) core.Tool {
	if prepared.plan.Provider == models.FakeProvider && dependencies.FakeTool != nil {
		return dependencies.FakeTool
	}
	catalog := dependencies.Catalog
	limits := catalog.Limits
	// Secret scanning is deferred inside runSecrets' sync.OnceValue until the first command executes, so answer-only runs perform no scan.
	secrets := runSecrets(catalog.Settings, workDirectory, shell)
	return bash.Tool{
		Enabled:       catalog.Tools.Enabled,
		Timeout:       time.Duration(catalog.Tools.TimeoutSeconds) * time.Second,
		Delegating:    delegating(dependencies.Store),
		StoreBytes:    limits.ToolStore,
		ModelTokens:   catalog.Tools.OutputTokens,
		Tokenizer:     tokens.Family(prepared.plan.Capability.Tokenizer),
		TotalBytes:    limits.ToolTotal,
		WaitForEdits:  catalog.Tools.CheckOrder == "wait",
		Minify:        catalog.Tools.MinifyOutput,
		Images:        prepared.plan.Capability.ImageInput == "supported",
		PDFs:          prepared.plan.Capability.PDFInput == "supported",
		ImageResize:   prepared.plan.Capability.ImageResize,
		ShrinkImages:  catalog.Tools.ShrinkImages,
		LinkDirectory: linkDirectory,
		EditFormat:    runEditFormat(catalog.Settings, prepared.plan),
		Sandbox:       shell,
		KeyVariables:  keyVariables(catalog.Settings),
		Secrets:       func() []textutil.Secret { return prepared.keys.with(secrets()) },
		Files:         files,
	}
}

// outputFiles opens the folder for the whole output of a run's commands, and returns it with the folder itself, for the sandbox policy, and the cleanup that removes it once the commands have ended. A run without tools has none. A folder that cannot be made only means that results name no file, so it is not an error of the run.
func outputFiles(dependencies Dependencies, catalog models.Catalog, run core.Run) (*bash.OutputFiles, string, func()) {
	if !catalog.Tools.Enabled || dependencies.DataDirectory == "" {
		return nil, "", func() {}
	}
	folder, path, err := sandbox.MakeOutput(dependencies.DataDirectory, run.ID)
	if err != nil {
		return nil, "", func() {}
	}
	remove := func() { _ = sandbox.RemoveOutput(folder, path) }
	files, err := bash.NewOutputFiles(path, catalog.Limits.OutputFiles)
	if err != nil {
		remove()
		return nil, "", func() {}
	}
	return files, folder, func() {
		_ = files.Close()
		remove()
	}
}

// delegating reports whether an unfinished subagent of a run has its owner process in a given process group, which is how the Bash tool knows that a command it supervises is a subagent still at work. A failed query counts as no subagent, so the command timeout still applies.
func delegating(conversationStore *store.Store) func(context.Context, string, int) bool {
	return func(ctx context.Context, run string, group int) bool {
		owners, err := conversationStore.OpenSubagentOwners(ctx, run)
		if err != nil {
			return false
		}
		for _, owner := range owners {
			if procinfo.InGroup(owner, group) {
				return true
			}
		}
		return false
	}
}

// forModel gives a tool what only the calls of the model need: the names of the declared tools, and the folder of the run's bash_session. It returns the tool with the cleanup for after the last command. Only the commands of the model get a session: the state is a script that a sandboxed command can write, and a user's hook would run it outside the sandbox. In the sandbox, the folder lies in the private temporary folder and goes with it.
func forModel(dependencies Dependencies, catalog models.Catalog, run core.Run, shell *bash.Sandbox, tool core.Tool) (core.Tool, func()) {
	real, ok := tool.(bash.Tool)
	if !ok {
		return tool, func() {}
	}
	real.Declared = func() []string {
		// A failed query only makes the answer to an unknown tool name bash alone.
		_, declaration, _ := dependencies.Store.FrozenTools(context.Background(), run.Conversation)
		return prompt.ToolNames(declaration)
	}
	if !catalog.Tools.Enabled || !catalog.Tools.BashSession || dependencies.DataDirectory == "" {
		return real, func() {}
	}
	if shell != nil {
		if shell.Problem == "" {
			real.Session = filepath.Join(shell.Policy.Temporary, bashsession.Name)
		}
		return real, func() {}
	}
	real.Session = sandbox.SessionFolder(dependencies.DataDirectory, run.ID)
	return real, func() { _ = sandbox.Remove(real.Session) }
}

// keyVariables names the variables that hold the keys of every configured provider, not only the run's, because a command could send any of them elsewhere.
func keyVariables(settings config.Settings) []string {
	var names []string
	for _, endpoint := range settings.Providers {
		if endpoint.KeyEnv != "" {
			names = append(names, endpoint.KeyEnv)
		}
	}
	return names
}

// shellSandbox builds the shell sandbox of a run when the settings turn it on, with the cleanup that removes the run's temporary folder once its commands have ended. When the sandbox cannot run here, the returned sandbox carries the problem, so every tool call is refused instead of running without it, and the user sees why at once.
func shellSandbox(dependencies Dependencies, catalog models.Catalog, run core.Run, linkDirectory, outputFolder string) (*bash.Sandbox, func()) {
	settings := catalog.Sandbox
	if !settings.Enabled || !catalog.Tools.Enabled || dependencies.DataDirectory == "" {
		return nil, func() {}
	}
	// The settings were validated when they were loaded, so an error here cannot happen, and off is the safe reading anyway.
	network, _ := sandbox.ParseNetwork(settings.Network)
	problem := sandbox.Check().Problem
	var policy sandbox.Policy
	var proxy *netproxy.Proxy
	if problem == "" {
		executable, err := os.Executable()
		proxyPort := 0
		if err == nil && network == sandbox.NetworkProxy {
			if proxy, err = netproxy.Start(AllowedDomains(settings)); err == nil {
				proxyPort = proxy.Port()
			}
		}
		if err == nil {
			options := settings.Options(run.WorkDir, dependencies.DataDirectory)
			options.Run, options.Output, options.Executable, options.LinkDirectory, options.ProxyPort = run.ID, outputFolder, executable, linkDirectory, proxyPort
			options.Reach = dependencies.Reach
			options.OtherProjects = OtherProjects(dependencies.Store)
			options.ProviderKeyEnvs = keyVariables(catalog.Settings)
			options.UserPassEnvExact = catalog.UserPassEnv()
			policy, err = sandbox.Build(options)
		}
		if err == nil {
			// Later runs must know what these commands could change, so no command starts before the folders are stored.
			err = dependencies.Store.RecordSandboxFolders(context.Background(), policy.ChangeableFolders())
			if err != nil {
				_ = policy.RemoveTemporary()
			}
		}
		var refusedRoot *sandbox.RootError
		if errors.As(err, &refusedRoot) {
			problem = refusedRoot.Error()
		} else if err != nil {
			problem = "it could not be prepared (" + err.Error() + ")"
		}
	}
	if problem != "" {
		if proxy != nil {
			_ = proxy.Close()
		}
		_ = dependencies.Presentation.Line(output.Warning, "uio: commands will not run: the shell sandbox is on, but "+problem+". To run commands without the sandbox at your own risk: uio settings set sandbox.enabled false")
		return &bash.Sandbox{Problem: problem}, func() {}
	}
	if ignored := sandbox.IgnoredRepository(run.WorkDir); ignored != "" && claimNotice(dependencies.DataDirectory, policy.Root, "ignored-repository-noticed") {
		_ = dependencies.Presentation.Line(output.Warning, "uio: the Git repository in "+ignored+" covers your home folder, so commands can change only "+policy.Root+".")
	}
	if len(policy.LeftOut) > 0 && claimNotice(dependencies.DataDirectory, policy.Root, "left-out-noticed") {
		names := make([]string, 0, len(policy.LeftOut))
		for _, item := range policy.LeftOut {
			names = append(names, item.String())
		}
		_ = dependencies.Presentation.Line(output.Warning, "uio: commands cannot read "+shortList(names)+", because commands of a run could have changed the link. uio doctor says what to do.")
	}
	return &bash.Sandbox{Policy: policy, Proxy: proxy}, func() {
		if proxy != nil {
			_ = proxy.Close()
		}
		_ = policy.RemoveTemporary()
	}
}

// AllowedDomains are the hosts the proxy network mode lets commands reach: the built-in package registries unless sandbox.builtin_domains is false, and sandbox.allowed_domains.
func AllowedDomains(settings config.SandboxSettings) []string {
	var domains []string
	if settings.BuiltinDomains {
		domains = append(domains, netproxy.BuiltinDomains...)
	}
	return append(domains, settings.AllowedDomains...)
}

// sandboxSummary is the model's description of the shell sandbox, or nothing when commands run without it.
func sandboxSummary(settings config.Settings) string {
	if !settings.Sandbox.Enabled {
		return ""
	}
	return prompt.SandboxSummary(prompt.Sandbox{
		Network:        settings.Sandbox.Network,
		BuiltinDomains: settings.Sandbox.BuiltinDomains,
		AllowedDomains: settings.Sandbox.AllowedDomains,
		ReadPaths:      settings.Sandbox.ReadPaths,
		WritePaths:     settings.Sandbox.WritePaths,
	})
}

// expandAll expands the leading "~/" of every path.
func expandAll(paths []string) []string {
	expanded := make([]string, 0, len(paths))
	for _, path := range paths {
		expanded = append(expanded, config.ExpandHome(path))
	}
	return expanded
}

// editFormat is the model's edit_format with the default filled in, so the guidance and apply_patch --help always show one format first. Without a record value, Claude models get search_replace, the written form of the exact replacement they are trained on, and every other model gets apply_patch: OpenAI models are trained on that envelope, and in live runs other models edited about as well with either format. A Claude model is recognized by its name or its tokenizer, so it is found behind any provider, such as OpenRouter.
func editFormat(plan models.RunPlan) string {
	if plan.Capability.EditFormat != "" {
		return plan.Capability.EditFormat
	}
	if plan.Capability.Tokenizer == "claude" || strings.Contains(strings.ToLower(plan.ModelID), "claude") {
		return string(applypatch.FormatSearchReplace)
	}
	return string(applypatch.FormatApplyPatch)
}

// runEditFormat is the edit format a run records and passes to its commands: the model's, or none when the settings leave apply_patch out.
func runEditFormat(settings config.Settings, plan models.RunPlan) string {
	if !settings.Tools.ApplyPatch {
		return string(applypatch.FormatNone)
	}
	return editFormat(plan)
}

// linkCommands makes the links to this binary for a run that can use Bash: uio, and apply_patch and bash_session unless their settings are false. A failure only costs the short names, so it is a warning rather than an error.
func linkCommands(dependencies Dependencies, catalog models.Catalog) string {
	if !catalog.Tools.Enabled || dependencies.DataDirectory == "" {
		return ""
	}
	directory, err := makeLinks(dependencies.DataDirectory, catalog.Tools.ApplyPatch, catalog.Tools.BashSession)
	if err != nil {
		_ = dependencies.Presentation.Line(output.Warning, "uio: uio and its commands could not be linked for this run ("+err.Error()+"); commands find uio only where PATH has it, and bash_session does not work.")
		return ""
	}
	return directory
}
