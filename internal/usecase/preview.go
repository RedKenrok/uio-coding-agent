package usecase

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RedKenrok/uio-coding-agent/internal/config"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/discovery"
	"github.com/RedKenrok/uio-coding-agent/internal/exitcode"
	"github.com/RedKenrok/uio-coding-agent/internal/sandbox"
	"github.com/RedKenrok/uio-coding-agent/internal/session"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
	"github.com/RedKenrok/uio-coding-agent/internal/textutil"
)

// PreviewAttachment describes one attachment in a prompt preview without holding its content. SizeBytes is nil when the size is unknown (such as an unread stdin pipe).
type PreviewAttachment struct {
	Name      string `json:"name"`
	SizeBytes *int64 `json:"size_bytes"`
}

// PreviewRequest carries the read-only inputs for "uio --dry-run". It never contains prompt text or file contents.
type PreviewRequest struct {
	Conversation       *store.Conversation
	ConversationReason string
	NewName            string
	Overrides          config.Overrides
	Trust              bool
	Snapshot           *store.LocalSettings
	Attachments        []PreviewAttachment
	HasSchema          bool
}

// previewReport is the machine-readable JSON output of "uio --dry-run --json".
type previewReport struct {
	DryRun             bool                `json:"dry_run"`
	Conversation       *previewConv        `json:"conversation"`
	ConversationReason string              `json:"conversation_reason"`
	ProjectRoot        string              `json:"project_root"`
	WorkingDirectory   string              `json:"working_directory"`
	Provider           string              `json:"provider"`
	EndpointHost       string              `json:"endpoint_host"`
	Model              string              `json:"model"`
	Effort             *string             `json:"effort"`
	Instructions       []string            `json:"instructions"`
	Skills             []string            `json:"skills"`
	Attachments        []PreviewAttachment `json:"attachments"`
	ToolsEnabled       bool                `json:"tools_enabled"`
	Sandbox            previewSandbox      `json:"sandbox"`
	Checks             []string            `json:"checks"`
	Hooks              previewHooks        `json:"hooks"`
	Limits             previewLimits       `json:"limits"`
	Trust              previewTrust        `json:"trust"`
	Schema             bool                `json:"schema"`
}

// previewConv names the existing or prospective conversation in a prompt preview.
type previewConv struct {
	ID       string  `json:"id"`
	Name     *string `json:"name"`
	Existing bool    `json:"existing"`
}

// previewSandbox summarizes the effective sandbox and network policy for a prompt preview.
type previewSandbox struct {
	Enabled             bool     `json:"enabled"`
	Network             string   `json:"network"`
	AllowedDomains      []string `json:"allowed_domains"`
	AllowLocalhostPorts []int    `json:"allow_localhost_ports"`
}

// previewHooks lists the redacted hook commands that would run.
type previewHooks struct {
	AfterEdit []string `json:"after_edit"`
	AfterRun  []string `json:"after_run"`
}

// previewLimits holds the effective run limits for a prompt preview.
type previewLimits struct {
	MaxSteps        int   `json:"max_steps"`
	MaxTokens       int64 `json:"max_tokens"`
	TimeoutSeconds  int   `json:"timeout_seconds"`
	MaxOutputTokens int   `json:"max_output_tokens"`
}

// previewTrust reports whether directory or project settings trust decisions are needed without asking or modifying storage.
type previewTrust struct {
	Directory string `json:"directory"`
	Settings  string `json:"settings"`
}

// PreviewPrompt resolves the effective conversation, project, provider, endpoint host, model, effort, instruction sources, attachments, sandbox policy, checks, hooks, limits and trust state without modifying storage, taking a lease, reading pipes or contacting a provider.
func PreviewPrompt(ctx context.Context, dependencies Dependencies, request PreviewRequest) error {
	invokingDirectory, err := os.Getwd()
	if err != nil {
		return exitcode.With(core.ExitFailure, err)
	}
	var conversation store.Conversation
	if request.Conversation != nil {
		conversation = *request.Conversation
	}
	prepared, err := prepareRunWithLookup(ctx, dependencies, request.Overrides, conversation, core.Run{}, false)
	if err != nil {
		return err
	}
	catalog := prepared.catalog
	catalog.Model, catalog.Effort = prepared.plan.Model, prepared.effort

	workDirectory := invokingDirectory
	if conversation.WorkDir != "" {
		workDirectory = conversation.WorkDir
	}
	if err = checkReach(dependencies, workDirectory); err != nil {
		return err
	}
	if err = checkPinned(dependencies, conversation, catalog.Sandbox.WritePaths); err != nil {
		return err
	}
	projectRoot := workDirectory
	if resolvedRoot, rootErr := sandbox.ProjectRoot(workDirectory); rootErr == nil && resolvedRoot != "" {
		projectRoot = resolvedRoot
	}

	instructions, skills := previewInstructionsAndSkills(workDirectory, catalog.Loaded, request.Snapshot)
	trust := previewTrustState(ctx, dependencies.Store, workDirectory, catalog.Loaded, request.Trust)

	var convInfo *previewConv
	if request.Conversation != nil {
		var name *string
		if request.Conversation.Name != "" {
			copied := request.Conversation.Name
			name = &copied
		}
		convInfo = &previewConv{ID: request.Conversation.ID, Name: name, Existing: true}
	} else {
		var name *string
		if request.NewName != "" {
			copied := request.NewName
			name = &copied
		}
		convInfo = &previewConv{ID: "", Name: name, Existing: false}
	}
	var effort *string
	if catalog.Effort != "" {
		copied := catalog.Effort
		effort = &copied
	}
	checks := redactStrings(catalog.Checks.Commands)
	afterEdit := redactStrings(catalog.Hooks.AfterEdit)
	afterRun := redactStrings(catalog.Hooks.AfterRun)
	allowedDomains := catalog.Sandbox.AllowedDomains
	if allowedDomains == nil {
		allowedDomains = []string{}
	}
	localhostPorts := catalog.Sandbox.AllowLocalhostPorts
	if localhostPorts == nil {
		localhostPorts = []int{}
	}
	attachments := request.Attachments
	if attachments == nil {
		attachments = []PreviewAttachment{}
	}

	report := previewReport{
		DryRun:             true,
		Conversation:       convInfo,
		ConversationReason: request.ConversationReason,
		ProjectRoot:        textutil.Redact(projectRoot),
		WorkingDirectory:   textutil.Redact(invokingDirectory),
		Provider:           prepared.plan.Provider,
		EndpointHost:       textutil.Redact(prepared.admission.EndpointHost),
		Model:              catalog.Model,
		Effort:             effort,
		Instructions:       instructions,
		Skills:             skills,
		Attachments:        attachments,
		ToolsEnabled:       catalog.Tools.Enabled,
		Sandbox: previewSandbox{
			Enabled:             catalog.Sandbox.Enabled,
			Network:             catalog.Sandbox.Network,
			AllowedDomains:      allowedDomains,
			AllowLocalhostPorts: localhostPorts,
		},
		Checks: checks,
		Hooks:  previewHooks{AfterEdit: afterEdit, AfterRun: afterRun},
		Limits: previewLimits{
			MaxSteps:        catalog.Limits.MaxSteps,
			MaxTokens:       catalog.Limits.TokenBudget,
			TimeoutSeconds:  timeoutSeconds(catalog.Limits.RunTimeout, dependencies.Parent, time.Now()),
			MaxOutputTokens: catalog.Limits.MaxOutput,
		},
		Trust:  trust,
		Schema: request.HasSchema,
	}

	return dependencies.inspectionReporter().Write(report, func() error {
		printPreview(dependencies, report)
		return nil
	})
}

// previewInstructionsAndSkills lists the instruction file paths and skill names that the run will load without printing any file content.
func previewInstructionsAndSkills(workDirectory string, catalog config.Loaded, snapshot *store.LocalSettings) ([]string, []string) {
	instructions := []string{}
	skills := []string{}
	if snapshot != nil && len(snapshot.Captured) > 0 {
		var captured session.Context
		if json.Unmarshal(snapshot.Captured, &captured) == nil {
			for _, file := range captured.InstructionFiles {
				instructions = append(instructions, textutil.Redact(file.Path))
			}
			for _, skill := range captured.Skills {
				skills = append(skills, skill.Name)
			}
			return instructions, skills
		}
	}
	paths, err := discovery.Locate(workDirectory)
	if err != nil {
		return instructions, skills
	}
	discovered, err := session.DiscoverSelected(workDirectory, paths, filepath.Dir(catalog.Path), catalog.Tools.Enabled, catalog.Limits.Instructions, catalog.Limits.Skills, catalog.Hints(), catalog.Sandbox.Hidden())
	if err != nil {
		return instructions, skills
	}
	for _, file := range discovered.InstructionFiles {
		instructions = append(instructions, textutil.Redact(file.Path))
	}
	for _, skill := range discovered.Skills {
		skills = append(skills, skill.Name)
	}
	return instructions, skills
}

// previewTrustState checks directory and project settings trust read-only without prompting or modifying storage.
func previewTrustState(ctx context.Context, conversationStore *store.Store, directory string, loaded config.Loaded, explicit bool) previewTrust {
	result := previewTrust{Directory: "not required (--tools=off)", Settings: "none"}
	if loaded.Tools.Enabled {
		if explicit {
			result.Directory = "granted (--trust)"
		} else {
			resolved, err := filepath.EvalSymlinks(directory)
			if err != nil {
				resolved = directory
			}
			trusted := false
			if conversationStore != nil {
				trusted, _ = conversationStore.Trusted(ctx, resolved)
			}
			if trusted {
				result.Directory = "trusted"
			} else {
				result.Directory = "decision needed"
			}
		}
	}
	if loaded.ProjectPath != "" {
		if explicit {
			result.Settings = "granted (--trust)"
		} else {
			trusted := false
			if conversationStore != nil {
				if data, err := os.ReadFile(loaded.ProjectPath); err == nil {
					digest := sha256.Sum256(data)
					resolved, resolveErr := filepath.EvalSymlinks(loaded.ProjectPath)
					if resolveErr != nil {
						resolved = loaded.ProjectPath
					}
					trusted, _ = conversationStore.TrustedSettings(ctx, resolved, hex.EncodeToString(digest[:]))
				}
			}
			if trusted {
				result.Settings = "trusted"
			} else {
				result.Settings = "decision needed"
			}
		}
	}
	return result
}

// redactStrings returns a new non-nil slice with every string passed through textutil.Redact.
func redactStrings(values []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		result = append(result, textutil.Redact(value))
	}
	return result
}

// printPreview writes the human-readable prompt preview summary to stdout.
func printPreview(dependencies Dependencies, report previewReport) {
	presentation := dependencies.Presentation
	presentation.Println("Dry run: nothing will be sent, written or executed.")
	conversationLine := "new"
	if report.Conversation != nil {
		if report.Conversation.Existing {
			conversationLine = report.Conversation.ID
			if report.Conversation.Name != nil {
				conversationLine += " (" + *report.Conversation.Name + ")"
			}
		} else if report.Conversation.Name != nil {
			conversationLine = "new (" + *report.Conversation.Name + ")"
		}
	}
	presentation.Println("Conversation: " + conversationLine + " (" + report.ConversationReason + ")")
	presentation.Println("Project root: " + report.ProjectRoot)
	presentation.Println("Working directory: " + report.WorkingDirectory)
	endpoint := report.EndpointHost
	if endpoint == "" {
		endpoint = "local"
	}
	presentation.Println("Provider: " + report.Provider + " (" + endpoint + ")")
	modelLine := report.Model
	if report.Effort != nil {
		modelLine += " (effort: " + *report.Effort + ")"
	}
	presentation.Println("Model: " + modelLine)
	if len(report.Instructions) == 0 {
		presentation.Println("Instructions: none")
	} else {
		presentation.Println("Instructions: " + strings.Join(report.Instructions, ", "))
	}
	if len(report.Skills) == 0 {
		presentation.Println("Skills: none")
	} else {
		presentation.Println("Skills: " + strings.Join(report.Skills, ", "))
	}
	if len(report.Attachments) == 0 {
		presentation.Println("Attachments: none")
	} else {
		parts := make([]string, 0, len(report.Attachments))
		for _, attachment := range report.Attachments {
			if attachment.SizeBytes == nil {
				parts = append(parts, attachment.Name+" (size unknown)")
			} else {
				parts = append(parts, fmt.Sprintf("%s (%s)", attachment.Name, textutil.Size(*attachment.SizeBytes)))
			}
		}
		presentation.Println("Attachments: " + strings.Join(parts, ", "))
	}
	toolsState := "disabled"
	if report.ToolsEnabled {
		toolsState = "enabled"
	}
	sandboxState := "off"
	if report.Sandbox.Enabled {
		sandboxState = "on (network: " + report.Sandbox.Network + ")"
	}
	presentation.Println("Tools: " + toolsState + "; sandbox: " + sandboxState)
	if len(report.Checks) == 0 {
		presentation.Println("Checks: none")
	} else {
		presentation.Println("Checks: " + strings.Join(report.Checks, "; "))
	}
	if len(report.Hooks.AfterEdit) == 0 && len(report.Hooks.AfterRun) == 0 {
		presentation.Println("Hooks: none")
	} else {
		var parts []string
		if len(report.Hooks.AfterEdit) > 0 {
			parts = append(parts, "after_edit: "+strings.Join(report.Hooks.AfterEdit, "; "))
		}
		if len(report.Hooks.AfterRun) > 0 {
			parts = append(parts, "after_run: "+strings.Join(report.Hooks.AfterRun, "; "))
		}
		presentation.Println("Hooks: " + strings.Join(parts, " | "))
	}
	bounded := func(limit int64, unit string) string {
		if limit == 0 {
			return "none"
		}
		return fmt.Sprint(limit) + unit
	}
	presentation.Println(fmt.Sprintf("Limits: max_steps=%s, max_tokens=%s, timeout=%s, max_output_tokens=%d",
		bounded(int64(report.Limits.MaxSteps), ""), bounded(report.Limits.MaxTokens, ""), bounded(int64(report.Limits.TimeoutSeconds), "s"), report.Limits.MaxOutputTokens))
	presentation.Println("Trust: directory " + report.Trust.Directory + "; project settings " + report.Trust.Settings)
}
