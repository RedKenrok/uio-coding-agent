package core

import (
	"context"
	"encoding/json"
	"errors"
)

// Run is the admitted run as every repository call, tool launch and provider sees it: who it is, the lease that authorizes its writes, the epoch its requests are rendered from and the request it is sending. It holds only what is read after admission, so a value passed to every call stays small. What admission alone records, such as limits, the model choice and delegation policy, lives in Admission.
type Run struct {
	RunIdentity
	RunLease
	// RequestID is the journaled request in flight, or zero between requests. RequestBytes is the segment byte size of the next request for tokenizer ratio learning, or zero when not recorded.
	RequestID    int64
	RequestBytes int64
	// Intent is what the next journaled request is for; empty means a turn.
	Intent RequestIntent
	// Epoch is the projection epoch the run's requests are rendered from.
	Epoch int64
	// CacheKey routes the run's requests to the provider prompt cache that holds their prefix. Admission and projection resets set it together with Epoch.
	CacheKey string
	// Cache describes the provider prompt cache of the run's model, which explains cache misses.
	Cache CachePolicy
	// OutputSchema is a hash of the schema the run's turn requests send in the protocol's structured output field, or empty when they send none. Providers cache that field as part of the prefix, so a request can only read the cache of earlier requests that sent the same field.
	OutputSchema string
	// Protocol selects the renderer that turns each new event into request bytes.
	Protocol Protocol
	// Tools is the run's tool access. While it is off, the tools stay declared and any call is refused, so switching access never changes the bytes of earlier requests.
	Tools bool
	// ToolsDeclared reports that requests carry the frozen tool definitions. Only a model profile without tool support leaves them out; its earlier tool activity is then replayed as text, because such an endpoint rejects tool blocks.
	ToolsDeclared bool
	// ToolNamespace puts the declared tools inside a namespace, which the ChatGPT sign-in's endpoint expects of Responses tools.
	ToolNamespace bool
	// OmitImages and OmitDocuments tell epoch rebuilds to replace earlier stored images or PDFs with a short text note when the run's model does not read them.
	OmitImages    bool
	OmitDocuments bool
	// OmittedMedia counts earlier stored images or PDFs replaced with notes when this run started a new projection epoch.
	OmittedMedia int
}

// Admission is what starting a run records once: the run itself plus the model choice, limits, delegation policy and replay contract that admission writes to the runs table and the run_started event. Nothing reads these after admission, because the stored rows and the projection epoch carry them from then on, so they stay out of Run.
type Admission struct {
	Run
	Role   RunRole
	Model  string
	Effort string
	// AllowUnknownUsage admits an endpoint that is configured not to report usage. The run then has no token budget and no subagents, because neither could be accounted.
	AllowUnknownUsage bool
	// ReplayFingerprint identifies the endpoint details replayed bytes depend on; a change starts a new projection epoch.
	ReplayFingerprint string
	// EndpointHost is where the run's requests go (see baseurl.Host). The run's row keeps it, so a retry can tell when the provider's address changed.
	EndpointHost string
	// Schema is the canonical JSON Schema the run's final answer must match, or empty. The run_started event keeps it, so the history shows what was asked for.
	Schema json.RawMessage
	RunLimits
	SubagentSettings
}

// RunIdentity links a run to its conversation and budget tree.
type RunIdentity struct {
	Conversation string
	ID           string
	WorkDir      string
	RootRunID    string
}

// RunLease contains the credentials for protected writes and request spending.
type RunLease struct {
	Token string
}

// RunLimits bounds execution for this invocation.
type RunLimits struct {
	DeadlineMS int64
	TokenLimit int64
	MaxSteps   int
}

// SubagentSettings captures delegated choices and budgets at admission. SubagentModel and SubagentEffort are the model and effort a primary run gives new subagents, a starting point the agent may change per child; an empty effort selects the provider default. A subagent run, which may not delegate, leaves them empty.
type SubagentSettings struct {
	SubagentModel      string
	SubagentEffort     string
	SubagentTokenLimit int64
	MaxSubagents       int
}

// Call is one tool call of a model turn. It keeps local and provider identifiers separate so replay and durable tool results agree.
type Call struct {
	ID         string          `json:"id"`
	ProviderID string          `json:"provider_id"`
	Name       string          `json:"name"`
	Arguments  json.RawMessage `json:"arguments"`
}

// Turn is one completed model answer. It retains both the neutral output (text and calls) and the opaque provider replay bytes, plus the usage and cost the provider reported.
type Turn struct {
	Protocol   Protocol `json:"protocol,omitempty"`
	Provider   string   `json:"provider,omitempty"`
	Model      string   `json:"model,omitempty"`
	Effort     string   `json:"effort,omitempty"`
	ResponseID string   `json:"response_id,omitempty"`
	// Usage, CostUSD and EquivalentUSD are not stored with the turn: the request journal is the only record of usage and cost, so a purge can keep them without the conversation. EquivalentUSD is what the request would have cost at the public API prices of the same model, for a subscription that is not billed per token.
	Usage         Usage    `json:"-"`
	CostUSD       *float64 `json:"-"`
	EquivalentUSD *float64 `json:"-"`
	Text          string   `json:"text"`
	Calls         []Call   `json:"calls,omitempty"`
	// Raw is the provider's completed response as the adapter received it. The store checks it against Replay before any call may run, so a bug in an adapter cannot authorize a command the provider never sent. It is not stored: Replay is what later requests need, and keeping both would store every turn twice.
	Raw    json.RawMessage `json:"-"`
	Replay json.RawMessage `json:"replay"`
	// CacheMiss names why the provider read less of this request from its prompt cache than the earlier request with the same prefix allowed, and RebuildCause names the replay contract change behind a "rebuilt" miss. The store derives both when it records the turn and keeps them with the request, not in the event; a request that read what it could leaves them empty.
	CacheMiss    string `json:"-"`
	RebuildCause string `json:"-"`
	// Checkpoint is the provider's own compaction that a checkpoint request returned, byte for byte as a later request replays it. It is not stored with the turn: the compaction marker keeps it.
	Checkpoint json.RawMessage `json:"-"`
	// FirstOutputAtMS is when the provider delivered its first output delta, in Unix milliseconds, or zero when it delivered none. The store keeps it with the request rather than in the event, because it describes delivery, not the conversation.
	FirstOutputAtMS int64 `json:"-"`
}

// Result records tool output and its independently bounded model excerpt. Output is the captured text, which project checks read and the store leaves out (see Stored). ModelOutput is the shorter text the model reads. Events from older releases hold both.
type Result struct {
	Status   ToolStatus `json:"status"`
	Output   string     `json:"output,omitempty"`
	ExitCode int        `json:"exit_code"`
	// Signal names the signal that killed the command, such as SIGKILL, whose exit code is then 128 plus its number.
	Signal      string `json:"signal,omitempty"`
	Bytes       int64  `json:"bytes,omitempty"`
	DurationMS  int64  `json:"duration_ms,omitempty"`
	ModelOutput string `json:"model_output,omitempty"`
	// Minified is set when the excerpt was rewritten before it was cut, so the label can say so. A delivery copies it into the command status, never into the combined result the model reads.
	Minified *Minification `json:"minified,omitempty"`
	// SavedOutput names the file with the whole output, for the label to pass on. It is empty when no file was kept, and when the excerpt was cut, because the marker in it then names the file.
	SavedOutput string `json:"saved_output,omitempty"`
	// Media are what the model sees after the text: the images and PDFs a command printed, or for a combined result, those of its commands in the order of their labels.
	Media []Media `json:"media,omitempty"`
}

// Excerpt is the text the model reads: ModelOutput, or Output when the result has no separate excerpt.
func (result Result) Excerpt() string {
	if result.ModelOutput == "" {
		return result.Output
	}
	return result.ModelOutput
}

// Stored returns the result as the store keeps it, with the text the model reads as its only text.
func (result Result) Stored() Result {
	result.Output, result.ModelOutput = "", result.Excerpt()
	return result
}

// MarshalJSON writes a null exit code for a command stopped at the run deadline, because such a command has no exit status of its own, and a 0 would read as success.
func (result Result) MarshalJSON() ([]byte, error) {
	// plain has the fields of Result without this method, so encoding it does not recurse.
	type plain Result
	if result.Status != ToolDeadline {
		return json.Marshal(plain(result))
	}
	return json.Marshal(struct {
		plain
		ExitCode *int `json:"exit_code"`
	}{plain: plain(result)})
}

// Minification records which transforms rewrote a command's excerpt and the excerpt's size before and after them, measured before the cut to the model limit. Each transform is stored with its version, so a later build that changes a transform can still tell which rules produced a stored excerpt.
type Minification struct {
	Transforms    []AppliedTransform `json:"transforms"`
	Bytes         int                `json:"bytes"`
	MinifiedBytes int                `json:"minified_bytes"`
}

// AppliedTransform names one transform and the version that ran.
type AppliedTransform struct {
	Name    string `json:"name"`
	Version int    `json:"version"`
}

// Usage is the token accounting a provider reported for one request. Unknown usage stays unknown rather than making an unreported cache hit look free.
type Usage struct {
	InputUnknown  bool   `json:"-"`
	OutputUnknown bool   `json:"-"`
	Input         int64  `json:"input_tokens"`
	Output        int64  `json:"output_tokens"`
	Cached        *int64 `json:"cache_read_tokens"`
	CacheWrite    *int64 `json:"cache_write_tokens"`
	CacheWrite5m  *int64 `json:"cache_write_5m_tokens"`
	CacheWrite1h  *int64 `json:"cache_write_1h_tokens"`
	Uncached      *int64 `json:"uncached_input_tokens"`
	// Reasoning is the part of Output the provider reported as reasoning, or nil when it does not report it separately.
	Reasoning *int64 `json:"reasoning_tokens"`
	// ReportedCostUSD is what the provider says the request cost, such as OpenRouter's usage.cost, or nil when it reports none. It is the price of the upstream that served the request, which list prices cannot know, so it replaces the estimate. The stored cost of the request keeps it, so it is not part of the stored usage.
	ReportedCostUSD *float64 `json:"-"`
}

// Billed excludes reported cache reads from the operational token ceiling.
func (usage Usage) Billed() int64 {
	billed := usage.Input + usage.Output
	if usage.Cached != nil {
		billed -= *usage.Cached
	}
	return billed
}

// LimitError lets the loop distinguish budget ceilings from provider failures.
type LimitError struct {
	Kind    LimitKind
	Message string
	// Usage is what an answer that stopped at the output limit or in a loop used, when the provider reported both token counts, and nil otherwise.
	Usage *Usage
}

// ArgumentError marks a call the model shaped wrongly, such as arguments that do not match the tool schema or an undeclared tool name. The loop answers such a call with a not_run result that carries Message, instead of failing the run, so the model can correct the call; the run's step and token limits bound the retries.
type ArgumentError struct {
	Message string
}

// Error returns the model-visible explanation of what was wrong with the call.
func (err *ArgumentError) Error() string { return err.Message }

// ErrNoCheckpoint is what ResetProjection returns for cause RebuildRejectedCheckpoint when the run's epoch replays no compaction checkpoint, so the rejection cannot have been about one and nothing was reset.
var ErrNoCheckpoint = errors.New("the history replays no compaction checkpoint")

// ReasoningError requests one durable replay reset before retrying. Checkpoint is set when the provider named its own compaction, not the reasoning, as what it rejected.
type ReasoningError struct{ Checkpoint bool }

// Error describes the rejection for logs and the user.
func (rejection *ReasoningError) Error() string {
	if rejection.Checkpoint {
		return "provider rejected its replayed compaction"
	}
	return "provider rejected replayed reasoning"
}

// Error returns the message of the limit that was reached.
func (err *LimitError) Error() string { return err.Message }

// ProcessIdentity names one process without trusting a reusable PID alone: the system reuses PIDs, so the boot and the process start are recorded with it. Start is an opaque token from the operating system (the start time in microseconds) that only means something together with Boot and PID; compare it, never convert it to a time. Every stored and printed process identity uses this type and its JSON shape.
type ProcessIdentity struct {
	Boot  string `json:"boot_id"`
	PID   int    `json:"pid"`
	Start int64  `json:"start"`
}

// Process identifies a supervised command: the supervisor process and its process group.
type Process struct {
	ProcessIdentity
	Group int `json:"pgid"`
}

// Event is the durable neutral conversation record.
type Event struct {
	// ID is the event's number in this database, which orders events; Key is the stable random ID that every output shows as event_id.
	ID           int64           `json:"-"`
	Key          string          `json:"event_id"`
	Conversation string          `json:"conversation_id"`
	Run          string          `json:"run_id"`
	Kind         EventKind       `json:"kind"`
	Call         string          `json:"call_id,omitempty"`
	Payload      json.RawMessage `json:"payload"`
}

// ToolResultEvent is the payload of a tool_result event and of each call in a late_results event. Result combines the delivered commands; its model output is the labeled text the model reads. Commands lists them, in the order they finished, followed by those still running; a call that never ran a command has none.
type ToolResultEvent struct {
	CallID     string          `json:"call_id"`
	ProviderID string          `json:"provider_id"`
	Result     Result          `json:"result"`
	Commands   []CommandStatus `json:"commands,omitempty"`
}

// ToolResult decodes the payload of a tool_result event.
func (event Event) ToolResult() (ToolResultEvent, error) {
	var result ToolResultEvent
	err := json.Unmarshal(event.Payload, &result)
	return result, err
}

// Turn decodes the payload of an assistant_turn event.
func (event Event) Turn() (Turn, error) {
	var turn Turn
	err := json.Unmarshal(event.Payload, &turn)
	return turn, err
}

// Segment stores immutable renderer bytes in their original request order.
type Segment struct {
	Ordinal int             `json:"ordinal"`
	Role    SegmentRole     `json:"role"`
	JSON    json.RawMessage `json:"replay_json"`
	// Event is the event the segment was rendered from, or zero for the frozen prompt.
	Event int64 `json:"-"`
}

// History reads and extends the model-visible conversation: the request the run sends next and the turns, partial replies and epoch resets that change it.
type History interface {
	Projection(context.Context, Run) ([]Segment, error)
	// Assistant records a completed turn and settles the request that produced it.
	Assistant(context.Context, Run, Turn) (Turn, error)
	// Partial records the visible text of a reply that failed, so the next request knows what the user already saw.
	Partial(context.Context, Run, string) error
	// ResetProjection starts a fresh replay epoch without provider-specific replay after the provider rejected it. The cause is RebuildRejectedReasoning or RebuildRejectedCheckpoint; the latter returns ErrNoCheckpoint, and resets nothing, when the epoch replays no checkpoint.
	ResetProjection(context.Context, Run, string) (Run, error)
	// ContextBase reads what the last completed request of the run's epoch reported, from which the next request's context estimate starts.
	ContextBase(context.Context, Run) (ContextBase, error)
	// Correction records the message that asks the model to answer again, after a final answer that did not match the run's schema.
	Correction(context.Context, Run, string) error
	// FailedCheck records the message that sends a failed project check back to the model.
	FailedCheck(context.Context, Run, CheckFailure) error
	// ResponseLoop records the message that tells the model its response was discarded because it repeated itself.
	ResponseLoop(context.Context, Run) error
	// TakeCompaction removes and returns the compaction that a command of the run asked for, and reports whether there was one. CompactionSkipped tells the model why it was not applied.
	TakeCompaction(context.Context, Run) (CompactionRequest, bool, error)
	CompactionSkipped(ctx context.Context, run Run, reason string) error
}

// Journal records provider requests and their physical attempts, so billing stays known for requests that produced no turn and for a process that was killed mid-request.
type Journal interface {
	// BeginRequestAttempt records a request and its first physical attempt in one transaction, before the adapter sends anything, so a killed process leaves no request without an attempt. BeginAttempt and EndAttempt journal the attempts that follow.
	BeginRequestAttempt(context.Context, Run, int) (request, attempt int64, err error)
	BeginAttempt(context.Context, Run, int) (int64, error)
	EndAttempt(context.Context, Run, int64, AttemptResult) error
	// FailRequest keeps the uncertain billing of a request that produced no turn separate from model-visible history.
	FailRequest(context.Context, Run) error
	// RejectRequest settles a completed summary request that produced no compaction, with the usage and cost its turn reported, so the run's totals include it.
	RejectRequest(context.Context, Run, Turn) error
}

// ToolLedger records supervised processes and their results. A process is recorded before it may run, so recovery can always find and stop what a killed run left behind.
type ToolLedger interface {
	// StartTool records a command's process before the command may run.
	StartTool(context.Context, Run, Command, Process) error
	// FinishCommands records the results of commands that exited. A delivery, when given, is recorded in the same transaction, so the result that completes a call's delivery costs one commit.
	FinishCommands(context.Context, Run, []Finished, *Delivery) error
	// ToolResult records the result of a call that ran no command, such as a refused list.
	ToolResult(context.Context, Run, Call, Result) error
	// LateResults records commands that finished after their call was delivered, as one note before the next request.
	LateResults(context.Context, Run, []Delivery) error
	// Processes lists the run's processes that still need cleanup; CleanProcess and Unverifiable record how that cleanup ended.
	Processes(context.Context, Run) ([]Process, error)
	CleanProcess(context.Context, Run, Process) error
	Unverifiable(context.Context, Run, Process) error
}

// BudgetTree lets a root find the child runs it must finalize before it finishes itself. A child's share of the root's budget is a fixed cap that admission records, so the loop enforces it like any other run token limit.
type BudgetTree interface {
	// Children and RecoverChild let a finishing run finalize its entire durable run tree.
	Children(context.Context, Run) ([]Run, error)
	RecoverChild(context.Context, Run) (Run, error)
}

// Repository commits loop activity behind a lease-aware persistence boundary. It is the composition of the parts above, so code that needs only one concern, such as a request journal or a test double, can depend on that part alone.
type Repository interface {
	History
	Journal
	ToolLedger
	BudgetTree
	// Finish records the run's outcome, gives every unanswered call a result and releases or keeps the lease.
	Finish(context.Context, Run, Outcome) error
}

// Request is everything a provider adapter needs to send one model request. Each value travels here rather than in the adapter or the context, so an adapter holds only its endpoint settings and a reset epoch never needs to reach it.
type Request struct {
	Segments []Segment
	// Estimate is the estimated input tokens, which the transport compares with the context window before sending. Zero means unknown, and the transport estimates from the rendered request.
	Estimate int64
	// MaxOutput overrides the adapter's configured output ceiling for this request when positive, such as when lowered to fit a small --max-tokens budget.
	MaxOutput int
	// CacheKey routes the request to the provider prompt cache that holds its prefix. It is empty for a standalone request outside a conversation, which has no cache to share.
	CacheKey string
	// Attempts journals each physical attempt of the request; its zero value journals nothing.
	Attempts AttemptObserver
}

// CheckpointProvider asks the provider for its own compaction of a history: the request's segments up to the cut, with the same system text and tools as the conversation. The returned turn holds the compaction in Checkpoint, and on a provider whose compaction is readable its summary in Text; an encrypted compaction leaves Text empty. A turn without Checkpoint means the provider answered with something else.
type CheckpointProvider interface {
	Checkpoint(context.Context, Request) (Turn, error)
}

// Provider produces completed turns while reporting output deltas. The callback receives each piece of visible text, and an empty string for output that shows no text yet, such as reasoning or tool call arguments, so the caller can time the first output of any kind.
type Provider interface {
	Next(context.Context, Request, func(string)) (Turn, error)
}

// Tool authorizes a process identity before launching work and supports recovery cleanup. Commands validates a call strictly and returns the commands it lists, with an *ArgumentError when the model shaped the call wrongly; Launch runs one of them. Read is the lenient reading of the same call, for a call that will not run, such as one refused while tool access is revoked: it returns whatever commands the arguments name, or nil. InOrder reports whether a command shares state with others for which it reports the same: the loop runs those one after another, in the order of the calls and their lists, for the whole run. Edits reports whether the later commands of the same list must wait until a command has ended, because it changes files that they can read.
type Tool interface {
	Commands(Call) ([]string, error)
	Read(Call) []string
	InOrder(Command) bool
	Edits(Command) bool
	Launch(context.Context, Run, Command, func(Process) error, func(string) error) (Result, error)
	Stop(context.Context, Process) error
}

// BusyError identifies a lease that still belongs to a live process.
type BusyError interface{ Busy() bool }

// Outcome describes how a run ends, and what the finishing step does with the lease and with calls that never got a result.
type Outcome struct {
	Status  RunStatus
	Cause   Cause
	Message string
	// Recovered marks a run finalized by a later invocation after its owner stopped.
	Recovered bool
	// Release drops the conversation lease; otherwise the caller keeps it for its next action.
	Release bool
	// Interrupted supplies the result recorded for each declared tool call that has none. started reports whether the call's process was launched.
	Interrupted func(started bool) Result
	// Check is the result of the project checks that ran after a limit stopped the run, or nil; run_finished records it.
	CheckResults []CheckResult
	Check        *CheckReport
	// HookResults are the hooks that ran during the run and after it, kept apart from CheckResults so a check report never lists a hook.
	HookResults []CheckResult
}
