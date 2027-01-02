package prompt

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/RedKenrok/uio-coding-agent/internal/applypatch"
	"github.com/RedKenrok/uio-coding-agent/internal/core"
	"github.com/RedKenrok/uio-coding-agent/internal/session"
	"github.com/RedKenrok/uio-coding-agent/internal/store"
)

// Admission is everything that shapes the text of one user message.
type Admission struct {
	// Previous is the conversation's latest message, including one inherited through a fork or a summary; nil for the first message.
	Previous *store.Message
	// Message carries the request text and the settings recorded for this turn.
	Message store.Message
	// Initial is the discovery snapshot of a conversation's first message.
	Initial *session.Context
	// GrantedDiscovery carries the executable hints and skill catalog discovered when a conversation that started with --tools=off enables tools for the first time.
	GrantedDiscovery *session.Context
	// Rules are the tool rules of this run. Only a first grant repeats them in a message; the system prompt holds them otherwise.
	Rules Rules
	// Settings supplies the role, the pinned working directory and the delegation limits.
	Settings core.Admission
	Tools    bool
}

// Request returns the finished text of a user message: the project context or change notices first, then the labeled request. Shared is the length in bytes of the project context at the start of a first message, which other conversations in the same directory share; it is zero for later messages and for a project without instructions and skills.
func Request(admission Admission) (text string, shared int) {
	if admission.Initial != nil {
		discovery := *admission.Initial
		discovery.Tools = admission.Tools
		text = Context(discovery)
		if shared = len(text); shared > 0 {
			text += "---\n"
		}
	}
	label := core.UserRequestLabel
	if admission.Settings.Role == core.RoleSubagent {
		label = core.AgentRequestLabel
	}
	return text + contextNotice(admission) + label + admission.Message.Text, shared
}

// RetryNotice tells the model that the request below repeats the previous one, so it checks what the earlier attempt already did instead of starting over blindly.
const RetryNotice = "The user sent the previous request again with uio retry. The messages, command results and file changes of the earlier attempt remain; check what is already done before you repeat work."

// contextNotice lists what changed since the previous message. A change in tool access is announced here and only here: the tool definitions stay in every request, so the model learns about revoked or granted access from the message that follows the change.
func contextNotice(change Admission) string {
	previous, message, admission, tools := change.Previous, change.Message, change.Settings, change.Tools
	var lines []string
	// The notice of a fork in another folder precedes this message and holds the full rules, so nothing about them is repeated.
	moved := message.ProjectNotice != nil
	// A fork from before the first completed run has no previous message, but keeps the system prompt of a parent that may have started without tools. Only then is there a discovery for the grant.
	justGranted := tools && (previous != nil && !previous.Context.Tools || previous == nil && change.GrantedDiscovery != nil)
	if previous != nil && previous.Context.Tools && !tools {
		lines = append(lines, RevokedNotice)
	}
	switch {
	case justGranted && moved:
		lines = append(lines, GrantedNotice)
	case justGranted && change.GrantedDiscovery != nil:
		granted := change.GrantedDiscovery
		lines = append(lines, firstGrant(change.Rules, formatSkillCatalog(granted.Dir, granted.SkillsPath, granted.GlobalSkillsPath, granted.Skills))...)
	case justGranted:
		lines = append(lines, grantedAgainNotices(previous, message, admission)...)
	case previous != nil && tools && !moved:
		// Newly granted tools come with the current guidance, so only a run that kept its tools hears what changed about them.
		lines = append(lines, toolChangeNotices(previous.Context.Settings, message.Context.Settings, admission)...)
	}
	for _, restore := range message.Restores {
		lines = append(lines, RestoreNotice(restore))
	}
	if message.RetryOf != "" {
		lines = append(lines, RetryNotice)
	}
	if previous != nil && !moved && previous.Cwd != "" && previous.Cwd != message.Cwd {
		lines = append(lines, fmt.Sprintf("User directory changed: %q -> %q. Bash commands still start in %q. Resolve 'here' relative to the user's directory.", previous.Cwd, message.Cwd, admission.WorkDir))
	}
	if previous != nil {
		lines = append(lines, settingNotices(&previous.Context.Settings, message.Context.Settings, tools, admission.Role)...)
		// Newly granted tools already include the guidance with the limit above.
		before := core.SubagentSettings{MaxSubagents: previous.Context.Settings.MaxSubagents}
		if notice := delegationNotice(before, admission.SubagentSettings); tools && admission.Role == core.RolePrimary && !justGranted && !moved && notice != "" {
			lines = append(lines, notice)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "Context changes\n" + strings.Join(lines, "\n") + "\n---\n"
}

// grantedAgainNotices is the guidance a run gets when tools come back after a message without them. The model read the full rules when it first had tools, so this holds only what it most needs again and what may have changed meanwhile.
func grantedAgainNotices(previous *store.Message, message store.Message, admission core.Admission) []string {
	settings := message.Context.Settings
	lines := []string{GrantedNotice + " Use the supplied tool definition for arguments and timeout behavior."}
	if guidance := FileGuidance(settings.Images, settings.PDFs); guidance != "" {
		lines = append(lines, guidance)
	}
	if notice := bashVersionNotice(previous.Context.Settings, settings); notice != "" {
		lines = append(lines, notice)
	}
	if notice := editFormatNotice(previous.Context.Settings.EditFormat, settings.EditFormat); notice != "" {
		lines = append(lines, notice)
	}
	if admission.Role == core.RolePrimary {
		lines = append(lines, Delegation(admission.SubagentSettings))
	}
	if len(message.Skills) > 0 || len(previous.Skills) > 0 {
		lines = append(lines, "Read the relevant SKILL.md before using a skill from the supplied catalog.")
	}
	if settings.Sandbox != "" {
		lines = append(lines, settings.Sandbox)
	} else if previous.Context.Settings.Sandbox != "" {
		lines = append(lines, SandboxOffNotice)
	}
	if admission.Role == core.RolePrimary && len(settings.Checks) > 0 {
		lines = append(lines, ChecksGuidance(settings.Checks))
	}
	return lines
}

// bashVersionNotice announces that commands run in another version of Bash than before, for example because PATH changed, or is empty when the model has nothing to learn from it.
func bashVersionNotice(previous, current store.ContextSettings) string {
	if previous.BashPath == "" || current.BashVersion == "" || current.BashVersion == previous.BashVersion {
		return ""
	}
	return "Bash is now version " + current.BashVersion + "."
}

// toolChangeNotices lists what changed about the tools of a run that had them before and still has them: project checks, the sandbox, the Bash version, the edit format and the kinds of files the model reads.
func toolChangeNotices(previous, current store.ContextSettings, admission core.Admission) []string {
	var lines []string
	primary := admission.Role == core.RolePrimary
	if primary && !slices.Equal(current.Checks, previous.Checks) {
		if len(current.Checks) == 0 {
			lines = append(lines, "uio no longer runs project checks after your final answer.")
		} else {
			lines = append(lines, "Project checks changed. "+ChecksGuidance(current.Checks))
		}
	}
	if current.Sandbox != previous.Sandbox {
		lines = append(lines, sandboxNotice(current.Sandbox))
	}
	if notice := bashVersionNotice(previous, current); notice != "" {
		lines = append(lines, notice)
	}
	if notice := editFormatNotice(previous.EditFormat, current.EditFormat); notice != "" {
		lines = append(lines, notice)
	}
	if current.Images && !previous.Images || current.PDFs && !previous.PDFs {
		lines = append(lines, "This model reads "+ReadableKinds(current.Images, current.PDFs)+". "+FileGuidance(current.Images, current.PDFs))
	}
	return lines
}

// sandboxNotice announces that summary describes the sandbox from now on, or that the sandbox is gone when it is empty.
func sandboxNotice(summary string) string {
	if summary == "" {
		return SandboxOffNotice
	}
	return "Sandbox changed. " + summary
}

// firstGrant announces tool access to a model that never read the tool rules, with the rules and the skill catalog.
func firstGrant(rules Rules, catalog string) []string {
	lines := []string{GrantedNotice, rules.Text()}
	if catalog != "" {
		lines = append(lines, strings.TrimSuffix(catalog, "\n"))
	}
	return lines
}

// Access is the tool access of a conversation at one moment, for a comparison with what its frozen texts say.
type Access struct {
	Tools bool
	// Rules are the tool rules in force, with the sandbox.
	Rules Rules
	// Discovery holds the paths and the automatic skills that a first grant names.
	Discovery session.Context
}

// AccessChange returns the notices that a compacted start repeats: those about tool access and the sandbox that current needs because frozen, the system prompt with the opening notes of the first message, says something else. It is empty when frozen still holds, or when notes, the notices in front of the latest message, already say it.
func AccessChange(frozen, notes string, current Access) string {
	// A conversation from before the system prompt named missing tools has the notice of a revocation in its first message instead.
	started := !strings.Contains(frozen, NoToolsGuidance) && !strings.Contains(frozen, RevokedNotice)
	summary := current.Rules.Settings.Sandbox
	var lines []string
	switch {
	case started && !current.Tools:
		lines = []string{RevokedNotice}
	case !started && current.Tools:
		discovery := current.Discovery
		// A message that grants the tools again repeats only some of the rules, so its notice alone is not enough.
		if strings.Contains(notes, current.Rules.Text()) {
			return ""
		}
		lines = firstGrant(current.Rules, formatSkillCatalog(discovery.Dir, discovery.SkillsPath, discovery.GlobalSkillsPath, discovery.Skills))
	case current.Tools && summary == "" && strings.Contains(frozen, sandboxOpening), current.Tools && summary != "" && !strings.Contains(frozen, summary):
		lines = []string{sandboxNotice(summary)}
	}
	text := strings.Join(lines, "\n")
	if strings.Contains(notes, text) {
		return ""
	}
	return text
}

// PatchRemovedNotice tells the model that apply_patch is gone, because the frozen system prompt may still ask for it.
const PatchRemovedNotice = "The apply_patch command is no longer available. " + ShellEditGuidance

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

// Delegation explains in one paragraph how a primary run starts subagents. It ends with the limit, so the model can plan its work around it instead of finding it through a refusal. It leaves out the default model and how to change it: the user states a wish for these, and uio help explains the options. A subagent that tries to delegate is refused in the same way.
func Delegation(settings core.SubagentSettings) string {
	// A zero limit forbids all children, not just parallel children. Do not suggest a command that the root policy would refuse, there or for a limit of one.
	switch {
	case settings.MaxSubagents <= 0:
		return "Delegation is disabled this run; you cannot start subagents."
	case settings.MaxSubagents == 1:
		return "Delegate with uio, giving all needed context: uio --name anne '...'. Reuse a name to follow up. Only 1 subagent can be active at a time."
	}
	return fmt.Sprintf("Delegate with uio, giving all needed context and separate files or worktrees: uio --name anne '...' & uio --name bea '...' & wait. Reuse a name to follow up. "+subagentLimit, settings.MaxSubagents)
}

// subagentLimit is the sentence that names the limit when more than one subagent may run.
const subagentLimit = "Up to %d subagents can be active at a time."

// delegationNotice is what a message says after the limit of subagents changed: the new limit alone while the model may still start several, and the whole guidance when the example in it changes too.
func delegationNotice(before, after core.SubagentSettings) string {
	switch {
	case before.MaxSubagents == after.MaxSubagents:
		return ""
	case before.MaxSubagents > 1 && after.MaxSubagents > 1:
		return fmt.Sprintf(subagentLimit, after.MaxSubagents)
	}
	return Delegation(after)
}

// settingNotices lists the model-visible settings that differ between two messages, one line each in a stable (sorted) order. Settings the model cannot act on in its current situation are left out: tool and subagent settings without tools, and subagent settings for non-primary roles. The default model and effort of new subagents are left out, because the delegation guidance does not name them. A nil previous means there is nothing to compare with, so the initial settings add no noise.
func settingNotices(previous *store.ContextSettings, current store.ContextSettings, tools bool, role core.RunRole) []string {
	if previous == nil {
		return nil
	}
	values := func(settings store.ContextSettings) map[string]any {
		return map[string]any{
			"model": settings.Model, "effort": settings.Effort,
			"max_steps":    limitOrNone(int64(settings.MaxSteps)),
			"token_budget": limitOrNone(settings.TokenBudget), "subagent_budget": settings.SubagentBudget,
			"run_timeout_seconds": limitOrNone(int64(settings.RunTimeout)), "tool_timeout_seconds": settings.ToolTimeout,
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

// noLimit is how a notice names a limit that is off.
type noLimit struct{}

// String returns the text for the model.
func (noLimit) String() string { return "no limit" }

// limitOrNone returns the limit of a run for a notice. Zero means no limit, which a bare 0 would not tell the model.
func limitOrNone(limit int64) any {
	if limit == 0 {
		return noLimit{}
	}
	return limit
}
