package prompt

import (
	"fmt"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/applypatch"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/session"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// delegationGuidance is the core rule for primary agents that may start subagents.
const delegationGuidance = "Delegate via uio in Bash with all needed context; subagents cannot delegate."

// parallelDelegationExample shows the command shape for several concurrent subagents, which a limit of one does not allow.
const parallelDelegationExample = "Parallel: uio --name anne '...' & uio --name bea '...' & wait. Reuse names for follow-ups. Assign separate files or worktrees and review results."

// Admission is everything that shapes the text of one user message.
type Admission struct {
	// Previous is the conversation's latest message, including one inherited through a fork or a summary; nil for the first message.
	Previous *store.Message
	// Message carries the request text and the settings recorded for this turn.
	Message store.Message
	// Initial is the discovery snapshot of a conversation's first message.
	Initial *session.Context
	// GrantedDiscovery carries the executable hints and skill catalog discovered when a conversation that started with --no-tools enables tools for the first time.
	GrantedDiscovery *session.Context
	// Settings supplies the role, the pinned working directory and the delegation limits.
	Settings core.Admission
	Tools    bool
}

// Request returns the finished text of a user message: discovery context or change notices first, then the labeled request. Shared is the length in bytes of the project context at the start of a first message, which other conversations in the same directory share (see Opening); it is zero for later messages.
func Request(admission Admission) (text string, shared int) {
	notice := contextNotice(admission.Previous, admission.Message, admission.Settings, admission.Tools, admission.GrantedDiscovery)
	delegation := ""
	if admission.Previous == nil && admission.Tools && admission.Settings.Role == core.RolePrimary {
		delegation = Delegation(admission.Settings.SubagentSettings)
	}
	label := core.UserRequestLabel
	if admission.Settings.Role == core.RoleSubagent {
		label = core.AgentRequestLabel
	}
	if admission.Initial != nil {
		discovery := *admission.Initial
		discovery.Tools = admission.Tools
		discovery.EditFormat = admission.Message.Context.Settings.EditFormat
		discovery.Images = admission.Message.Context.Settings.Images
		discovery.PDFs = admission.Message.Context.Settings.PDFs
		context, specific := Opening(discovery, delegation)
		text = context
		// The sandbox text comes before the role's own text, so a subagent's first request shares it with its parent's in the prompt cache. It stays after the project context, which conversations with other sandbox settings share.
		if sandbox := admission.Message.Context.Settings.Sandbox; admission.Tools && sandbox != "" {
			text += "---\n" + sandbox + "\n"
		}
		text += specific
		if checks := admission.Message.Context.Settings.Checks; admission.Tools && admission.Settings.Role == core.RolePrimary && len(checks) > 0 {
			text += "---\n" + ChecksGuidance(checks) + "\n"
		}
		if notice != "" {
			text += "---\n" + strings.TrimSuffix(notice, "---\n")
		}
		return text + "---\n" + label + admission.Message.Text, len(context)
	}
	if delegation != "" {
		notice = delegation + "\n---\n" + notice
	}
	return notice + label + admission.Message.Text, 0
}

// RetryNotice tells the model that the request below repeats the previous one, so it checks what the earlier attempt already did instead of starting over blindly.
const RetryNotice = "The user sent the previous request again with uio retry. The messages, command results and file changes of the earlier attempt remain; check what is already done before you repeat work."

// contextNotice lists what changed since the previous message. A change in tool access is announced here and only here: the tool definitions stay in every request, so the model learns about revoked or granted access from the message that follows the change.
func contextNotice(previous *store.Message, message store.Message, admission core.Admission, tools bool, granted *session.Context) string {
	var lines []string
	justGranted := previous != nil && !previous.Context.Tools && tools
	if previous != nil && previous.Context.Tools && !tools {
		lines = append(lines, RevokedNotice)
	}
	if justGranted {
		lines = append(lines, grantedNotices(previous, message, admission, granted)...)
	}
	// Newly granted tools come with the current guidance in full, so only a run that kept its tools hears what changed about them.
	if previous != nil && tools && !justGranted {
		lines = append(lines, toolChangeNotices(previous.Context.Settings, message.Context.Settings, admission, message.ProjectNotice != nil)...)
	}
	for _, restore := range message.Restores {
		lines = append(lines, RestoreNotice(restore))
	}
	if message.RetryOf != "" {
		lines = append(lines, RetryNotice)
	}
	if previous != nil && message.ProjectNotice == nil && previous.Cwd != "" && previous.Cwd != message.Cwd {
		lines = append(lines, fmt.Sprintf("User directory changed: %q -> %q. Bash commands still start in %q. Resolve 'here' relative to the user's directory.", previous.Cwd, message.Cwd, admission.WorkDir))
	}
	if previous != nil {
		lines = append(lines, settingNotices(&previous.Context.Settings, message.Context.Settings, tools, admission.Role)...)
		// A changed delegation limit needs its current guidance, but not a dump of unrelated operational settings. Newly granted tools already include it above.
		if tools && admission.Role == core.RolePrimary && !justGranted && previous.Context.Settings.MaxSubagents != admission.MaxSubagents {
			lines = append(lines, Delegation(admission.SubagentSettings))
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "Context changes\n" + strings.Join(lines, "\n") + "\n---\n"
}

// grantedNotices is the guidance a run gets when tools are granted after a message without them: the command hints, media guidance, delegation, skill catalog, sandbox and check guidance that only apply with tools. Fixed Bash rules already live in the system prompt.
func grantedNotices(previous *store.Message, message store.Message, admission core.Admission, granted *session.Context) []string {
	settings := message.Context.Settings
	lines := []string{GrantedNotice + " Use the supplied tool definition for arguments and timeout behavior."}
	var commands []string
	if granted != nil {
		commands = granted.Commands
	}
	if hints := BashGuidance(commands, runtime.GOOS, settings.EditFormat, settings.Images, settings.PDFs); hints != "" {
		lines = append(lines, hints)
	}
	if previous != nil {
		if notice := editFormatNotice(previous.Context.Settings.EditFormat, settings.EditFormat); notice != "" {
			lines = append(lines, notice)
		}
	}
	if admission.Role == core.RolePrimary {
		lines = append(lines, Delegation(admission.SubagentSettings))
	}
	if granted != nil && len(granted.Skills) > 0 {
		lines = append(lines, strings.TrimSuffix(formatSkillCatalog(granted.Dir, granted.SkillsPath, granted.GlobalSkillsPath, granted.Skills), "\n"))
	} else if len(message.Skills) > 0 || (previous != nil && len(previous.Skills) > 0) {
		lines = append(lines, "Read the relevant SKILL.md before using a skill from the supplied catalog.")
	}
	if settings.Sandbox != "" {
		lines = append(lines, settings.Sandbox)
	}
	if admission.Role == core.RolePrimary && len(settings.Checks) > 0 {
		lines = append(lines, ChecksGuidance(settings.Checks))
	}
	return lines
}

// toolChangeNotices lists what changed about the tools of a run that had them before and still has them: project checks, the sandbox, the edit format and the kinds of files the model reads. When projectChanged is true, the project-change notice already carries the new sandbox summary, so sandbox changes are not repeated here.
func toolChangeNotices(previous, current store.ContextSettings, admission core.Admission, projectChanged bool) []string {
	var lines []string
	primary := admission.Role == core.RolePrimary
	if primary && !slices.Equal(current.Checks, previous.Checks) {
		if len(current.Checks) == 0 {
			lines = append(lines, "uio no longer runs project checks after your final answer.")
		} else {
			lines = append(lines, "Project checks changed. "+ChecksGuidance(current.Checks))
		}
	}
	if !projectChanged && current.Sandbox != previous.Sandbox {
		if current.Sandbox == "" {
			lines = append(lines, "Commands no longer run in a sandbox.")
		} else {
			lines = append(lines, "Sandbox changed. "+current.Sandbox)
		}
	}
	if notice := editFormatNotice(previous.EditFormat, current.EditFormat); notice != "" {
		lines = append(lines, notice)
	}
	if current.Images && !previous.Images || current.PDFs && !previous.PDFs {
		lines = append(lines, "This model reads "+ReadableKinds(current.Images, current.PDFs)+". "+FileGuidance(current.Images, current.PDFs))
	}
	return lines
}

// PatchRemovedNotice tells the model that apply_patch is gone, because the frozen system prompt may still ask for it.
const PatchRemovedNotice = "The apply_patch command is no longer available. Edit files with other Bash commands."

// editFormatNotice announces a change of the edit format between two messages, or is empty when the model has nothing to learn from it.
func editFormatNotice(previous, current string) string {
	if current == previous {
		return ""
	}
	if current == string(applypatch.FormatNone) {
		return PatchRemovedNotice
	}
	if guidance := EditGuidance(current); guidance != "" {
		return "Edit format changed to " + current + ". " + guidance
	}
	return ""
}

// ChecksGuidance tells the model which project checks uio runs after its final answer, so it does not spend a step running them first and knows why its answer can come back with their output.
func ChecksGuidance(checks []string) string {
	return "After your final answer in a run that changed files, uio runs these project checks: " + strings.Join(checks, "; ") + ". You do not need to run them yourself before answering. If one fails, you get its output and continue."
}

// restoreNoticeFiles is the most files a restore notice names one by one. A large undo, such as one that removes installed packages, would otherwise fill the context with paths.
const restoreNoticeFiles = 30

// RestoreNotice tells the model that the user undid or redid the file changes of a run with uio undo or uio redo. The conversation still holds the run's steps, so without the notice the model would believe its edits are still in place, or still gone.
func RestoreNotice(restore store.FileRestore) string {
	var changed, kept []string
	for _, file := range restore.Files {
		if file.Action == "kept" {
			kept = append(kept, file.Path)
		} else {
			changed = append(changed, file.Path+" "+file.Action)
		}
	}
	text := "The user undid the file changes of an earlier run"
	if restore.Action == "redo" {
		text = "The user redid the file changes of an earlier run that had been undone"
	}
	text += ": " + listFiles(changed) + "."
	if len(kept) > 0 {
		text += " Left as they are, because they changed after the run: " + listFiles(kept) + "."
	}
	return text
}

// listFiles joins file entries with commas, naming at most restoreNoticeFiles and counting the rest.
func listFiles(entries []string) string {
	if len(entries) == 0 {
		return "no files"
	}
	if len(entries) <= restoreNoticeFiles {
		return strings.Join(entries, ", ")
	}
	return strings.Join(entries[:restoreNoticeFiles], ", ") + fmt.Sprintf(" and %d more", len(entries)-restoreNoticeFiles)
}

// Delegation explains how a primary run may start subagents under its limits.
func Delegation(settings core.SubagentSettings) string {
	guidance := delegationInstructions(settings.MaxSubagents)
	if settings.MaxSubagents <= 0 || settings.SubagentModel == "" {
		return guidance
	}
	// An empty effort is named in words, because a quoted empty string tells the model nothing and invites it to pass --effort "".
	if settings.SubagentEffort == "" {
		return fmt.Sprintf("%s New child model %q at the provider's default effort. Use --model and --effort per child to choose differently. Follow-ups retain their admitted choices unless explicitly changed.", guidance, settings.SubagentModel)
	}
	return fmt.Sprintf("%s New child model %q, effort %q. Use --model and --effort per child to choose differently; empty effort uses the provider default. Follow-ups retain their admitted choices unless explicitly changed.", guidance, settings.SubagentModel, settings.SubagentEffort)
}

// delegationInstructions is the delegation guidance for a limit on concurrent subagents. It stays one paragraph so it can be embedded in notices.
func delegationInstructions(maximumSubagents int) string {
	// A zero limit forbids all children, not just parallel children. Do not suggest a command that the root policy would refuse in that case.
	if maximumSubagents <= 0 {
		return "Delegation is disabled this run; you cannot start subagents."
	}
	if maximumSubagents == 1 {
		return delegationGuidance + " Concurrent subagents are not allowed. Example: uio '...'."
	}
	return fmt.Sprintf("%s %s Maximum concurrent subagents: %d.", delegationGuidance, parallelDelegationExample, maximumSubagents)
}

// settingNotices lists the model-visible settings that differ between two messages, one line each in a stable (sorted) order. Settings the model cannot act on in its current situation are left out: tool and subagent settings without tools, and subagent settings for non-primary roles. A nil previous means there is nothing to compare with, so the initial settings add no noise.
func settingNotices(previous *store.ContextSettings, current store.ContextSettings, tools bool, role core.RunRole) []string {
	if previous == nil {
		return nil
	}
	values := func(settings store.ContextSettings) map[string]any {
		return map[string]any{
			"model": settings.Model, "effort": settings.Effort,
			"subagent_model": settings.SubagentModel, "subagent_effort": settings.SubagentEffort,
			"max_steps":    settings.MaxSteps,
			"token_budget": settings.TokenBudget, "subagent_budget": settings.SubagentBudget,
			"run_timeout_seconds": settings.RunTimeout, "tool_timeout_seconds": settings.ToolTimeout,
			"tool_output_model_tokens": settings.ToolOutput, "tool_output_total_bytes": settings.ToolTotal,
			"max_parallel_commands": settings.MaxParallel,
			"max_output_tokens":     settings.MaxOutput,
		}
	}
	after := values(current)
	before := values(*previous)
	keys := make([]string, 0, len(after))
	for key := range after {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var lines []string
	for _, key := range keys {
		if !tools && (strings.HasPrefix(key, "tool_") || strings.HasPrefix(key, "subagent_") || key == "max_parallel_commands") {
			continue
		}
		if role != core.RolePrimary && strings.HasPrefix(key, "subagent_") {
			continue
		}
		value := after[key]
		if before[key] == value {
			continue
		}
		label := strings.ReplaceAll(key, "_", " ")
		lines = append(lines, fmt.Sprintf("%s changed: %v -> %v.", label, displaySetting(before[key]), displaySetting(value)))
	}
	return lines
}

// displaySetting formats a setting value for a notice: strings quoted, unset values as "unset", numbers as they are.
func displaySetting(value any) any {
	if text, ok := value.(string); ok {
		return fmt.Sprintf("%q", text)
	}
	if value == nil {
		return "unset"
	}
	return value
}
