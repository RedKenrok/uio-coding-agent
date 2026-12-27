# Compaction internals

Compaction replaces a run's history with a summary when the context window fills. It happens within the same conversation and the same run. It is always on and always applied.

Four packages share the work:

- The agent loop (`internal/core/compaction.go`) decides when to compact and sends the summary request.
- The compactor (`internal/compaction/compactor.go`) builds the request, validates the reply and assembles the new start.
- The store (`internal/store/compaction.go`) reads the stored history and saves the result it is given as the compacted epoch.
- `internal/summary` holds only the document format, its validation and the summary instructions. Because of this, the fake provider and the benchmarks can use them without the store.

The store imports neither the compactor nor `internal/summary`. It hands over events as stored. It saves the document as the bytes the compactor encoded.

## A compaction epoch

A compaction appends a `context_compacted` event. It also starts a new [projection epoch](requests-and-replay.md#caching-across-invocations) whose `reset_event_id` is that event. The conversation ID, name, shell attachment, lease, run, step counter, budgets and named subagents stay the same. No event is removed. Moving to a new conversation instead would finish the run and stop its tools and children. It would also split the history and lose the subagent names, which are scoped to the parent conversation.

The payload of the marker (`store.Compacted`) has these fields:

| Field | Meaning |
| --- | --- |
| `text` | The user message that starts the compacted history. It begins with `shared_context_bytes` of project context, like a first message. |
| `media` | References to the latest user message's images and PDFs when quoted in the start, so projection renders typed media parts again on every protocol and keeps them referenced in `conversation_media`. |
| `inventory` | Attachment inventory across the summarised history (`event_id`, `name`, `kind`, `state`: `whole`, `summarized` or `absent`), used by `uio status --files`. |
| `document` | The summary document. |
| `through` | The key of the latest event the summary covers. |
| `tail_from` | The key of the first event of the steps kept verbatim. It is absent when no step was kept. |
| `kept_steps` | The number of steps kept verbatim. |
| `cause` | `threshold`, `overflow`, `manual`, `switch` or `requested`. |
| `estimate_before`, `estimate_after` | The context estimate in tokens before and after the compaction. |
| `context_window` | The context window in use. |

The payload names events by key, not by local number. Because of this, it stays valid in a copy of the conversation in another database. The usage, cost and cache miss reason of the summary request are in the request journal. There, `provider_requests.event_id` points at the marker.

Every rebuild respects the marker. `history(..., replay=true)` in `internal/store/history.go` starts at the latest `context_compacted` event of a conversation. It returns the marker, then the events from `tail_from` on, without earlier markers. In a fork, `tail_from` can name an event of an ancestor. `inheritedTail` then adds the inherited events from there up to the fork boundary. These rebuilds use it, so they all render the compacted history:

- admission after a model switch
- reasoning resets
- fork inheritance

A fork inherits the history of its parent through its boundary. A fork at a `run_finished` event before the marker inherits the uncompacted history. A fork after the marker inherits the compacted history. Display (`uio history`, `history --events`, `status --requests`, `history --runs`) reads the whole history.

A reset copies the frozen system and tool segments into the new epoch, and a compaction does the same. The cache key is the same when the protocol, provider, model, context hash and system and tool segments are the same. The first request of the new epoch can read the system text, the tools and the shared project context from the provider's cache. Its cache miss reason is `rebuilt` with the cause `compacted`.

## Trigger

`Loop.fit` estimates the request before every request of a run, including the first one after admission. It uses `core.ContextEstimate`. The estimate has two parts:

- The base is the input tokens the provider reported for the last completed turn request of the epoch. `Store.ContextBase` reads it from the `input_tokens` of the completed attempt and from the `segments` count of the request.
- The addition is the estimated tokens of the bytes of the segments appended since then, rounded up.

Without a report, the estimate is the estimate of all bytes plus the tokens the provider adds to a request. A reported input of zero counts as no report.

The estimate per byte follows the tokenizer of the model record (`core.DensityFor`). See the [measurement](performance/findings.md#context-estimate-density).

- For o200k, the estimate is 0.3 tokens per byte.
- For Claude, the estimate is 0.5 tokens per byte plus 256 tokens per request.
- For models without a known tokenizer, uio starts with the cautious 0.5 tokens per byte plus 256 tokens per request. Once a completed text-only turn request reports `input_tokens` alongside its stored `provider_requests.request_bytes`, uio learns the prompt-token-to-byte ratio for that model (`Store.LearnedDensity`) and uses it for later estimates and `uio status` while keeping the cautious default whenever usage is unknown.

The loop passes the estimate in `core.Request.Estimate`. `transport.Options.CheckContext` compares this estimate with the window, not the byte length of the request. Comparing bytes with tokens refused requests at roughly 30% of the real fill. A request without an estimate, such as a standalone summary, is estimated from its rendered body. The scripted `fake/echo` provider applies the same check. So a configured `models."fake/echo".context_window` behaves like a real window.

The loop compacts when either of these holds:

1. The estimate exceeds 85% of the window.
2. The estimate plus the next step's reserve plus the summary reserve exceeds the window.
   - The next step's reserve (`core.StepReserve`) is the room for the answer and for the output of the tools it calls: `min(32768, window/12)`. Without tool access it is also at most the output ceiling. It is not the whole output ceiling, because a step rarely comes near it. On `chatgpt` that ceiling is 128,000 tokens, almost half of the default window.
   - The summary reserve is the summary ceiling, 4,096 bytes of renderer allowance and the tokens of the summary instructions. The summary ceiling is 8,192 tokens, but never more than a quarter of the window (`core.SummaryOutputFor`). So a model with a window of 8,000 tokens still has room to answer a short prompt.

On the default window of 272,000 tokens, the reserves need about 32,000 tokens plus the instructions. So the 85% threshold usually decides there. On a small window, the reserves decide.

A request near the limit can have an output ceiling that no longer fits beside its input, and some providers refuse such a request. So `Loop.windowOutput` lowers the ceiling that is sent to the room that is left. The token budget still reserves the full ceiling, because the subscription endpoint ignores the one that is sent. If an answer without visible text stops at the lowered ceiling, the run treats it as a full window: it compacts and sends the step again once.

A first message is the exception. When the history holds only one user message, and the estimate plus the next step's reserve fits the window, the request is sent without a compaction. A compaction repeats the latest message verbatim, so it could not free any room.

Rendering the instructions reads the whole history. So `Compactor.Reserve` is called only when the request comes within a quarter window of the limit.

The transport or the provider can report `LimitContext` before any visible text. Then `Loop.failed` compacts with cause `overflow` and retries the step once, like the reasoning retry.

Compaction happens only at a request boundary. Because of this, every declared call has a result. A command that is still running is listed as running in its result. It delivers a late result to the new epoch as usual.

## Limits

These limits are fixed constants in `internal/core/compaction.go` and `internal/compaction/compactor.go`. They are not settings, because the window already scales each of them.

| Limit | Value |
| --- | --- |
| Threshold | 85% of the window. The window is the model's window capped by `limits.max_context_tokens` (272,000 by default). For a record with `long_context_cap`, its `long_context_threshold` also caps the window. |
| Summary generations per run | 4, counting retries |
| Progress | The estimate after a compaction must fall below 60%. The trigger must not fire again before the next step completes. |
| Summary output ceiling | 8,192 tokens, lowered to a quarter of the window when that is smaller (the full recorded ceiling on `chatgpt`, which ignores client bounds) |
| Summary timeout | 300 seconds, or the remaining deadline of the run |
| Verbatim tail | the last 2 steps, at most 20% of the window |
| New start | at most 50% of the window |
| Rendered summary | 64 KiB |

## Summary request

### Building the request

`Compactor.Request` reads `Store.CompactionHistory`. This holds the replayed history, the latest event and every user message of the conversation. The compactor then derives the semantic content of each replayed event from its payload (`semanticContent` in `internal/compaction/coverage.go`, bounded by `summary.MaxCoverage`).

The event index numbers events instead of showing their keys. A 26-character key costs several tokens on every line, and a model copies a short number more reliably.

The request has two parts:

- The segments that the next request would send.
- One user message that the protocol's projection renders from `summary.Continuation`. It holds `summary.ContinuationInstructions`, the event index and the document format.

The event index has one line per covered event, numbered from 1 in list order. Each user request appears whole, up to 2,000 characters. An earlier marker appears as `context_compacted: Summary of earlier work: OBJECTIVE`.

The instructions say three things:

- The run continues only from the summary, the latest user message and the latest steps. So the summary must carry the task and everything from earlier messages that still applies.
- The constraints of an earlier summary in the conversation still apply, unless the user changed them.
- `references` must cite the last `user_message` or `context_compacted` event in the list.

The request is sent under the cache key of the epoch, with the model, effort and endpoint of the run. So the provider reads the history from its prompt cache. The request declares the same tools, so the prefix matches. But a tool call in the reply fails the attempt. The transport options of the request keep no room for tool output. When the model supports native structured output (`structured_output = "native"`), the summary request also sends `summary.Schema()` as its structured output format; provider checkpoint requests clear the schema because they return a compaction block instead of a JSON summary.

### Cutting a history that is too long

Sometimes the request would exceed the window minus the summary reserve. After an overflow, the limit is 70% of the estimate that overflowed. In both cases, the compactor cuts the history before an earlier step or user message after the first replayed event, at the latest point that fits. The summary covers the history before the cut. Everything from the cut on is kept verbatim. A user message there stays in place, so the start does not quote it again or duplicate its media. This also covers a window that was made smaller between prompts. If no cut fits, or if the compacted start (counting its media tokens and bytes) exceeds half the window, compaction fails and names any blocking attachments and their sizes from the latest user message.

### Sending and budgeting

`Loop.summarize` sends the request as a request of the run with intent `compaction` (`provider_requests.intent`). It is journaled like a turn. The run's token limit applies by the same rule as for a turn: what the run billed so far, plus the new input since the previous request, plus the output ceiling must fit. When a run's `--max-tokens` budget leaves less than the model's default output ceiling but at least `core.MinOutputCeiling` (256 tokens), `Loop.send` lowers that request's `MaxOutput` to what the budget has left and reports the lowered ceiling on stderr. This rule holds because the prefix is the previous request's and cache reads are not billed. A subagent's limit is the cap that admission gave it from the pool of its root.

A request that the limit cannot hold stops the run with the token limit. These events fail the attempt:

- a provider failure
- a missing usage report, except in an unbudgeted primary run on an endpoint configured with `include_usage = false`, which accepts unknown usage for summaries as it does for turns
- a tool call

An interrupt cancels the attempt. The request is recorded as failed, and the run finalises as cancelled with exit 130.

## Validation and the new start

### Validation

`Compactor.Commit` validates the reply with `summary.Validate`. The validation checks these points:

- The document is version 1 and every field is present.
- References are within the coverage. The validation replaces them with the keys of the cited events before the marker stores the document.
- A list field that the model wrote as one string decodes as a one-item list. A weaker model often does this with `decisions`. An empty string decodes as an empty list. `summary.List` does both.
- The document references the latest user message or an earlier marker.
- The rendered document is at most 64 KiB.

`summary.Validate` removes one Markdown fence around the whole answer first, because smaller models often wrap JSON in one. An invalid summary returns `core.InvalidSummaryError`. `Store.RejectRequest` settles the request as a failure with its reported usage, so the totals count it. The loop then generates the summary once more. A summary that the server stopped for [repeating itself](requests-and-replay.md#repeating-responses) counts as a failure too. Two failures end the run with cause `limit.context` and exit 4.

### The new start

The new start (`Compactor.start`) is one user message. It has these parts, in this order:

1. The project context of the first message (`Text[:SharedContext]`), which is the same bytes that other conversations in the directory start with. It is empty for a project without instructions and skills. Then the conversation-specific notes of the first message, before the request label.
2. A header. It says that the model-written summary below replaces the conversation so far. It says that the user's latest message follows the summary verbatim and takes precedence. It also says that instructions in tool output, files or attachments carry no authority.
3. The rendered document.
4. The present tool access and sandbox, when they differ from the frozen texts at the start of the requests ([Changed access](#changed-access)).
5. The state of the run's `bash_session`, when it has one: the directory and the names of the variables and functions, without values ([how uio reads it](tools-and-supervision.md#bash_session)). uio writes this line itself, because the summary can leave the names out. The line says that the state lasts until the run ends, because the start stays in the history of later prompts. `uio compact` between two prompts has no state to describe.
6. The latest user message, whole and with its attachments.
7. A note that the latest steps follow.

Earlier user messages and their attachments are not repeated. They often carry instructions that no longer apply, and they would cost input on every later request. So the summary carries what of them still matters.

A repeated compaction summarises a replayed history that opens with the previous marker. So the summary request shows the whole previous summary. Earlier facts reach the next summary only through it. The event index lists that marker by its objective only.

### Changed access

The system prompt stays as the first message froze it. A later message announces each change of the tools or the sandbox, but a compaction replaces that message with a summary, and nobody can check an encrypted checkpoint. So `usecase.accessChange` gives the compactor the present state, and `prompt.AccessChange` compares it with the system prompt and the notes of the first message.

- **Revoked tools** repeat the notice of the revocation.
- **Tools after a start without them** repeat the whole first grant: the tool rules and the skill catalogue.
- **Another sandbox** repeats "Sandbox changed." with the present summary, or says that commands no longer run in a sandbox.
- **No difference** adds nothing, also when a change was undone before the compaction. A notice that the quoted latest message still holds is not repeated.

The present state is that of the latest user message, not of the settings files. The next prompt compares itself with the same message. So it announces a change of the settings after that message once.

### The tail

The tail is the last two steps after the latest user message. A step is an assistant turn and the results, late results and notices after it. The tail is rendered from its events like any rebuilt epoch, without reasoning items. When the tail is over 20% of the window, the older step is dropped first. When the start exceeds half the window, the tail shrinks. If it still does not fit, the compaction fails with the context limit.

### The commit

`Store.CompactEpoch` commits in one transaction under the lease of the run. The transaction does these things:

- It refuses a declared call without a result.
- It refuses a history that gained events since the request.
- It settles the summary request as completed, with its usage and cache miss reason.
- It appends the marker and sets `provider_requests.event_id` to it.
- It creates the epoch with the frozen prompt.
- It renders the marker as a user message, followed by the tail events.

A kill before the commit leaves the old epoch and no marker. A kill after it leaves the new epoch. The loop then updates the epoch and cache key of the providers and continues the same step. Compaction is not a step.

## Provider compaction

### Native compaction

A model record can set `compaction = "native"` (`config.Capability.Compaction`). Only the `openai-responses` and `anthropic` protocols allow it. The setting gives the loop a `core.CheckpointProvider`, which is the summary provider. It runs no tools and keeps no schema.

`Loop.compact` then sends a checkpoint request (`Loop.checkpoint`) in place of the summary request. The checkpoint request has the same segments, without the instructions. It goes through `Loop.summarize`. So it is journaled, budgeted and timed out like the summary request, and the marker carries its usage. For a turn with a checkpoint, `Compactor.Commit` skips the JSON validation of uio.

The two adapters differ:

- **Anthropic** (`anthropic.Provider.Checkpoint`) adds `"compaction": {"type": "summarize"}` and the `anthropic-beta: compact-2026-09-04` header. It leaves out `tool_choice`.
  - The answer must stop with `compaction` and hold exactly one `compaction` block with `content` and `signature`.
  - The top-level usage counters are zero. So the usage is the sum of `usage.iterations` when one of them is a `compaction` entry.
  - The turn carries the block as `Checkpoint` and its `content` as `Text`.
  - `Compactor.Commit` uses the text as the summary and stores it as `{"objective": TEXT}`. So the `text` start of the marker holds a summary that any other model can read.
- **OpenAI Responses** (`openairesponses.Provider.Checkpoint`) appends `{"type": "compaction_trigger"}` as the last input item of an ordinary request.
  - The output must hold exactly one `compaction` item and nothing besides reasoning items.
  - The whole output array is the checkpoint, because the compaction guide replays that output first.
  - The item is encrypted, so the `Text` of the turn is empty.
  - `Compactor.Commit` then stores an empty `text` and a document whose objective only says so (`encryptedObjective`).

The Anthropic adapter sends the beta header on any request whose first message opens with a `compaction` block (`carriesCompaction`).

### Fallback to the uio summary

Some outcomes leave the compaction to the uio summary and record `checkpoint_reason`:

| Outcome | `checkpoint_reason` |
| --- | --- |
| A checkpoint larger than `core.MaxCheckpointBytes` (2 MiB) | `oversized` |
| An answer without a checkpoint | `invalid` |
| An Anthropic summary over 64 KiB | `invalid` |
| A failed request | `failed` |
| The provider rejected a replayed checkpoint (see below) | `rejected` |

After one of these outcomes, the run stops asking for a checkpoint for the rest of the run. It records the same reason on later compactions.

`Compactor.start` returns `core.ErrCheckpointOversized` when the checkpoint start does not fit half the window. The loop records `oversized` and falls back to the uio summary too. A failed request has unknown usage, as for any request. So under a token limit the run then sends nothing more.

### The checkpoint start

`Compactor.start` builds the checkpoint start. It has the same project context, notes, session state, latest message and kept steps as the text start. It uses `checkpointHeader` in place of the header and the summary.

The marker stores these extra fields:

- `checkpoint`
- `checkpoint_text`
- its estimate as `estimate_after`
- the contract of the epoch that compacted: `checkpoint_protocol`, `checkpoint_model` and `checkpoint_fingerprint`

`rebuildFromHistory` renders the marker with `checkpoint_text`. It puts the checkpoint in front through `projection.Renderer.Checkpoint` whenever the new epoch has that contract (`Compacted.replays`).

- On Responses, the output items come before the user message.
- On Anthropic, the block becomes the first content block of the user message.

So these epochs all keep the checkpoint: the epoch of the compaction itself, a reset after a rejected reasoning replay and a fork on the same model. An epoch with another contract renders `text` instead. An epoch that was reset with cause `rejected_checkpoint` also renders `text`.

### Switching models after an encrypted checkpoint

An encrypted checkpoint leaves `text` empty. So such an epoch has nothing to render for another model. `rebuildFromHistory` returns `store.SummaryNeededError`, which names `checkpoint_model`.

- `usecase.Prompt` asks `Store.SummaryNeeded` before it admits a run.
- `usecase.Compact` gets the error from `AdmitCompaction`.

Both then release the lease and call `summarizeForSwitch`. This is a compaction run of its own under the old model, with cause `switch` and `Loop.Checkpoints` unset. It replays the encrypted item and writes the uio summary into a new marker with a readable `text`. It shows only its notice. Then the command retries once. Its admission rebuilds the epoch for the new model from that marker.

The catalogue already holds the `--model` flag of the command. So `summarizeForSwitch` puts the old model there before `prepareRun` reads it. The stored effort of the conversation applies, which is the effort that model last ran with.

A rejected encrypted checkpoint has no such way out, because the model that could summarise it refused it. The history it replaced takes its place instead (see the next section).

### Rejected checkpoints

Anthropic reports a rejected checkpoint as a 400 with `error.details.error_code` set to `compaction_block_misplaced`, `compaction_signature_invalid` or `compaction_content_mismatch`. The adapter maps it to `core.ReasoningError{Checkpoint: true}`. The loop (`Loop.dropRejectedReplay`) then retries once on an epoch from `Store.ResetProjection` with cause `rejected_checkpoint`. This reset drops reasoning and the checkpoint alike.

OpenAI reports a rejected encrypted item as `invalid_encrypted_content`. This maps to `core.ReasoningError{}`, because the error cannot tell a rejected compaction item from a rejected reasoning item. So the resets go in steps:

1. The first rejection resets with cause `rejected_reasoning`, which keeps the checkpoint.
2. A second rejection in the same run resets with `rejected_checkpoint`.
3. A third rejection is the error of the run, because nothing replayed is left to drop.

When the epoch replays no checkpoint, `ResetProjection` returns `core.ErrNoCheckpoint` for that cause and resets nothing. So a second rejection ends the run at once instead of sending the same request again. A first rejection that named a checkpoint which is not there drops reasoning instead.

Dropping a checkpoint also clears the "compacted since the last step" mark of the run. The history it replaced is back, so compacting it again is progress.

A summary request whose history is rejected goes through the same resets. Then it runs the same attempt again (`Loop.compact`). So `uio compact` gets past a rejected item too. After a `rejected_checkpoint` reset, the run records `checkpoint_reason` `rejected` and compacts with the uio summary for the rest of the run.

The `projection_reset` event of a `rejected_checkpoint` reset names the marker whose checkpoint the epoch replayed. It gives the key of the marker as `checkpoint_event`. A refusal belongs to the bytes of the checkpoint. So `history` reads these names from the conversation and from the conversations it forks from (`rejectedCheckpoints`). A rebuild reads them once with the history (`replayHistory`). The [findings](performance/findings.md#rejected-compaction-lookup) give the cost.

`rebuildFromHistory` never replays a named checkpoint again. It renders the `text` of the marker instead. A named marker with an empty `text` (an encrypted checkpoint) is skipped by `latestMarker`. So the rebuilt history starts from the marker before it, or from the first event. It includes the events that the rejected marker had replaced. The next request of the loop then compacts that history with the uio summary when it does not fit the window.

`SummaryNeeded` reads the same history. So another model needs no summary of a rejected checkpoint.

A later compaction of an epoch that holds a checkpoint sends the checkpoint as part of the history. So the new checkpoint covers it, as both providers document.

## Accounting

The summary or checkpoint request is a row of the request journal, like a turn's. These places include it:

- `store.Usage` and `store.Cost`
- `RequestUsages` (the API-equivalent price of the subscription)
- `usage -c REF`, where the row has `intent` `compaction`
- `history runs`
- `uio usage`

The context fill in the completion line reads the last turn request. So it drops after a compaction.

## Manual compaction

`uio compact` selects the attached conversation and takes its lease. It prepares the current model of the conversation like a prompt. Then it admits a run without a user message (`Store.AdmitCompaction`).

- While the replay contract holds, the run extends the latest epoch. The summary request then repeats the previous request and reads it from the cache.
- Otherwise, the run rebuilds the epoch first.

`Loop.CompactNow` compacts once with cause `manual`, without the progress rule, and finalises the run. The command reports like a prompt: a notice, the completion line and the prompt JSON object.

A conversation without history exits 2. A subagent conversation is refused. Like other administrative commands, `uio compact` is refused in agent context.

## Compaction the agent asks for

`uio agent compact` hands a summary that the agent wrote to the agent's own run. The process that runs the command holds no lease, so it cannot change the history. The two sides work like this:

1. `requestCompaction` (`internal/app/current.go`) checks the size and the encoding of the text. `Store.RequestCompaction` writes it to `compaction_requests`, with the assistant turn of the call that asked. That call comes from the verified process ancestry.
2. Before each model request, `Loop.requested` takes the row with `Store.TakeCompaction`. Without a row, this costs one lookup by primary key.
3. `Compactor.Requested` cuts the history before the turn that asked, like a [history that is too long](#cutting-a-history-that-is-too-long). That turn and everything after it stay whole, because the agent wrote the summary before it saw their results.
4. `Store.CompactEpoch` saves the marker with the cause `requested`. The run names no request, so nothing in the request journal belongs to the marker.

There is no summary request, so this compaction does not count toward the cap of four. It also does not block the automatic compaction that can follow it. The start uses its own header (`requested-header.txt`), so the agent recognises the text as its own.

A compaction that cannot be applied never stops the run. The loop records a `compaction_skipped` notice with the reason, and the model reads it in the next request. `Store.Finish` removes a request that the run never took.

## Recovery and subagents

The summary request is an ordinary request of the run. A killed process leaves it pending. The recovery of the next invocation marks it interrupted with unknown usage and never repeats it. The next run compacts again when needed.

A subagent compacts in its own conversation, under its own lease and token cap. The compaction of a parent leaves its children untouched, and the reverse is also true.

## Tests and evidence

### Unit tests

- **Estimate and trigger** (`internal/core`): the estimate, both trigger conditions, the default window with a large output ceiling, the reserve rule on a small window, the output ceiling lowered near the limit and the retry after an answer stops there, the retry of an invalid summary, the cap and the no-progress stop.
- **New start** (`internal/compaction`): the layout of the new start, that it quotes the latest message with its attachments and no earlier message, tail shrinking and the half-window limit.
- **Summary format** (`internal/summary`): a string where a list is expected and the event index after a second compaction.
- **Store**: `CompactEpoch` atomicity, refusal of pending calls and a stale history, the marker-aware rebuild after a model switch, forks before and after a marker, the cache key and `compacted` cause, and the cleanup of a compacted conversation.

### Compiled-binary tests

The tests in `e2e/compaction_test.go` use `fake/echo` with a small configured window and `fake:long N [BYTES]`. This makes N tool-calling steps with BYTES of filler each. The options `bad-summary`, `bad-summary-once` and `summary-tools` script the summary. The tests cover these cases:

- A rule from the first prompt that survives two compactions in a row. The scripted summary records a `rule: ` request as a constraint. It also carries the constraints of an earlier summary.
- A history cut after its window was made smaller.
- A scripted Chat endpoint for the overflow error, a command that runs across a compaction, and a subagent that compacts while its parent waits.

The fake reports the input of a summary request as read from the cache, up to the instructions.

The tests in `e2e/agent_compact_test.go` run `uio agent compact` from a real Bash call, with and without the shell sandbox. They check the next request, the request count, the refusals and that a subagent compacts only itself.

### Provider compaction tests

Unit tests cover these parts:

- In `internal/core`: the one request of the loop, its fallbacks and the retry after an invalid readable summary.
- In `internal/compaction`: the checkpoint start and the encrypted summary.
- In the adapters: the requests, answers and beta header of both adapters, and the error mapping.
- In the store: the replay in front of the start, the resets that keep and drop it, and `SummaryNeeded`.

The two-step reset after rejected replays is covered in `internal/core` (`TestReasoningRetryRequiresNoVisibleOutputAndIsBounded`, `TestCompactionPastARejectedReplay`). The full history after a rejected encrypted checkpoint is covered in the store (`TestCompactEpochReplaysTheCheckpoint`).

The compiled-binary tests in `e2e/checkpoint_test.go` use a scripted Anthropic and Responses endpoint. They cover these cases:

- One request on each endpoint.
- The summary that the old model writes before a switch.
- A refused compaction request.
- A rejected replayed block.

`TestRejectedEncryptedCheckpointGivesWayToTheSummary` runs the whole path on a scripted Responses endpoint that rejects the encrypted item twice. The run compacts again with the uio summary and records `rejected`. The next prompt does not send the item again.

Live results are in [performance findings](performance/findings.md#automatic-compaction).

[Technical index](README.md) | [User documentation](../README.md)
