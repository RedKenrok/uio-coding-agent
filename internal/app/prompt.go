package app

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/output"
	"github.com/RedKenrok/uio-coding-agent/internal/schema"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/usecase"
)

// handlePrompt reads the prompt's input and sends it. Without a prompt or input it shows the attached conversation instead, with a hint on how to send one.
func handlePrompt(invocation *invocation) error {
	if err := childPrompt(invocation); err != nil {
		return err
	}
	// The schema is checked first, so a schema no provider could enforce fails before standard input is read.
	parsed, err := loadSchema(invocation.options.Schema)
	if err != nil {
		return exitcode.With(core.ExitUsage, err)
	}
	if invocation.options.DryRun {
		return handlePromptDryRun(invocation, parsed != nil)
	}
	// The editor opens before trust and before the conversation's lease is taken, so a long edit holds nothing that another prompt waits for.
	var edited *promptFile
	if invocation.options.Edit || invocation.options.EditFile != "" {
		if invocation.parent != nil {
			return exitcode.With(core.ExitRefused, errors.New("--edit needs a person at the editor; pass the prompt as an argument"))
		}
		if invocation.options.Prompt, edited, err = editPrompt(invocation.ctx, invocation.options, invocation.dataDirectory, invocation.presentation); err != nil {
			return err
		}
	}
	// Text written in the editor is never lost: until the prompt is stored in the conversation, a failure keeps the file and names it.
	stored := false
	defer func() {
		if !stored {
			edited.keep(invocation.presentation)
		}
	}()
	attachments, err := readInput(invocation.ctx, &invocation.options, invocation.catalog.Settings, invocation.presentation)
	if err != nil {
		return exitcode.With(exitcode.For(invocation.ctx, err, core.ExitUsage), err)
	}
	if invocation.options.Prompt == "" && len(attachments) == 0 {
		if parsed != nil {
			return exitcode.With(core.ExitUsage, errors.New("--schema requires a prompt"))
		}
		if invocation.options.Output != "" {
			return exitcode.With(core.ExitUsage, errors.New("--output requires a prompt"))
		}
		// Bare uio shows the attached conversation. A stream consumer or a caller that piped or attached input meant to send something, so empty input is their error, not a status report.
		if invocation.options.JSONStream || len(invocation.options.Files) > 0 || stdinHoldsInput(invocation.options) {
			return exitcode.With(core.ExitUsage, &exitcode.Caused{Cause: "input.empty", Err: errors.New("nothing to send: the prompt and its input are empty")})
		}
		invocation.options.Command = "status"
		hint := "Send a turn with uio \"PROMPT\"."
		if invocation.parent != nil {
			hint = agentStatusHint
		}
		return withConversation(invocation, func(conversation store.Conversation) error {
			shell := invocation.conversationSandbox(conversation)
			instructions := statusInstructions(invocation, conversation)
			contextReport, err := buildStatusContext(invocation, conversation)
			if err != nil {
				return exitcode.With(core.ExitFailure, err)
			}
			return invocation.reporter().Status(invocation.ctx, conversation, shell, instructions, contextReport, false, usecase.CleanupStatus(invocation.ctx, invocation.dependencies(), conversation.ID), hint)
		})
	}
	return withConversation(invocation, func(conversation store.Conversation) error {
		options := invocation.options
		return usecase.Prompt(invocation.ctx, invocation.dependencies(), usecase.PromptRequest{
			Conversation: conversation,
			Implicit:     (options.Conversation == "" || invocation.conversationFromEnvironment) && options.Name == "" && !options.New,
			Text:         options.Prompt,
			Attachments:  attachments,
			Overrides:    options.Overrides,
			Trust:        options.Trust,
			Snapshot:     invocation.snapshot,
			Reload: func(conversationID string) (usecase.Reloaded, error) {
				return reloadStarted(invocation, conversationID)
			},
			Started: invocation.startedAt,
			Schema:  parsed,
			Wait:    time.Duration(options.WaitSeconds) * time.Second,
			Admitted: func() {
				stored = true
				edited.release()
			},
		})
	})
}

// openRegular opens a file the user named for reading. It opens without blocking, so a named pipe without a writer or a device cannot stall the command before any deadline applies, and refuses anything that is not a regular file. A symbolic link to a regular file is followed.
func openRegular(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("not a regular file")
	}
	if err != nil {
		// Nothing was read; closing the handle is cleanup only.
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

// maxSchemaBytes bounds a schema file, so a wrong path such as a log file is refused instead of read whole.
const maxSchemaBytes = 1 << 20

// loadSchema reads and checks the --schema value before the run is admitted, so a schema no provider could enforce never costs a request. A value that starts with { is the schema itself, which keeps a one-off script self-contained; any other value is a file path.
func loadSchema(value string) (*schema.Schema, error) {
	if value == "" {
		return nil, nil
	}
	document := []byte(value)
	if strings.HasPrefix(strings.TrimSpace(value), "{") && len(document) > maxSchemaBytes {
		return nil, errors.New("--schema: the schema is larger than 1 MiB")
	}
	if !strings.HasPrefix(strings.TrimSpace(value), "{") {
		var file *os.File
		var err error
		if delegatedInputs.active {
			if delegatedInputs.schema == nil {
				return nil, errors.New("--schema: missing authorized schema descriptor")
			}
			file = delegatedInputs.schema
			if _, err = file.Seek(0, io.SeekStart); err != nil {
				return nil, fmt.Errorf("--schema: %w", err)
			}
		} else {
			file, err = openRegular(value)
			if err != nil {
				return nil, fmt.Errorf("--schema: %s: %w", value, err)
			}
			// Only reads were made; closing the handle is cleanup only.
			defer func() { _ = file.Close() }()
		}
		if document, err = io.ReadAll(io.LimitReader(file, maxSchemaBytes+1)); err != nil {
			return nil, fmt.Errorf("--schema: %w", err)
		}
		if len(document) > maxSchemaBytes {
			return nil, fmt.Errorf("--schema: %s is larger than 1 MiB", value)
		}
	}
	parsed, err := schema.Parse(document)
	if err != nil {
		return nil, fmt.Errorf("--schema: %w", err)
	}
	return parsed, nil
}

// childPrompt applies the rules for a prompt sent from a primary agent's Bash tool (authorize has already refused subagents): a child inherits its root's limits instead of choosing its own delegation policy.
func childPrompt(invocation *invocation) error {
	options, parent := &invocation.options, invocation.parent
	if parent == nil {
		return nil
	}
	invocation.catalog.Subagents.Model = ""
	invocation.catalog.Subagents.Effort = ""
	// The shell's UIO_CONVERSATION names the user's conversation, not a child of this run.
	if invocation.conversationFromEnvironment {
		options.Conversation = ""
	}
	if options.Overrides.SubagentModel != nil {
		return exitcode.With(core.ExitUsage, errors.New("child prompts cannot set delegation policy: --subagent-model"))
	}
	if options.Overrides.SubagentEffort != nil {
		return exitcode.With(core.ExitUsage, errors.New("child prompts cannot set delegation policy: --subagent-effort"))
	}
	usecase.RootRestrictions(&invocation.catalog.Loaded, parent)
	return nil
}

// handlePromptDryRun previews what a prompt would use and send without reading pipes, asking for trust, taking a lease, creating storage or contacting a provider.
func handlePromptDryRun(invocation *invocation, hasSchema bool) error {
	options := invocation.options
	if options.Edit || options.EditFile != "" {
		return exitcode.With(core.ExitUsage, errors.New("--dry-run cannot be combined with --edit or --edit-file"))
	}
	conversation, reason, err := previewConversation(invocation)
	if err != nil {
		return err
	}
	attachments, err := previewAttachments(invocation)
	if err != nil {
		return err
	}
	return usecase.PreviewPrompt(invocation.ctx, invocation.dependencies(), usecase.PreviewRequest{
		Conversation:       conversation,
		ConversationReason: reason,
		NewName:            options.Name,
		Overrides:          options.Overrides,
		Trust:              options.Trust,
		Snapshot:           invocation.snapshot,
		Attachments:        attachments,
		HasSchema:          hasSchema,
	})
}

// previewConversation resolves which conversation a prompt would target read-only and returns the reason it won.
func previewConversation(invocation *invocation) (*store.Conversation, string, error) {
	options := invocation.options
	if options.New {
		return nil, "new conversation (--new)", nil
	}
	if options.Conversation != "" {
		source := "-c " + options.Conversation
		if invocation.conversationFromEnvironment {
			source = "UIO_CONVERSATION"
		}
		if invocation.store == nil {
			return nil, "", exitcode.With(core.ExitUsage, missingConversation(store.ErrNotFound, options.Conversation, ""))
		}
		scope := ""
		if invocation.parent != nil {
			scope = invocation.parent.Scope
		}
		found, err := invocation.store.Inspect(invocation.ctx, invocation.route, options.Conversation, scope)
		if err != nil {
			return nil, "", exitcode.With(core.ExitUsage, missingConversation(err, options.Conversation, ""))
		}
		return &found, "explicit reference (" + source + ")", nil
	}
	if options.Name != "" {
		if invocation.store != nil {
			scope := ""
			if invocation.parent != nil {
				scope = invocation.parent.Scope
			}
			if found, err := invocation.store.Inspect(invocation.ctx, invocation.route, options.Name, scope); err == nil {
				return &found, "existing named conversation (--name)", nil
			}
		}
		return nil, fmt.Sprintf("new named conversation %q (--name)", options.Name), nil
	}
	if invocation.store != nil {
		scope := ""
		if invocation.parent != nil {
			scope = invocation.parent.Scope
		}
		if found, err := invocation.store.Inspect(invocation.ctx, invocation.route, "", scope); err == nil {
			return &found, "attached shell conversation", nil
		}
	}
	return nil, "new conversation (shell attachment)", nil
}

// previewAttachments lists attachment names and sizes without reading file contents or draining stdin pipes.
func previewAttachments(invocation *invocation) ([]usecase.PreviewAttachment, error) {
	options := invocation.options
	if invocation.catalog.Input.References && !delegatedInputs.active {
		options.References = true
	}
	files, err := selectFiles(&options, invocation.catalog.Sandbox.Hidden())
	if err != nil {
		return nil, exitcode.With(core.ExitUsage, err)
	}
	attachments := make([]usecase.PreviewAttachment, 0, len(files)+1)
	for _, file := range files {
		statPath := file.path
		if file.project != "" {
			statPath = filepath.Join(file.project, file.path)
		}
		info, statErr := os.Stat(statPath)
		if statErr != nil {
			wrapped := fmt.Errorf("cannot read attachment %s: %w", file.label, statErr)
			if errors.Is(statErr, os.ErrNotExist) {
				return nil, exitcode.With(core.ExitUsage, &exitcode.Caused{Cause: "input.missing", Err: wrapped})
			}
			return nil, exitcode.With(core.ExitUsage, wrapped)
		}
		if !info.Mode().IsRegular() {
			return nil, exitcode.With(core.ExitUsage, fmt.Errorf("attachment %s must be a regular file", file.label))
		}
		size := info.Size()
		attachments = append(attachments, usecase.PreviewAttachment{Name: textutil.Redact(file.label), SizeBytes: &size})
	}
	if !options.NoStdin {
		if info, statErr := os.Stdin.Stat(); statErr == nil && info.Mode()&os.ModeCharDevice == 0 && !output.TTY(os.Stdin) && !isDevNull(info) {
			if info.Mode().IsRegular() {
				size := info.Size()
				attachments = append(attachments, usecase.PreviewAttachment{Name: "stdin", SizeBytes: &size})
			} else {
				// Leave pipes unread and report their size as unknown.
				attachments = append(attachments, usecase.PreviewAttachment{Name: "stdin", SizeBytes: nil})
			}
		}
	}
	return attachments, nil
}
