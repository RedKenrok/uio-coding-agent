package core

// LimitKind identifies the operational ceiling that stopped execution.
type LimitKind string

const (
	LimitContext LimitKind = "context_limit"
	LimitSteps   LimitKind = "step_limit"
	LimitTokens  LimitKind = "token_limit"
	LimitTime    LimitKind = "time_limit"
	LimitOutput  LimitKind = "output_limit"
	// LimitLoop is a response that the server stopped because it repeated itself. A higher output limit would not help, so it is kept apart from LimitOutput.
	LimitLoop   LimitKind = "loop_limit"
	LimitParent LimitKind = "parent_limit"
)

// EventKind identifies an append-only conversation event.
type EventKind string

const (
	EventRunStarted      EventKind = "run_started"
	EventUserMessage     EventKind = "user_message"
	EventAssistantTurn   EventKind = "assistant_turn"
	EventToolStarted     EventKind = "tool_started"
	EventToolResult      EventKind = "tool_result"
	EventRunFinished     EventKind = "run_finished"
	EventProjectionReset EventKind = "projection_reset"
	// EventContextCompacted marks a compaction: the history before it is replaced by the summary and verbatim parts its payload holds.
	EventContextCompacted EventKind = "context_compacted"
	// EventNotice holds any other text the model reads, as a Notice payload with its reason.
	EventNotice EventKind = "notice"
)

// RunRole determines whether a run owns or shares a budget.
type RunRole string

const (
	RolePrimary  RunRole = "primary"
	RoleSubagent RunRole = "subagent"
)

// UserRequestLabel and AgentRequestLabel precede the request text that ends every user message, after any discovery context and notices. A subagent's messages use the agent label. Compaction finds a request by its label.
const (
	UserRequestLabel  = "User request\n"
	AgentRequestLabel = "Agent request\n"
)

// SegmentRole identifies a frozen semantic request segment.
type SegmentRole string

const (
	SegmentSystem      SegmentRole = "system"
	SegmentTools       SegmentRole = "tools"
	SegmentUser        SegmentRole = "user"
	SegmentAssistant   SegmentRole = "assistant"
	SegmentToolResults SegmentRole = "tool_results"
	SegmentNotice      SegmentRole = "notice"
	// SegmentToolNote is a late_results or response_loop notice that directly follows tool results, or another tool note after them. Its bytes are the same user message a notice renders, so a client that does not know the role still sends a valid request, but the provider adapters fold its text into the last tool result before it (projection.Renderer.FoldNotes). A user message after tool results makes many local chat templates treat it as a new task and render the turns since the previous user message differently, which defeats the server's prefix cache.
	SegmentToolNote SegmentRole = "tool_note"
)

// Protocol identifies the renderer whose request bytes are frozen in an epoch.
type Protocol string

const (
	ProtocolResponses Protocol = "openai-responses"
	ProtocolChat      Protocol = "openai-chat"
	ProtocolAnthropic Protocol = "anthropic"
	ProtocolGemini    Protocol = "gemini"
)

// ToolStatus distinguishes execution from unknown outcomes recovered after interruption. ToolTimedOut and ToolOutputLimit are commands uio stopped at their own timeout or output limit: the result keeps the output they printed, and the run continues. ToolDeadline is a command uio stopped because the run reached its deadline: the result keeps the output and the time it ran, and the run then ends.
type ToolStatus string

const (
	ToolCompleted   ToolStatus = "completed"
	ToolTimedOut    ToolStatus = "timed_out"
	ToolOutputLimit ToolStatus = "output_limit"
	ToolExited      ToolStatus = "exited"
	ToolNotRun      ToolStatus = "not_run"
	ToolUnknown     ToolStatus = "unknown"
	ToolDeadline    ToolStatus = "deadline"
)
