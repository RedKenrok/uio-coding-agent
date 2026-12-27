package core

import (
	"encoding/json"
	"fmt"
	"strings"
)

// NoticeReason says why uio wrote a notice. The list can grow without a schema or codec change, because every notice carries the exact text the model reads and the role it is shown with.
type NoticeReason string

const (
	// NoticeLateResults carries the results of commands that finished after their call's result was delivered.
	NoticeLateResults NoticeReason = "late_results"
	// NoticeSchemaCorrection asks the model to answer again after a final answer that did not match the run's schema.
	NoticeSchemaCorrection NoticeReason = "schema_correction"
	// NoticeCheckFailed sends a project check that failed after a final answer back to the model.
	NoticeCheckFailed NoticeReason = "check_failed"
	// NoticeResponseLoop tells the model that its response was discarded because it repeated itself.
	NoticeResponseLoop NoticeReason = "response_loop"
	// NoticeAssistantPartial keeps the text of a response that was interrupted while it streamed.
	NoticeAssistantPartial NoticeReason = "assistant_partial"
	// NoticeRunRecovered tells the model that the previous run was interrupted and finished by recovery.
	NoticeRunRecovered NoticeReason = "run_recovered"
	// NoticeProjectChanged announces that a fork moved to a new folder, carrying the new project's instructions, skills and sandbox rules without rewriting the inherited prompt prefix.
	NoticeProjectChanged NoticeReason = "project_changed"
	// NoticeInstructionsRefreshed carries updated AGENTS.md instructions appended after history by "uio status --refresh" without rewriting the cached prompt prefix.
	NoticeInstructionsRefreshed NoticeReason = "instructions_refreshed"
	// NoticeCompactionSkipped tells the model that the compaction it asked for with "uio agent compact" was not applied.
	NoticeCompactionSkipped NoticeReason = "compaction_skipped"
)

// NoticeRole is the role a notice is shown to the model with. It is a fixed pair: a new role would need every codec to learn it.
type NoticeRole string

const (
	// NoticeUser is a user message. Text that holds command output or other untrusted data must use it, so the data never gains the authority of system or developer text.
	NoticeUser NoticeRole = "user"
	// NoticeSystem is the protocol's system or developer role, for text that only uio writes.
	NoticeSystem NoticeRole = "system"
)

// Notice is the payload of a notice event: text the model reads that is neither a user message, a tool result nor an answer. Text and Media are what the model reads. The other fields are details for uio history; codecs never read them.
type Notice struct {
	Reason NoticeReason `json:"reason"`
	Role   NoticeRole   `json:"role"`
	Text   string       `json:"text"`
	Media  []Media      `json:"media,omitempty"`
	// Calls are the delivered results of a late_results notice.
	Calls []ToolResultEvent `json:"calls,omitempty"`
	// Command and Outcome name the failed check of a check_failed notice, and Hook the hook setting when the command was a hook.
	Hook    string `json:"hook,omitempty"`
	Command string `json:"command,omitempty"`
	Outcome string `json:"outcome,omitempty"`
	// Files records the captured instruction file metadata for NoticeInstructionsRefreshed so status can detect later changes on disk.
	Files json.RawMessage `json:"files,omitempty"`
}

// LateResultsNotice lists each call's labeled results under the call's ID, so the model can match them to the call that listed the commands as still running, and the images and PDFs those commands printed. It is a user message, because command output must not gain the authority of system or developer text.
func LateResultsNotice(calls []ToolResultEvent) Notice {
	var media []Media
	var builder strings.Builder
	for index, call := range calls {
		if index > 0 {
			builder.WriteString("\n")
		}
		text := call.Result.ModelOutput
		if text == "" {
			text = call.Result.Output
		}
		builder.WriteString("Results of commands that were still running when call " + call.ProviderID + " returned:\n" + text)
		media = append(media, call.Result.Media...)
	}
	return Notice{Reason: NoticeLateResults, Role: NoticeUser, Text: builder.String(), Media: media, Calls: calls}
}

// SchemaCorrectionNotice is a user message, like the request whose answer it corrects.
func SchemaCorrectionNotice(text string) Notice {
	return Notice{Reason: NoticeSchemaCorrection, Role: NoticeUser, Text: text}
}

// Notice is a user message, because it repeats the check's output, which is untrusted data.
func (failure CheckFailure) Notice() Notice {
	return Notice{Reason: NoticeCheckFailed, Role: NoticeUser, Text: failure.Message(), Hook: failure.Hook, Command: failure.Command, Outcome: failure.Outcome}
}

// ResponseLoopNotice leaves out the repeated text, because reading the pattern again would invite the model to continue it. It is a user message, because a system message after tool results makes many local chat templates render the earlier turns differently.
func ResponseLoopNotice() Notice {
	return Notice{Reason: NoticeResponseLoop, Role: NoticeUser, Text: "Your previous response was stopped because it repeated itself. It was discarded and none of its calls ran. Continue the task with a different approach."}
}

// PartialNotice keeps an interrupted response's text, marked so the model does not take it for a finished answer or think its calls ran.
func PartialNotice(text string) Notice {
	return Notice{Reason: NoticeAssistantPartial, Role: NoticeSystem, Text: "Incomplete earlier response (no calls executed):\n" + text}
}

// RecoveredNotice warns the model that commands of the interrupted run may have changed files without a recorded result.
func RecoveredNotice() Notice {
	return Notice{Reason: NoticeRunRecovered, Role: NoticeSystem, Text: "The previous run was interrupted. Tool outcomes marked unknown must be checked against the filesystem."}
}

// CompactionSkippedNotice says why the history stays as it was. It is a user message, because the reason can name an attachment, and that name is untrusted data.
func CompactionSkippedNotice(reason string) Notice {
	return Notice{Reason: NoticeCompactionSkipped, Role: NoticeUser, Text: "The compaction you asked for was not applied: " + reason + ". The conversation is unchanged."}
}

// ProjectChangedNotice introduces a new working directory and project context after a fork with --here. It uses the user role because it carries repository instructions and skill metadata.
func ProjectChangedNotice(text string) Notice {
	return Notice{Reason: NoticeProjectChanged, Role: NoticeUser, Text: text}
}

// InstructionsRefreshedNotice carries refreshed AGENTS.md content appended after history so the cached prefix stays unchanged. It uses the user role because it carries repository instructions.
func InstructionsRefreshedNotice(text string, files json.RawMessage) Notice {
	return Notice{Reason: NoticeInstructionsRefreshed, Role: NoticeUser, Text: text, Files: files}
}

// Known reports whether this build knows the event kind. A newer uio can add kinds, and an older one must not rebuild a history it cannot read in full.
func (kind EventKind) Known() bool {
	switch kind {
	case EventRunStarted, EventUserMessage, EventAssistantTurn, EventToolStarted, EventToolResult, EventNotice, EventRunFinished, EventProjectionReset, EventContextCompacted:
		return true
	}
	return false
}

// Replayed reports whether the model reads events of this kind. A rebuilt epoch renders them and a summary covers them; the other kinds only record what happened.
func (kind EventKind) Replayed() bool {
	switch kind {
	case EventUserMessage, EventAssistantTurn, EventToolResult, EventNotice, EventContextCompacted:
		return true
	}
	return false
}

// UnknownEventError reports an event kind that a newer uio wrote, so this build cannot rebuild the history without losing what the model read.
type UnknownEventError struct{ Kind EventKind }

// Error tells the user what to do, because nothing in this build can read the event.
func (unknown *UnknownEventError) Error() string {
	return fmt.Sprintf("the conversation holds a %q event, which this version of uio does not know; install a newer uio to continue it", unknown.Kind)
}
