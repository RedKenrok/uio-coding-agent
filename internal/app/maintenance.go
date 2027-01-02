package app

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/cli"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/snapshot"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/usecase"
)

// chosenConversation is the conversation -c names, or else the one attached to this shell. missing words the error when the shell has none, in the terms of the command.
func chosenConversation(invocation *invocation, missing error) (store.Conversation, error) {
	reference := invocation.options.Conversation
	conversation, err := invocation.store.Select(invocation.ctx, invocation.route, store.Selection{Ref: reference}, false)
	switch {
	case err == nil:
		return conversation, nil
	case reference != "":
		return conversation, exitcode.With(core.ExitUsage, err)
	}
	return conversation, exitcode.With(core.ExitUsage, missing)
}

// handleCompact compacts the attached conversation now.
func handleCompact(invocation *invocation) error {
	conversation, err := chosenConversation(invocation, store.ErrNothingToCompact)
	if err != nil {
		return err
	}
	return usecase.Compact(invocation.ctx, invocation.dependencies(), conversation, invocation.options.Overrides, invocation.options.Focus)
}

// handleUndo undoes or redoes the file changes of a run of the attached conversation.
func handleUndo(invocation *invocation) error {
	conversation, err := fileConversation(invocation, "nothing to undo: this shell has no conversation")
	if err != nil {
		return err
	}
	options := invocation.options
	return usecase.Undo(invocation.ctx, invocation.dependencies(), conversation, usecase.UndoRequest{Redo: options.Command == "redo", Run: options.Run, DryRun: options.DryRun, Force: options.Force, Paths: options.Paths})
}

// handleRewind restores the files of a run and forks the conversation before that run, attaching this shell to the fork.
func handleRewind(invocation *invocation) error {
	conversation, err := chosenConversation(invocation, errors.New("nothing to rewind: this shell has no conversation"))
	if err != nil {
		return err
	}
	options := invocation.options
	return usecase.Rewind(invocation.ctx, invocation.dependencies(), conversation, usecase.RewindRequest{
		Run:    options.Run,
		DryRun: options.DryRun,
		Force:  options.Force,
		Route:  invocation.route,
	})
}

// handleDiff prints the file changes of a run of the attached conversation.
func handleDiff(invocation *invocation) error {
	conversation, err := fileConversation(invocation, "nothing to show: this shell has no conversation")
	if err != nil {
		return err
	}
	options := invocation.options
	return usecase.Diff(invocation.ctx, invocation.dependencies(), conversation, usecase.DiffRequest{Run: options.Run, All: options.All, Since: options.SinceRun, Until: options.Until, Format: diffFormat(options), NullTerminate: options.NullTerminate, Paths: options.Paths})
}

// diffFormat maps the view flags of diff to a snapshot format.
func diffFormat(options cli.Options) string {
	switch {
	case options.Stat:
		return snapshot.FormatStat
	case options.NameOnly:
		return snapshot.FormatNames
	}
	return snapshot.FormatPatch
}

// handleRetry sends the latest stored prompt of the chosen conversation again. Agents cannot retry, because a retry may repeat work that only the user can judge.
func handleRetry(invocation *invocation) error {
	if invocation.parent != nil {
		return exitcode.With(core.ExitRefused, agentRefusal("uio retry"))
	}
	conversation, err := chosenConversation(invocation, errors.New("nothing to retry: this shell has no conversation"))
	if err != nil {
		return err
	}
	options := invocation.options
	return usecase.Prompt(invocation.ctx, invocation.dependencies(), usecase.PromptRequest{
		Conversation: conversation,
		Implicit:     options.Conversation == "",
		Overrides:    options.Overrides,
		Trust:        options.Trust,
		Snapshot:     invocation.snapshot,
		Started:      invocation.startedAt,
		Wait:         time.Duration(options.WaitSeconds) * time.Second,
		Reload: func(conversationID string) (usecase.Reloaded, error) {
			return reloadStarted(invocation, conversationID)
		},
		Retry: &usecase.RetryRequest{Repeat: options.Repeat, Expect: options.ExpectRun},
	})
}

// handleMaintenance resolves the conversation that fork, delete or restore changes and runs that use case on it.
func handleMaintenance(invocation *invocation) error {
	ctx, conversationStore, route, options := invocation.ctx, invocation.store, invocation.route, invocation.options
	var conversation store.Conversation
	var err error
	switch options.Command {
	case "restore":
		conversation, err = conversationStore.ResolveDeleted(ctx, options.Conversation)
	case "fork":
		// Without -c, fork branches the shell's conversation, and a shell without one would otherwise surface the database's missing-row error.
		if conversation, err = chosenConversation(invocation, errors.New("nothing to fork: this shell has no conversation; choose one with -c REF")); err != nil {
			return err
		}
	default:
		conversation, err = conversationStore.Select(ctx, route, store.Selection{Ref: options.Conversation}, false)
		// A conversation deleted earlier can still be purged before cleanup removes it. Deleted conversations resolve by ID only, as for restore, because their names are released.
		if errors.Is(err, store.ErrNotFound) && options.Purge {
			if deleted, deletedErr := conversationStore.ResolveDeleted(ctx, options.Conversation); deletedErr == nil {
				conversation, err = deleted, nil
			}
		}
	}
	if err != nil {
		return exitcode.With(core.ExitUsage, err)
	}
	switch options.Command {
	case "fork":
		workDirectory := ""
		if options.Here {
			if workDirectory, err = os.Getwd(); err == nil {
				// The fork keeps the folder itself, like a new conversation.
				workDirectory, err = filepath.EvalSymlinks(workDirectory)
			}
			if err != nil {
				return exitcode.With(core.ExitFailure, err)
			}
		}
		return usecase.Fork(ctx, invocation.dependencies(), conversation, route, options.NewName, options.At, workDirectory)
	case "delete":
		return usecase.Delete(ctx, invocation.dependencies(), conversation, options.Purge)
	}
	return usecase.Restore(ctx, invocation.dependencies(), conversation, options.NewName, options.NewNameSet)
}

// handleCleanup applies the retention policy now, with the age of --older-than when given, and removes the request records of purged conversations.
func handleCleanup(invocation *invocation) error {
	options := invocation.options
	if options.ForgetFolder != "" {
		return usecase.ForgetFolder(invocation.ctx, invocation.dependencies(), options.ForgetFolder)
	}
	return usecase.Cleanup(invocation.ctx, invocation.dependencies(), options.DryRun, options.OlderThanHours, true)
}

// openFileReport keeps nested inspections on a read-only connection. People still use the normal opener for upgrades and recovery.
func openFileReport(invocation *invocation) error {
	_, err := openAgentInspection(invocation)
	return err
}

// fileConversation binds an agent to its verified run, not the invoking shell. The sandbox rules come from admission, never from a settings file in a tool-selected directory.
func fileConversation(invocation *invocation, missing string) (store.Conversation, error) {
	parent := invocation.parent
	if parent == nil {
		return chosenConversation(invocation, errors.New(missing))
	}
	conversation, err := invocation.store.Inspect(invocation.ctx, invocation.route, parent.Conversation, parent.Conversation)
	if err != nil {
		return conversation, exitcode.With(core.ExitRefused, err)
	}
	settings, err := invocation.store.SettingsSnapshot(invocation.ctx, conversation.ID)
	if err != nil {
		return conversation, exitcode.With(core.ExitRefused, err)
	}
	unverified := exitcode.With(core.ExitRefused, errors.New("cannot verify the active run's file access"))
	if settings == nil || settings.RunID != parent.Run {
		return conversation, unverified
	}
	invocation.snapshot = settings
	invocation.catalog.Sandbox.BuiltinHiddenFiles = true
	invocation.catalog.Sandbox.HiddenFiles = nil
	if value := settings.Effective["sandbox.hidden_files"]; value != nil {
		patterns, ok := value.([]any)
		if !ok {
			return conversation, unverified
		}
		for _, pattern := range patterns {
			name, ok := pattern.(string)
			if !ok {
				return conversation, unverified
			}
			invocation.catalog.Sandbox.HiddenFiles = append(invocation.catalog.Sandbox.HiddenFiles, name)
		}
	}
	return conversation, nil
}
