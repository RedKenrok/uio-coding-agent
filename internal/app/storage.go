package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/RedKenrok/uio-coding-agent/internal/cli"
	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/discovery"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/measure"
	"github.com/RedKenrok/uio-coding-agent/internal/models"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/procinfo"
	"github.com/RedKenrok/uio-coding-agent/internal/prompt"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/usecase"
)

// storeOptions gives the store the prompt contract new conversations freeze and the operating system it asks about owner processes. Read-only opens never admit a message, so they pass an empty contract.
func storeOptions(hold core.PauseFunc, contract store.Prompt) store.Options {
	return store.Options{Pause: hold, Prompt: contract, Processes: procinfo.System{}}
}

// agentContext returns the verified parent run when an agent's Bash tool started this process.
func agentContext(ctx context.Context, conversationStore *store.Store) (*store.Parent, error) {
	return usecase.AgentContext(ctx, conversationStore, procinfo.System{}, os.Getpid(), os.Getenv("UIO_PARENT"))
}

// exists reports whether path can be stat-ed, which is how callers tell a missing database from an unreadable one that a later open reports properly.
func exists(path string) bool { _, err := os.Stat(path); return err == nil }

// openStorage loads the settings the command runs with, opens the database and verifies whether an agent's Bash tool started this process.
func openStorage(invocation *invocation) error {
	ctx, options := invocation.ctx, &invocation.options
	if invocation.dataDirectoryError != nil {
		return exitcode.With(core.ExitFailure, invocation.dataDirectoryError)
	}
	if options.Command == "prompt" && options.Conversation == "" && !options.New && options.Name == "" {
		options.Conversation = os.Getenv("UIO_CONVERSATION")
		invocation.conversationFromEnvironment = options.Conversation != ""
	}
	if options.Command == "prompt" && options.Conversation != "" && (options.New || options.Name != "") {
		return exitcode.With(core.ExitUsage, errors.New("UIO_CONVERSATION conflicts with --new or --name"))
	}
	// A prompt --dry-run must never create uio.db or open a write connection.
	if options.Command == "prompt" && options.DryRun {
		if exists(filepath.Join(invocation.dataDirectory, "uio.db")) {
			if err := openInspection(invocation); err != nil {
				return err
			}
		}
		catalog, snapshot, err := invocationConfig(ctx, *options, invocation.route, invocation.store)
		if err != nil {
			return exitcode.With(core.ExitUsage, err)
		}
		if err = resolveSettings(&catalog, snapshot, *options); err != nil {
			return exitcode.With(core.ExitUsage, err)
		}
		invocation.catalog, invocation.snapshot = catalog, snapshot
		invocation.presentation.Configure(catalog.Output.Theme, invocation.parent == nil && !options.JSON)
		return nil
	}
	// A continued prompt or compaction reads its pinned settings from the database it opens anyway, so that database is opened once, before the settings are known. Every SQLite connection loads the whole schema when it opens, so a separate read-only connection for the settings would repeat that work on every invocation. A new conversation has no pinned settings, but one that an agent starts is held to the sandbox of its root run, which is also read from the database.
	if (options.Command == "prompt" || options.Command == "compact" || options.Command == "retry") && (!options.New || invocation.route.Agent) && exists(filepath.Join(invocation.dataDirectory, "uio.db")) {
		if err := openDatabase(invocation, store.Prompt{}); err != nil {
			return err
		}
	}
	settingsDone := measure.Begin(ctx, "settings")
	catalog, snapshot, err := invocationConfig(ctx, *options, invocation.route, invocation.store)
	settingsDone()
	if err != nil {
		return exitcode.With(core.ExitUsage, err)
	}
	invocation.presentation.Configure(catalog.Output.Theme, !options.JSON)
	for _, warning := range catalog.Warnings {
		_ = invocation.presentation.Line(output.Warning, "uio: "+warning)
	}
	if err = resolveSettings(&catalog, snapshot, *options); err != nil {
		return exitcode.With(core.ExitUsage, err)
	}
	contract := prompt.Contract(catalog.Tools.MaxParallel)
	if invocation.store == nil {
		if err = openDatabase(invocation, contract); err != nil {
			return err
		}
	} else {
		invocation.store.UsePrompt(contract)
	}
	conversationStore := invocation.store
	invocation.catalog, invocation.snapshot = catalog, snapshot
	if invocation.parent, err = verifiedParent(ctx, &invocation.route, conversationStore); err != nil {
		return err
	}
	if invocation.parent != nil && options.Conversation == "" && (options.Command == "status" || options.Command == "history") {
		options.Conversation = invocation.parent.Conversation
	}
	// Output for a parent run is read by the agent, not a person, so it stays plain.
	invocation.presentation.Configure(catalog.Output.Theme, invocation.parent == nil && !options.JSON)
	return nil
}

// resolveSettings puts the flags of the command over the loaded settings, with the start values of the conversation between them when the command runs the conversation: a prompt, a retry or a compaction. The verbosity of the start is for the progress of prompts, so a compaction leaves it out. Other commands describe or change conversations with the settings as they are.
func resolveSettings(catalog *models.Catalog, snapshot *store.LocalSettings, options cli.Options) error {
	var start []core.StartValue
	switch options.Command {
	case "prompt", "retry":
		start = snapshot.StartValues()
	case "compact":
		start = slices.DeleteFunc(slices.Clone(snapshot.StartValues()), func(value core.StartValue) bool { return value.Key == "output.verbosity" })
	}
	err := catalog.ResolveSettings(start, options.Overrides)
	showSettingsWarnings(catalog.Warnings)
	return err
}

// reloadStarted loads the settings, project file and start values of a conversation that another prompt started after this command loaded its own.
func reloadStarted(invocation *invocation, conversationID string) (usecase.Reloaded, error) {
	options := invocation.options
	options.Conversation, options.Name, options.New = conversationID, "", false
	scope := ""
	if invocation.parent != nil {
		scope = invocation.parent.Scope
	}
	conversation, err := invocation.store.Inspect(invocation.ctx, invocation.route, conversationID, scope)
	if err != nil {
		return usecase.Reloaded{}, exitcode.With(core.ExitFailure, err)
	}
	catalog, snapshot, err := invocationConfig(invocation.ctx, options, invocation.route, invocation.store)
	if err == nil {
		err = resolveSettings(&catalog, snapshot, options)
	}
	if err != nil {
		return usecase.Reloaded{}, exitcode.With(core.ExitUsage, err)
	}
	invocation.catalog, invocation.snapshot = catalog, snapshot
	if err = childPrompt(invocation); err != nil {
		return usecase.Reloaded{}, err
	}
	return usecase.Reloaded{Dependencies: invocation.dependencies(), Conversation: conversation, Snapshot: snapshot}, nil
}

// openDatabase opens the read-write database into the invocation, which closes it.
func openDatabase(invocation *invocation, contract store.Prompt) error {
	storageDone := measure.Begin(invocation.ctx, "database_open")
	options := storeOptions(invocation.pause, contract)
	options.Notice = func(text string) { _ = invocation.presentation.Line(output.Warning, "uio: "+text) }
	conversationStore, err := store.Open(invocation.ctx, invocation.dataDirectory, options)
	storageDone()
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	invocation.store = conversationStore
	return nil
}

// verifiedParent finds the run whose Bash tool started this process. A tool that claimed the process through UIO_PARENT without a verifiable run is refused, because the agent policy could not be enforced. A hint from an ancestor's name alone is dropped instead, because an editor that uio --edit started or a script named uio-something belongs to a person.
func verifiedParent(ctx context.Context, route *procinfo.Route, conversationStore *store.Store) (*store.Parent, error) {
	parent, err := agentContext(ctx, conversationStore)
	if err != nil {
		return nil, exitcode.With(core.ExitRefused, err)
	}
	if route.Agent && parent == nil {
		if route.Claimed {
			return nil, exitcode.With(core.ExitRefused, errors.New("agent ancestry could not be verified"))
		}
		route.Agent = false
	}
	return parent, nil
}

// openInspection opens existing storage read-only, so settings and active run reports never create a database. Without one there is no conversation to inspect and no parent run to verify.
func openInspection(invocation *invocation) error {
	ctx, options := invocation.ctx, invocation.options
	if invocation.dataDirectoryError != nil {
		return exitcode.With(core.ExitFailure, invocation.dataDirectoryError)
	}
	conversationStore, err := store.OpenRead(ctx, invocation.dataDirectory, storeOptions(nil, store.Prompt{}))
	if err != nil {
		if invocation.route.Claimed {
			return exitcode.With(core.ExitRefused, errors.New("agent ancestry could not be verified from existing storage"))
		}
		// Without storage there is no open run, so a name hint alone was a person.
		invocation.route.Agent = false
		// Only missing storage means idle. A failed inspection must not hide active work.
		if options.Command == "list" && options.Active && !errors.Is(err, os.ErrNotExist) {
			return exitcode.With(core.ExitFailure, err)
		}
		if options.Conversation != "" {
			return exitcode.With(core.ExitUsage, fmt.Errorf("conversation %q was not found in existing storage", options.Conversation))
		}
		return nil
	}
	// A first writer can leave an empty file before it commits the schema. There is no parent or work to inspect yet.
	if options.Command == "list" && options.Active {
		ready, err := conversationStore.Initialized(ctx)
		if err != nil || !ready {
			_ = conversationStore.Close()
			if err != nil {
				return exitcode.With(core.ExitFailure, err)
			}
			return nil
		}
	}
	invocation.store = conversationStore
	parent, err := verifiedParent(ctx, &invocation.route, conversationStore)
	if err != nil {
		return err
	}
	if invocation.parent, err = conversationStore.InspectionParent(ctx, parent); err != nil {
		return exitcode.With(core.ExitRefused, err)
	}
	return nil
}

// identifyAgent verifies, read-only, the parent run of a process that the routing hint says an agent started. It never creates a database, so it adds one open and an ancestry walk inside agent runs and nothing for people. A diagnostic command reports an unverifiable parent itself and continues without one.
func identifyAgent(invocation *invocation, diagnostic bool) error {
	unverified := exitcode.With(core.ExitRefused, errors.New("agent ancestry could not be verified"))
	if invocation.dataDirectoryError != nil || !exists(filepath.Join(invocation.dataDirectory, "uio.db")) {
		// Without storage there is no open run, so a name hint alone was a person.
		if diagnostic || !invocation.route.Claimed {
			invocation.route.Agent = invocation.route.Claimed
			return nil
		}
		return unverified
	}
	conversationStore, err := store.OpenRead(invocation.ctx, invocation.dataDirectory, storeOptions(nil, store.Prompt{}))
	if err != nil {
		if diagnostic {
			return nil
		}
		return unverified
	}
	invocation.store = conversationStore
	parent, err := verifiedParent(invocation.ctx, &invocation.route, conversationStore)
	if err != nil && !diagnostic {
		return err
	}
	invocation.parent = parent
	return nil
}

// modelsStorage opens storage for listing, which may refresh credentials kept there. A refresh writes only the downloaded catalog and needs no conversation storage.
func modelsStorage(invocation *invocation) error {
	if invocation.options.Refresh {
		return nil
	}
	return openStorage(invocation)
}

// invocationConfig previews the settings layer a prompt or compaction will use, before bounded input is read. A continued conversation keeps the project file its first message selected; conversationStore is the open database when one already exists, and nil otherwise.
func invocationConfig(ctx context.Context, options cli.Options, route procinfo.Route, conversationStore *store.Store) (models.Catalog, *store.LocalSettings, error) {
	workingDirectory, err := os.Getwd()
	if err != nil {
		return models.Catalog{}, nil, err
	}
	if conversationStore != nil {
		parent, err := agentContext(ctx, conversationStore)
		if err != nil {
			return models.Catalog{}, nil, err
		}
		conversation, snapshot, err := pinnedSettings(ctx, options, route, conversationStore, parent)
		if err != nil {
			return models.Catalog{}, nil, err
		}
		if snapshot != nil {
			loaded, err := config.LoadProject(snapshot.ProjectPath)
			// Checks and hooks are not part of the request bytes, so a conversation that started before its project file existed still runs the ones added later. A subagent never adopts a file, for the reason given below.
			if err == nil && snapshot.ProjectPath == "" && parent == nil && conversation != nil {
				err = adoptCommands(&loaded, conversation.WorkDir)
			}
			// A follow-up to a subagent runs under the present root run, which can be stricter than the run that started the subagent.
			if err == nil && parent != nil {
				err = holdToRootSandbox(ctx, conversationStore, &loaded, *parent)
			}
			catalog, err := withCatalog(loaded, err)
			return catalog, snapshot, err
		}
		// A new subagent takes the settings file of its root conversation, never one found from its own folder: it runs outside the shell sandbox, and a sandboxed command could have written a looser file into the folder it starts the subagent in. The user trusted the root's file, which the sandbox keeps commands from changing.
		if parent != nil {
			root, err := conversationStore.SettingsSnapshot(ctx, parent.Conversation)
			if err != nil {
				return models.Catalog{}, nil, err
			}
			project := ""
			if root != nil {
				project = root.ProjectPath
			}
			loaded, err := config.LoadDirectoryWithProject(workingDirectory, project)
			if err == nil {
				err = holdToRootSandbox(ctx, conversationStore, &loaded, *parent)
			}
			catalog, err := withCatalog(loaded, err)
			return catalog, nil, err
		}
		// A fork moved with --here pins the new folder before its first local message, so discover settings from that folder even when invoked via -c from elsewhere.
		if conversation != nil && conversation.WorkDir != "" {
			catalog, err := withCatalog(config.LoadDirectory(conversation.WorkDir))
			return catalog, nil, err
		}
	}
	catalog, err := withCatalog(config.LoadDirectory(workingDirectory))
	return catalog, nil, err
}

// holdToRootSandbox gives a subagent the sandbox its root run has, including the flags of that run. A root run without stored settings cannot say what it allows, so its subagents are refused.
func holdToRootSandbox(ctx context.Context, conversationStore *store.Store, loaded *config.Loaded, parent store.Parent) error {
	root, err := conversationStore.SettingsSnapshot(ctx, parent.Conversation)
	if err != nil {
		return err
	}
	if root == nil || root.RunID != parent.Run || len(root.Effective) == 0 {
		return errors.New("cannot verify the sandbox settings of the root run")
	}
	loaded.HoldToRootSandbox(root.Effective, parent.Run)
	return nil
}

// settingsWarnings shows each warning about a settings file once per process, because one command can load its settings more than once. runPresented sets the presentation before a command loads settings.
var settingsWarnings struct {
	sync.Mutex
	presentation *output.Presentation
	shown        map[string]bool
}

// showSettingsWarnings prints the warnings that this process has not shown yet.
func showSettingsWarnings(warnings []string) {
	settingsWarnings.Lock()
	defer settingsWarnings.Unlock()
	for _, warning := range warnings {
		if settingsWarnings.presentation != nil && !settingsWarnings.shown[warning] {
			if settingsWarnings.shown == nil {
				settingsWarnings.shown = map[string]bool{}
			}
			settingsWarnings.shown[warning] = true
			_ = settingsWarnings.presentation.Line(output.Warning, "uio: "+textutil.Redact(warning))
		}
	}
}

// withCatalog resolves the model catalog of settings that loaded without an error, so a command holds its settings and the models they select as one value.
func withCatalog(settings config.Loaded, err error) (models.Catalog, error) {
	showSettingsWarnings(settings.Warnings)
	if err != nil {
		return models.Catalog{Loaded: settings}, err
	}
	return models.Load(settings)
}

// adoptCommands loads the project file that the pinned folder has now, if any, and takes its checks and hooks into loaded.
func adoptCommands(loaded *config.Loaded, pinnedDirectory string) error {
	// A missing folder is reported by the prompt itself, with advice on what to do.
	if !exists(pinnedDirectory) {
		return nil
	}
	paths, err := discovery.Locate(pinnedDirectory)
	if err != nil {
		return err
	}
	project, err := config.ProjectPaths(paths)
	if err != nil || project == "" {
		return err
	}
	current, err := config.LoadProject(project)
	if err != nil {
		return err
	}
	loaded.AdoptCommands(current)
	return nil
}

// pinnedSettings returns the conversation the command continues and its latest settings snapshot in the current project, or nil when it starts a new one.
func pinnedSettings(ctx context.Context, options cli.Options, route procinfo.Route, conversationStore *store.Store, parent *store.Parent) (*store.Conversation, *store.LocalSettings, error) {
	reference := options.Conversation
	if options.Name != "" {
		reference = options.Name
	}
	scope := ""
	if parent != nil {
		scope = parent.Scope
	}
	// A subagent prompt without a reference starts a new child, which has no settings snapshot yet; looking up an empty reference would select the parent instead. For --new it would select the conversation attached to the shell.
	if options.New || parent != nil && reference == "" {
		return nil, nil, nil
	}
	conversation, err := conversationStore.Inspect(ctx, route, reference, scope)
	if err == nil && conversation.WorkDir != "" {
		snapshot, err := conversationStore.SettingsSnapshot(ctx, conversation.ID)
		return &conversation, snapshot, err
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) && parent == nil {
		return nil, nil, err
	}
	return nil, nil, nil
}

// openAgentInspection opens storage read-only when an agent may have started this process, and reports whether one did. A process that only had a hint from an ancestor's name belongs to a person, who gets the normal opener for upgrades and recovery instead.
func openAgentInspection(invocation *invocation) (bool, error) {
	if !invocation.route.Agent {
		return false, openStorage(invocation)
	}
	if err := openInspection(invocation); err != nil {
		return false, err
	}
	if invocation.parent != nil {
		return true, nil
	}
	if invocation.store != nil {
		// Only reads were made on this connection; closing it is cleanup before the normal opener.
		_ = invocation.store.Close()
		invocation.store = nil
	}
	return false, openStorage(invocation)
}

// openList keeps active-run inspection read-only without creating storage, while plain list uses openReports.
func openList(invocation *invocation) error {
	if invocation.options.Active {
		return openInspection(invocation)
	}
	return openReports(invocation)
}

// openStatus avoids creating storage when no database exists yet, validates settings before returning, and uses read-only inspection for --files/--instructions so inspecting context never writes to storage. --refresh writes a notice under a lease, so it opens read-write storage.
func openStatus(invocation *invocation) error {
	if invocation.options.Refresh {
		return openStorage(invocation)
	}
	if invocation.options.ContextFiles || invocation.options.Instructions || !exists(filepath.Join(invocation.dataDirectory, "uio.db")) {
		if err := openInspection(invocation); err != nil {
			return err
		}
		if invocation.parent != nil && invocation.store != nil {
			return pinInspectionSettings(invocation)
		}
		catalog, snapshot, err := invocationConfig(invocation.ctx, invocation.options, invocation.route, invocation.store)
		if err != nil {
			return exitcode.With(core.ExitUsage, err)
		}
		invocation.catalog, invocation.snapshot = catalog, snapshot
		invocation.presentation.Configure(catalog.Output.Theme, !invocation.options.JSON)
		return nil
	}
	return openReports(invocation)
}

// openReports keeps agent reads off the write connection and uses the agent's pinned project rather than settings found under a tool-selected directory. Single-run lookups (history --runs --run RUN_ID) always open read-only so they never create storage or trigger recovery.
func openReports(invocation *invocation) error {
	if invocation.options.Command == "history" && invocation.options.HistoryView == "runs" && invocation.options.Run != "" {
		return openInspection(invocation)
	}
	if agent, err := openAgentInspection(invocation); err != nil || !agent {
		return err
	}
	return pinInspectionSettings(invocation)
}

// pinInspectionSettings loads the settings that the inspecting agent's own run was admitted with: its pinned project file.
func pinInspectionSettings(invocation *invocation) error {
	settings, err := invocation.store.SettingsSnapshot(invocation.ctx, invocation.parent.Conversation)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	if settings == nil || settings.RunID != invocation.parent.Run {
		return exitcode.With(core.ExitRefused, errors.New("cannot verify the settings of this run"))
	}
	invocation.snapshot = settings
	if invocation.catalog, err = withCatalog(config.LoadProject(settings.ProjectPath)); err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	return nil
}
