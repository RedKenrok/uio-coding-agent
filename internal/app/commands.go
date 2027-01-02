package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/discovery"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/report"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/search"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/usecase"
)

// conversationCommand adapts a handler that needs a conversation into a command run function.
func conversationCommand(handler func(*invocation, store.Conversation) error) func(*invocation) error {
	return func(invocation *invocation) error {
		return withConversation(invocation, func(conversation store.Conversation) error {
			return handler(invocation, conversation)
		})
	}
}

// withConversation runs handler on the conversation the command selects. Handlers that are closures use it instead of conversationCommand because they already hold the invocation, and a parameter named invocation would hide the invocation type inside the closure.
func withConversation(invocation *invocation, handler func(store.Conversation) error) error {
	conversation, err := selectConversation(invocation)
	if err != nil || conversation == nil {
		return err
	}
	return handler(*conversation)
}

// handleActiveRuns uses the same project boundary as list without selecting a conversation.
func handleActiveRuns(invocation *invocation) error {
	project, err := selectedProject(invocation.options.Project)
	if err != nil {
		return err
	}
	rootRunID := ""
	if invocation.parent != nil {
		rootRunID = invocation.parent.Run
	}
	return invocation.reporter().ActiveRuns(invocation.ctx, project, rootRunID, invocation.options.Name)
}

// handleList lists conversations or active runs (--active), or attaches the shell to one when continue names it.
func handleList(invocation *invocation) error {
	ctx, conversationStore, options := invocation.ctx, invocation.store, invocation.options
	if options.Command == "continue" {
		var conversation store.Conversation
		var err error
		if options.Last {
			project, projectErr := selectedProject(true)
			if projectErr != nil {
				return projectErr
			}
			conversation, err = conversationStore.ContinueMatching(ctx, invocation.route, report.ProjectMatcher(project))
			if errors.Is(err, store.ErrNotFound) {
				return exitcode.With(core.ExitUsage, errors.New("no conversation found for this project; start one with uio \"PROMPT\""))
			}
		} else {
			conversation, err = conversationStore.Continue(ctx, invocation.route, options.Conversation)
		}
		if err != nil {
			return exitcode.With(core.ExitUsage, err)
		}
		return invocation.reporter().Conversation(conversation, fmt.Sprintf("Now using %s, last active %s.", report.ConversationLabel(ctx, conversationStore, conversation), report.Ago(conversation.LastActive, time.Now())))
	}
	if options.Active {
		return handleActiveRuns(invocation)
	}
	project, err := selectedProject(options.Project)
	if err != nil {
		return err
	}
	return invocation.reporter().List(ctx, invocation.route.Key, project)
}

// handleInit prints the shell integration snippet for zsh, bash or fish and reconciles any stale per-PID prompt cache file for the invoking shell without creating storage.
func handleInit(invocation *invocation) error {
	if invocation.dataDirectoryError == nil && invocation.route.Owner != nil && invocation.route.Owner.PID > 0 {
		label := store.FastAttachedLabel(invocation.dataDirectory, invocation.route.Key)
		store.WritePromptCacheFile(invocation.dataDirectory, invocation.route.Owner.PID, label)
	}
	return invocation.presentation.Print(initScript(invocation.options.Shell, invocation.commands))
}

// syncPromptCache updates the pure-shell prompt cache files after commands that can change a shell's attached conversation or label.
func syncPromptCache(invocation *invocation) {
	if invocation.store == nil || invocation.dataDirectoryError != nil || invocation.parent != nil {
		return
	}
	switch invocation.options.Command {
	case "prompt", "clear", "continue", "fork", "rewind":
		invocation.store.SyncPromptCache(context.Background(), invocation.dataDirectory, invocation.route, false)
	case "name", "delete", "restore", "cleanup":
		invocation.store.SyncPromptCache(context.Background(), invocation.dataDirectory, invocation.route, true)
	}
}

// handleName names the conversation attached to this shell, so it can be found again by name instead of by ID.
func handleName(invocation *invocation) error {
	ctx, conversationStore, options := invocation.ctx, invocation.store, invocation.options
	conversation, err := chosenConversation(invocation, errors.New("no conversation is attached to this shell; start one with uio \"PROMPT\", or name another with -c REF"))
	if err != nil {
		return err
	}
	if err = conversationStore.Name(ctx, conversation.ID, options.NewName); err != nil {
		return exitcode.With(exitcode.For(ctx, err, core.ExitUsage), err)
	}
	conversation.Name = options.NewName
	return invocation.reporter().Conversation(conversation, "Named this conversation "+options.NewName+".")
}

// handleClear attaches the shell to a new, empty conversation.
func handleClear(invocation *invocation) error {
	ctx, conversationStore := invocation.ctx, invocation.store
	conversation, err := conversationStore.Clear(ctx, invocation.route)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	return invocation.reporter().Conversation(conversation, "Started a new conversation ("+report.ConversationLabel(ctx, conversationStore, conversation)+"). The previous one is kept: uio continue -")
}

// handleStatus shows the selected conversation, its context usage and cost, lists its model requests with --requests, or refreshes its AGENTS.md files for the next prompt with --refresh.
func handleStatus(invocation *invocation, conversation store.Conversation) error {
	if invocation.options.Refresh {
		return usecase.RefreshInstructions(invocation.ctx, invocation.dependencies(), conversation)
	}
	if invocation.options.Requests {
		if invocation.parent != nil && conversation.Origin != "subagent" && conversation.ID != invocation.parent.Conversation {
			return exitcode.With(core.ExitRefused, agentRefusal("uio status --requests outside your subagents"))
		}
		return invocation.reporter().History(invocation.ctx, conversation, "usage", false)
	}
	shell := invocation.conversationSandbox(conversation)
	instructions := statusInstructions(invocation, conversation)
	contextReport, err := buildStatusContext(invocation, conversation)
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	detailContext := invocation.options.ContextFiles || invocation.options.Instructions
	var cleanup *report.CleanupStatus
	// Avoid opening a write maintenance connection when inspecting --files or --instructions read-only.
	if !detailContext && invocation.store != nil {
		cleanup = usecase.CleanupStatus(invocation.ctx, invocation.dependencies(), conversation.ID)
	}
	return invocation.reporter().Status(invocation.ctx, conversation, shell, instructions, contextReport, detailContext, cleanup, "")
}

// sandboxState checks the shell sandbox that a prompt from here would get. Without tools no command runs, so the sandbox counts as off.
func (invocation *invocation) sandboxState() sandbox.State {
	settings := invocation.catalog.Sandbox
	workDirectory, _ := os.Getwd()
	return sandbox.Describe(settings.Enabled && invocation.catalog.Tools.Enabled, invocation.sandboxOptions(settings, workDirectory))
}

// sandboxOptions are the options that a prompt in workDirectory builds its sandbox from, as far as Describe looks at them.
func (invocation *invocation) sandboxOptions(settings config.SandboxSettings, workDirectory string) sandbox.Options {
	options := settings.Options(workDirectory, invocation.dataDirectory)
	if invocation.store != nil {
		options.OtherProjects = usecase.OtherProjects(invocation.dependencies())
	}
	return options
}

// conversationSandbox describes the shell sandbox that the next prompt of conversation gets.
func (invocation *invocation) conversationSandbox(conversation store.Conversation) sandbox.State {
	if invocation.store != nil && conversation.WorkDir != "" {
		snapshot, err := invocation.store.SettingsSnapshot(invocation.ctx, conversation.ID)
		if err == nil && snapshot != nil {
			loaded, loadErr := config.LoadProject(snapshot.ProjectPath)
			if loadErr == nil {
				loadErr = loaded.ResolveSettings(snapshot.StartValues(), config.Overrides{})
			}
			if loadErr == nil {
				return sandbox.Describe(loaded.Sandbox.Enabled && loaded.Tools.Enabled, invocation.sandboxOptions(loaded.Sandbox, conversation.WorkDir))
			}
		}
	}
	return invocation.sandboxState()
}

// handleLast uses inspection so retrieving an answer never creates storage or needs the original project.
func handleLast(invocation *invocation) error {
	reference := invocation.options.Conversation
	if invocation.store == nil {
		return exitcode.With(core.ExitUsage, missingConversation(store.ErrNotFound, reference, ""))
	}
	scope := ""
	if invocation.parent != nil {
		scope = invocation.parent.Conversation
	}
	conversation, err := invocation.store.Inspect(invocation.ctx, invocation.route, reference, scope)
	if err != nil {
		return exitcode.With(core.ExitUsage, missingConversation(err, reference, ""))
	}
	return invocation.reporter().Last(invocation.ctx, conversation, invocation.options.Run)
}

// handleHistory prints one conversation, or with "history --runs" compares the runs of several. When stdout is a terminal and PAGER is set, non-JSON output for a person is piped through PAGER.
func handleHistory(invocation *invocation) error {
	if !invocation.options.JSON && invocation.parent == nil && invocation.presentation.Terminal() {
		if pager := os.Getenv("PAGER"); pager != "" {
			if finish, started := invocation.presentation.StartPager(pager); started {
				err := runHistory(invocation)
				waitErr := finish()
				if err != nil {
					return err
				}
				return waitErr
			}
		}
	}
	return runHistory(invocation)
}

// runHistory writes the selected history view to the invocation's presentation.
func runHistory(invocation *invocation) error {
	if invocation.options.HistoryView != "runs" {
		return withConversation(invocation, func(conversation store.Conversation) error {
			options := invocation.options
			if options.Settings && invocation.parent != nil {
				return exitcode.With(core.ExitRefused, agentRefusal("uio history --events --settings"))
			}
			if options.Limit != 0 || options.After != "" || options.Run != "" || invocation.parent != nil && options.HistoryView != "reasoning" {
				return invocation.reporter().HistoryPage(invocation.ctx, conversation, options.HistoryView, options.Run, options.After, options.Limit)
			}
			return invocation.reporter().History(invocation.ctx, conversation, invocation.options.HistoryView, options.Settings)
		})
	}
	if invocation.options.HistoryView == "runs" && invocation.options.Run != "" {
		conversationID := ""
		if len(invocation.options.Conversations) == 1 {
			invocation.options.Conversation = invocation.options.Conversations[0]
			conversation, err := selectConversation(invocation)
			if err != nil || conversation == nil {
				return err
			}
			conversationID = conversation.ID
		}
		return invocation.reporter().RunLookup(invocation.ctx, invocation.options.Run, conversationID)
	}
	references := invocation.options.Conversations
	if len(references) == 0 {
		// Without a reference, the attached conversation is compared with nothing, which still lists its runs.
		references = []string{""}
	}
	var conversations []store.Conversation
	for _, reference := range references {
		invocation.options.Conversation = reference
		conversation, err := selectConversation(invocation)
		if err != nil || conversation == nil {
			return err
		}
		if !slices.ContainsFunc(conversations, func(seen store.Conversation) bool { return seen.ID == conversation.ID }) {
			conversations = append(conversations, *conversation)
		}
	}
	return invocation.reporter().Runs(invocation.ctx, invocation.catalog, conversations)
}

// handleUsage totals the stored requests per period, or with "usage cache" by their prompt cache miss reason.
func handleUsage(invocation *invocation) error {
	options := invocation.options
	if options.UsageCache {
		return invocation.reporter().Usage(invocation.ctx)
	}
	return invocation.reporter().UsagePeriods(invocation.ctx, report.UsageOptions{By: options.UsageBy, Since: options.UsageSince, From: options.Since})
}

// handleSearch lists the conversations that mention every word of the query (or every match inside one conversation when -c REF is given). With --project it keeps those started inside the project around the working directory.
func handleSearch(invocation *invocation) error {
	options := invocation.options
	query, err := search.Parse(options.Query)
	if err != nil {
		return exitcode.With(core.ExitUsage, err)
	}
	project, err := selectedProject(options.Project)
	if err != nil {
		return err
	}
	if invocation.parent != nil {
		return invocation.reporter().SearchFamily(invocation.ctx, query, project, options.Commands, options.After, options.Limit)
	}
	if options.Conversation != "" {
		if options.Project {
			return exitcode.With(core.ExitUsage, errors.New("search -c cannot be combined with --project"))
		}
		if invocation.store == nil {
			return exitcode.With(core.ExitUsage, missingConversation(store.ErrNotFound, options.Conversation, ""))
		}
		conversation, selectErr := invocation.store.Select(invocation.ctx, invocation.route, store.Selection{Ref: options.Conversation}, false)
		if selectErr != nil {
			return exitcode.With(core.ExitUsage, missingConversation(selectErr, options.Conversation, ""))
		}
		return invocation.reporter().SearchConversation(invocation.ctx, conversation, query, options.Commands, options.After, options.Limit)
	}
	return invocation.reporter().Search(invocation.ctx, query, project, options.Commands, options.After, options.Limit)
}

// selectedProject uses the invoking shell rather than the attached conversation, which can belong to another project.
func selectedProject(filter bool) (string, error) {
	if !filter {
		return "", nil
	}
	directory, err := os.Getwd()
	if err != nil {
		return "", exitcode.With(core.ExitFailure, err)
	}
	paths, err := discovery.Project(directory)
	if err != nil {
		return "", exitcode.With(core.ExitFailure, err)
	}
	return paths.Boundary, nil
}

// selectConversation resolves the conversation a command acts on: a child of the verified parent run for an agent, the shell's attached or referenced conversation for a person.
func selectConversation(invocation *invocation) (*store.Conversation, error) {
	ctx, conversationStore, options, parent := invocation.ctx, invocation.store, invocation.options, invocation.parent
	if conversationStore == nil {
		if options.Command == "status" && options.Conversation == "" && options.Name == "" {
			return nil, invocation.reporter().Write(report.NoConversation, func() error {
				invocation.presentation.Println("No conversation attached. Use uio \"PROMPT\".")
				return nil
			})
		}
		return nil, exitcode.With(core.ExitUsage, missingConversation(store.ErrNotFound, options.Conversation, options.Name))
	}
	if options.Command == "status" && (options.ContextFiles || options.Instructions) {
		scope := ""
		if parent != nil {
			scope = parent.Scope
			if options.Conversation == "" {
				options.Conversation = parent.Conversation
			}
		}
		conversation, err := conversationStore.Inspect(ctx, invocation.route, options.Conversation, scope)
		if err == nil {
			return &conversation, nil
		}
		if errors.Is(err, store.ErrNotFound) && options.Conversation == "" && options.Name == "" && parent == nil {
			return nil, invocation.reporter().Write(report.NoConversation, func() error {
				invocation.presentation.Println("No conversation attached. Use uio \"PROMPT\".")
				return nil
			})
		}
		return nil, exitcode.With(core.ExitUsage, missingConversation(err, options.Conversation, options.Name))
	}
	var conversation store.Conversation
	var err error
	selection := store.Selection{Ref: options.Conversation, Name: options.Name, New: options.New}
	switch {
	case parent != nil && options.Command == "prompt":
		conversation, err = conversationStore.SelectNested(ctx, *parent, selection)
	case parent != nil:
		conversation, err = conversationStore.Scoped(ctx, options.Conversation, parent.Scope)
	default:
		conversation, err = conversationStore.Select(ctx, invocation.route, selection, options.Command == "prompt")
	}
	if err == nil {
		return &conversation, nil
	}
	if parent != nil && errors.Is(err, store.ErrNotFound) {
		return nil, exitcode.With(core.ExitUsage, errors.New("no matching conversation in this scope"))
	}
	if options.Command == "status" && errors.Is(err, store.ErrNotFound) {
		return nil, invocation.reporter().Write(report.NoConversation, func() error {
			invocation.presentation.Println("No conversation attached. Use uio \"PROMPT\".")
			return nil
		})
	}
	return nil, exitcode.With(core.ExitUsage, missingConversation(err, options.Conversation, options.Name))
}

// missingConversation words a failed selection for the user. A reference that matches nothing already names itself, but the shell's attached conversation and a name are looked up without a reference, so their miss would otherwise reach the user as the database driver's "no rows in result set".
func missingConversation(err error, reference, name string) error {
	var notFound *store.NotFoundError
	if !errors.Is(err, store.ErrNotFound) || errors.As(err, &notFound) || reference != "" {
		return err
	}
	if name != "" {
		return fmt.Errorf("no conversation is named %q; run \"uio list\" to see them", name)
	}
	return errors.New("no conversation is attached to this shell; start one with uio \"PROMPT\", or pick one from \"uio list\"")
}
