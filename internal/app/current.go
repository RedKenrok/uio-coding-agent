package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/report"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/session"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
	"github.com/RedKenrok/uio-coding-agent/internal/usecase"
)

// handleAgent runs the hidden live inspection subcommands: checks, usage and diff. It requires a verified agent run, never an ambient shell key or a caller-supplied run ID.
func handleAgent(invocation *invocation) error {
	ctx, options, parent := invocation.ctx, invocation.options, invocation.parent
	if parent == nil {
		return exitcode.With(core.ExitUsage, errors.New("uio agent is only available inside an agent run"))
	}
	switch options.AgentCommand {
	case "usage":
		budget, err := invocation.store.CurrentBudget(ctx, *parent)
		if err != nil {
			return err
		}
		return invocation.reporter().Write(budget, func() error {
			remaining := "unknown"
			if budget.TokenLimit == nil {
				remaining = "unlimited"
			} else if budget.TokensLeft != nil {
				remaining = fmt.Sprint(*budget.TokensLeft)
			}
			billed := "unknown"
			if budget.Billed != nil {
				billed = fmt.Sprint(*budget.Billed)
			}
			text := fmt.Sprintf("Run %s: %d of %d steps used, %s remaining\nBilled tokens: %s, remaining: %s, pending requests: %d\n", budget.Run, budget.Steps, budget.StepLimit, textutil.Duration(time.Duration(budget.TimeLeft)*time.Millisecond), billed, remaining, budget.Pending)
			if budget.ChildBudget != nil {
				text += fmt.Sprintf("Children: %d/%d slots available, %d/%d tokens available after reservations\n", budget.Slots, budget.ChildLimit, budget.ChildLeft, budget.ChildTokens)
			}
			return invocation.presentation.Print(text)
		})
	case "diff":
		conversation, err := fileConversation(invocation, "")
		if err != nil {
			return err
		}
		return usecase.CurrentDiff(ctx, invocation.dependencies(), conversation, options.Paths, diffFormat(options))
	case "checks":
		conversation, err := fileConversation(invocation, "")
		if err != nil {
			return err
		}
		settings, err := invocation.store.CurrentSettings(ctx, *parent)
		if err != nil {
			return err
		}
		return usecase.PreviewChecks(ctx, invocation.dependencies(), conversation, settings.Checks)
	}
	return exitcode.With(core.ExitUsage, errors.New("agent expects checks, usage or diff"))
}

// buildStatusContext computes the context usage report embedded in uio status (and detailed by --files and --instructions). Inside an agent run inspecting its own conversation it reads the live projection and hides hidden-file names; otherwise it reads the committed projection from storage.
func buildStatusContext(invocation *invocation, conversation store.Conversation) (*report.ContextReport, error) {
	ctx, options, parent := invocation.ctx, invocation.options, invocation.parent
	if invocation.store == nil {
		return nil, nil
	}
	if parent != nil && conversation.ID == parent.Conversation {
		settings, err := invocation.store.CurrentSettings(ctx, *parent)
		if err != nil {
			return nil, err
		}
		segments, base, boundary, err := invocation.store.CurrentProjection(ctx, *parent)
		if err != nil {
			return nil, err
		}
		placed, err := invocation.store.ContextSources(ctx, segments)
		if err != nil {
			return nil, err
		}
		hidden := invocation.catalog.Sandbox.Hidden()
		input := report.ContextInput{Conversation: conversation.ID, Run: parent.Run, Boundary: boundary, Model: settings.Model, Settings: settings, Segments: placed, Base: base, Active: true, Files: options.ContextFiles, Instructions: options.Instructions}
		if input.Settings.Tokenizer == "" && input.Model != "" {
			if learned, ok, err := invocation.store.LearnedDensity(ctx, input.Model); err == nil && ok {
				input.Density = &learned
			}
		}
		input.Visible = func(name string) bool { return filepath.IsLocal(name) && !hidden.Match(name) }
		if options.Instructions {
			if input.Captured, err = capturedContext(invocation.snapshot); err != nil {
				return nil, err
			}
			applyRefreshedFiles(invocation, conversation.ID, input.Captured)
			if input.Skills, err = invocation.store.SkillCatalog(ctx, conversation.ID); err != nil {
				return nil, err
			}
		}
		result := report.BuildContext(input)
		return &result, nil
	}
	view, err := invocation.store.ContextView(ctx, conversation.ID)
	if err != nil {
		return nil, err
	}
	input := report.ContextInput{Conversation: conversation.ID, Run: view.Run, Boundary: view.Boundary, Model: view.Settings.Model, Settings: view.Settings, Segments: view.Segments, Base: view.Base, Active: view.Active, Files: options.ContextFiles, Instructions: options.Instructions}
	if input.Model == "" {
		input.Model = view.Model
	}
	if input.Settings.Tokenizer == "" && input.Model != "" {
		if learned, ok, err := invocation.store.LearnedDensity(ctx, input.Model); err == nil && ok {
			input.Density = &learned
		}
	}
	if options.Instructions {
		snapshot, err := invocation.store.SettingsSnapshot(ctx, conversation.ID)
		if err != nil {
			return nil, err
		}
		if input.Captured, err = capturedContext(snapshot); err != nil {
			return nil, err
		}
		applyRefreshedFiles(invocation, conversation.ID, input.Captured)
		if input.Skills, err = invocation.store.SkillCatalog(ctx, conversation.ID); err != nil {
			return nil, err
		}
	}
	result := report.BuildContext(input)
	if view.Model != "" && view.Model != input.Model {
		result.Notes = append(result.Notes, "The next prompt uses "+view.Model+"; its window and tokenizer apply from then.")
	}
	return &result, nil
}

// capturedContext reads where a conversation's instructions came from, or nil when its settings snapshot did not record it.
func capturedContext(snapshot *store.LocalSettings) (*session.Context, error) {
	if snapshot == nil || len(snapshot.Captured) == 0 {
		return nil, nil
	}
	var captured session.Context
	if err := json.Unmarshal(snapshot.Captured, &captured); err != nil {
		return nil, err
	}
	return &captured, nil
}

// applyRefreshedFiles replaces captured.InstructionFiles with the latest refreshed instruction files when the user has run "uio status --refresh".
func applyRefreshedFiles(invocation *invocation, conversationID string, captured *session.Context) {
	if captured == nil || invocation.store == nil {
		return
	}
	refreshedJSON, ok, err := invocation.store.LatestRefreshedInstructions(invocation.ctx, conversationID)
	if err != nil || !ok {
		return
	}
	var files []session.InstructionFile
	if len(refreshedJSON) > 0 && string(refreshedJSON) != "null" {
		if err := json.Unmarshal(refreshedJSON, &files); err != nil {
			return
		}
	}
	captured.InstructionFiles = files
}

// statusInstructions inspects each captured AGENTS.md file on disk and reports whether it is unchanged, changed, missing or unreadable, without showing its text.
func statusInstructions(invocation *invocation, conversation store.Conversation) []report.InstructionStatus {
	if invocation.store == nil || conversation.WorkDir == "" {
		return nil
	}
	snapshot, err := invocation.store.SettingsSnapshot(invocation.ctx, conversation.ID)
	if err != nil {
		return nil
	}
	captured, err := capturedContext(snapshot)
	if err != nil {
		return nil
	}
	var files []session.InstructionFile
	if refreshedJSON, ok, err := invocation.store.LatestRefreshedInstructions(invocation.ctx, conversation.ID); err == nil && ok {
		if len(refreshedJSON) > 0 && string(refreshedJSON) != "null" {
			_ = json.Unmarshal(refreshedJSON, &files)
		}
	} else if captured != nil {
		if len(captured.InstructionFiles) > 0 {
			files = captured.InstructionFiles
		} else if captured.AgentsPath != "" {
			files = []session.InstructionFile{{Path: captured.AgentsPath, Scope: "project"}}
		}
	}
	if len(files) == 0 {
		return nil
	}
	boundary := conversation.WorkDir
	if captured != nil && captured.Discovery.Boundary != "" {
		boundary = captured.Discovery.Boundary
	}
	var hidden sandbox.Hidden
	if invocation.parent != nil {
		hidden = invocation.catalog.Sandbox.Hidden()
	}
	statuses := make([]report.InstructionStatus, 0, len(files))
	for _, file := range files {
		display := file.Path
		if file.Scope != "global" {
			if relative, found := strings.CutPrefix(file.Path, strings.TrimSuffix(boundary, "/")+"/"); found {
				display = relative
			}
		}
		if invocation.parent != nil && (!filepath.IsLocal(display) || hidden.Match(display)) {
			continue
		}
		statuses = append(statuses, report.InstructionStatus{Path: display, Scope: file.Scope, State: session.CheckInstructionState(file)})
	}
	return statuses
}
