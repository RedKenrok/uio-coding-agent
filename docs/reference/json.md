# JSON interfaces

`--json` writes one UTF-8 JSON object, followed by a newline, to stdout. Progress and diagnostics stay on stderr. The object never includes provider credentials. `uio help json COMMAND` prints a short form of each command's fields.

Every result follows these rules:

- Every result starts with `"schema_version":1`. Each result type has its own version. The version rises only when a field changes its meaning or goes away.
- New fields can appear in any version, so a consumer should ignore fields it does not know.
- Lists sit in named members, such as `conversations` or `events`. Because of this, a result can gain fields next to them.
- Every field this page names is always present. A field is `null` when its value is unknown or unset, and `[]` for an empty list.
- IDs are opaque strings. Timestamps and durations are integer milliseconds.
- Runtime metadata is not part of the frozen provider request prefix.

## Naming rules

New fields follow these rules, so a script can rely on them across commands:

- `id` is the ID of the object it sits in, such as a conversation in `list`. A field that refers to a conversation from another object is `conversation_id`, and the same holds for `run_id` and `event_id`.
- A conversation that a result names is the object `{"id","name"}`, or the full conversation object of `list` where a result describes it.
- Token counts and costs are always in one [usage object](#usage-object) named `usage`, never spread over the result.
- A cost is in US dollars and its name ends in `_cost_usd`. A size in bytes ends in `_bytes`, a time in `_ms`, a count of things in `_count` when the plain name would be a list.
- `status` is a word from a closed list, such as `completed` or `failed`. A failure is always `failed`, never `failure` or `error`.
- `reason` and `cause` are stable codes that can gain values, and `message` is the text for people next to them. A script reads the code and shows the message.
- A field keeps one type: a name that is a list in one result is never a number in another.

## Usage object

Every result that reports tokens uses the same object:

```json
{"input_tokens":21002,"output_tokens":75,"cache_read_tokens":20752,"cache_write_tokens":0,"cache_write_5m_tokens":null,"cache_write_1h_tokens":null,"uncached_input_tokens":250,"reasoning_tokens":68,"billed_tokens":325,"estimated_cost_usd":0,"api_equivalent_cost_usd":0.0031,"unreported_requests":{"cache_write_1h_tokens":1,"cache_write_5m_tokens":1}}
```

The fields mean the following:

- `input_tokens` includes cache reads and cache writes.
- `cache_write_tokens` and `uncached_input_tokens` are the counts the provider reported. They are `null` when the provider did not report them.
- `cache_write_5m_tokens` and `cache_write_1h_tokens` keep Anthropic's split of cache writes by lifetime.
- `reasoning_tokens` is part of `output_tokens`. It is `null` when a request did not report it separately. Anthropic never reports it separately.
- `billed_tokens` is input minus cache reads plus output. This is how `--max-tokens` counts.
- `estimated_cost_usd` covers requests that are billed per token.
- `api_equivalent_cost_usd` covers the requests of a subscription, priced at the public API prices.

Each cost is 0 when the total has no such requests. A member sums the requests that reported it, so one local or unpriced request does not hide what the others cost. `unreported_requests` counts, per member, the requests that did not report it, so `{"estimated_cost_usd":3}` means the cost leaves out 3 unpriced requests. It is `{}` when the total is complete. A member that no request reported is `null`, not zero. The text forms show the same counts, as in `$14.82 (+ 3 unpriced)`. Events do not carry usage. `status --requests [-c REF]` shows it per request.

## Prompt

A successfully admitted prompt emits an object:

```json
{"schema_version":1,"conversation_id":"conversation","run_id":"run","status":"completed","cause":null,"message":null,"model":"openai/model-id","effort":"low","response":"hello","steps":1,"usage":{"input_tokens":10,"output_tokens":2,"cache_read_tokens":null,"cache_write_tokens":null,"cache_write_5m_tokens":null,"cache_write_1h_tokens":null,"uncached_input_tokens":null,"reasoning_tokens":null,"billed_tokens":12,"estimated_cost_usd":null,"api_equivalent_cost_usd":0,"unreported_requests":{"cache_read_tokens":1,"cache_write_1h_tokens":1,"cache_write_5m_tokens":1,"cache_write_tokens":1,"estimated_cost_usd":1,"reasoning_tokens":1,"uncached_input_tokens":1}},"duration_ms":120,"compactions":[],"limit_check":null,"hooks":[],"output":null,"retry_of":null}
```

The fields mean the following:

- `compactions` lists each [compaction](../compaction.md) of the run in order. It is `[]` when the run did not compact. Each entry has:
  - `event_id`: the ID of its `context_compacted` event.
  - `cause`: `threshold`, `overflow`, `manual`, or `requested` for a summary that the agent wrote with `uio agent compact`. A `context_compacted` event can also hold `switch`, the summary written before another model continues.
  - `estimate_before` and `estimate_after`: the estimated input tokens before and after the compaction.
  - For a model with native [provider compaction](../compaction.md#provider-compaction), `checkpoint_bytes`: the size of the provider's compaction that the new history starts with.
  - `checkpoint_reason` (`failed`, `invalid`, `oversized` or `rejected`) instead of `checkpoint_bytes`, when the run compacted without a provider compaction.
- `usage` includes the summary and compaction requests.
- `response` is text from the final assistant turn. It does not include the commentary that comes with intermediate tool requests.
- `steps` counts completed provider turns.
- `effort` is `null` when no explicit level is set.
- `status` is one of four values. The list never gains more. The values are `completed`, `stopped`, `failed` and `cancelled`. A run is `stopped` when a limit, a failed [project check](../tools-and-subagents.md#check-commands-after-the-model-finishes) or a failed `after_edit` [hook](../tools-and-subagents.md#hooks) ended it.
- `cause` says why the run ended. It is a dotted code that can gain values, so a script must accept codes it does not know. The codes are:
  - `limit.steps`, `limit.tokens`, `limit.time`, `limit.context`, `limit.output`, `limit.loop` and `limit.parent`. `limit.loop` means that the server stopped the model because it [repeated itself](../tools-and-subagents.md#when-the-model-repeats-itself). A higher output limit does not help then.
  - `check.failed`
  - `hook.failed`
  - `schema.mismatch`
  - `provider.auth`, `provider.quota`, `provider.rate_limit`, `provider.unavailable` and `provider.rejected`
  - `local.failure`
  - `interrupted`
- `message` is the error text for people. `cause` and `message` are both `null` when the run completed.
- The [exit code](commands.md#exit-codes) follows from the status and cause.
- `limit_check` is the result of the [project checks](../tools-and-subagents.md#check-commands-after-the-model-finishes) that ran once after a step, token or context limit or a repeating response stopped a run that changed files. It is `{"passed":true}`, or `passed` is false with the `command` that failed and its `outcome`, such as `failed with exit 1`. It is `null` when no check ran after a limit. This includes every run that did not stop for one of these reasons.
- `hooks` lists each [hook](../tools-and-subagents.md#hooks) that ran, in the order it first ran. It is `[]` when no hook ran. Each entry has:
  - `hook`: `after_edit` or `after_run`.
  - `command`, `status` (`passed`, `failed` or `unavailable`) and `attempts`.
  - `exit_code`: `null` when the hook did not exit by itself, such as after a timeout.
- `output` is the validated answer of a run with `--schema`, as a JSON value. It is `null` without `--schema` and when the run did not produce one. In that case `response` keeps the text the model wrote, which can contain a Markdown fence around the value.
- `retry_of` is the run whose prompt [`uio retry`](commands.md#retry-details) sent again. It is `null` for a new prompt. `retry --json` prints this object for its new run.

When a command with `--json` fails before writing a result (such as an unknown flag, a missing attachment, empty input, a busy conversation, missing trust or a stale `retry --expect` run ID), stdout receives one error object instead of staying empty, while the exit code and stderr message stay the same:

```json
{"schema_version":1,"run_started":false,"exit_code":3,"cause":"conversation.busy","message":"conversation busy (conversation abc, run def, owner PID 123); use a separate --name","conversation_id":"abc","run_id":"def"}
```

Stable pre-run `cause` values include `usage`, `input.missing`, `input.empty`, `conversation.busy`, `conversation.project_mismatch`, `trust.required`, `retry.unexpected_run`, `agent.refused`, `conflict`, `interrupted` and `local.failure`. `conversation_id` and `run_id` are populated when a busy conversation error identifies the active run, and `null` otherwise. A plain `--schema` run without `--json` still leaves stdout empty on failure. After admission, stdout carries the prompt result envelope even for a nonzero exit. This also holds with `--output FILE`: the file is only written on exit 0, and the envelope of a failed run goes to stdout. A second interrupt may end the process before any envelope.

## JSON stream

`uio --json-stream` and `uio retry --json-stream` print one JSON object per line on stdout. uio flushes each line as it writes it. stdout holds nothing else: no answer text, colours or progress. Diagnostics go to stderr. `--json-stream` cannot be combined with `--json`.

Every line has these fields:

- `version` (1).
- `seq` (1, 2, 3 and so on, in the order the lines were written).
- `type`.
- `run_id`, on every line after admission.

A consumer must accept fields and event types it does not know. A change that breaks a consumer gets a new `version`. Lines follow delivery order. The commands of one call run in parallel, so their `command.finished` lines can come in any order.

| Type | Fields | When |
| --- | --- | --- |
| `run.started` | `conversation_id`, `model`, optional `retry_of` | Once, after admission. |
| `request.started` | `request` (1, 2, 3 and so on) | Before each model request. |
| `text.delta` | `request`, `text`, `provisional` (always true) | Answer text as it arrives. Never with `--schema`. |
| `turn.finished` | `request`, `final`, `text` | Each stored model turn, and the visible text of a response that was discarded because it repeated itself. `final` marks the turn that ends the run, so it is false for a discarded response. With `--schema`, a final turn has no `text`. |
| `usage` | `request`, `usage` (the usage object of [usage](#usage-object)) | After each stored model turn. |
| `command.started` | `command_id`, `call_id`, `index`, `count`, `label` | Each command of a Bash call as it starts. `label` is the redacted command name (or `apply_patch` or `uio`), without arguments or full command text. |
| `command.finished` | `command_id`, `call_id`, `index`, `count`, `status`, `exit_code`, `duration_ms`, `bytes`, optional `signal` | Each command as it ends. `status` is `not_run` for a command that could not run, without the other outcome fields. |
| `check.finished` | `command`, `status`, `attempts`, `exit_code` | Each [project check](../tools-and-subagents.md#check-commands-after-the-model-finishes), with `status` `passed`, `failed` or `unavailable`. |
| `hook.finished` | `hook`, `command`, `status`, `attempts`, `exit_code` | Each [hook](../tools-and-subagents.md#hooks) that ran, with the fields of `check.finished`. |
| `compaction.started` | none | Before a summary request. |
| `compaction.finished` | `event_id`, `cause`, `estimate_before`, `estimate_after` | After each [compaction](#prompt). |
| `subagent.started` | `subagent_run_id`, `conversation_id`, `name` | A subagent run under this run. uio looks for new subagents every second while commands run, and again when each command ends. |
| `subagent.finished` | `subagent_run_id`, `status`, optional `cause` | A subagent run that ended. |
| `run.finished` | `exit_code`, `result`, optional `dropped_events` | Last line of an admitted run. `result` is the object `--json` prints. |
| `error` | `run_started`, `exit_code`, `cause`, `message`, optional `conversation_id`, optional `run_id` | Last line when the command fails before its run finishes, such as a refusal before admission or a misuse of the flags. `run_started` is `false` before admission; `conversation_id` and `run_id` name the active run on `conversation.busy`. `cause` uses the same stable codes as `--json` pre-run errors. |

`request.started`, `text.delta`, `usage`, `compaction.*`, `check.finished`, `hook.finished` and `subagent.*` are optional. A run that has nothing to report for them prints none. `text.delta` is provisional. Sometimes a `request.started` line comes before the `turn.finished` of the earlier request. Then the run sent that request again, and its earlier deltas are void. `turn.finished` holds the stored text. For a response that was [discarded because it repeated itself](../tools-and-subagents.md#when-the-model-repeats-itself), it holds the text that was shown. Commands are named by ID and outcome only, never by their text or output. A subagent's own output never enters the stream.

A stream ends with exactly one `run.finished` or `error` line, as long as stdout can be written. Its `exit_code` is the process exit code. A stream without one is incomplete, for example after a second Ctrl+C or a crash. When the reader closes stdout, uio cancels the run, finalises it and exits 130 with a note on stderr. A slow reader makes the run wait. Once the run is cancelled, it no longer waits, and `dropped_events` counts the lines it left out.

```json
{"version":1,"seq":1,"type":"run.started","run_id":"run","conversation_id":"conversation","model":"openai/gpt-6-sol"}
{"version":1,"seq":2,"type":"request.started","run_id":"run","request":1}
{"version":1,"seq":3,"type":"text.delta","run_id":"run","provisional":true,"request":1,"text":"hel"}
{"version":1,"seq":4,"type":"usage","run_id":"run","request":1,"usage":{"input_tokens":10,"output_tokens":2,"cache_read_tokens":null,"cache_write_tokens":null,"cache_write_5m_tokens":null,"cache_write_1h_tokens":null,"uncached_input_tokens":null}}
{"version":1,"seq":5,"type":"turn.finished","run_id":"run","final":true,"request":1,"text":"hello"}
{"version":1,"seq":6,"type":"run.finished","run_id":"run","exit_code":0,"result":{"schema_version":1,"conversation_id":"conversation","run_id":"run","status":"completed","cause":null,"message":null,"model":"openai/gpt-6-sol","effort":null,"response":"hello","steps":1,"usage":{"input_tokens":10,"output_tokens":2,"cache_read_tokens":null,"cache_write_tokens":null,"cache_write_5m_tokens":null,"cache_write_1h_tokens":null,"uncached_input_tokens":null,"reasoning_tokens":null,"billed_tokens":12,"estimated_cost_usd":null,"api_equivalent_cost_usd":0,"unreported_requests":{"cache_read_tokens":1,"cache_write_1h_tokens":1,"cache_write_5m_tokens":1,"cache_write_tokens":1,"estimated_cost_usd":1,"reasoning_tokens":1,"uncached_input_tokens":1}},"duration_ms":120,"compactions":[],"limit_check":null,"hooks":[],"output":null,"retry_of":null}}
```

## Last answer

`uio last --json` identifies the selected conversation and the successful run that supplied the answer.

- For an inherited answer, `conversation_id` is the selected fork and `run_id` belongs to its ancestor.
- `response` is the final text as the model wrote it.
- `output` is the accepted JSON value for a prompt with `--schema`. Otherwise it is `null`.

```json
{"schema_version":1,"conversation_id":"conversation","run_id":"run","response":"{ \"answer\": true }","output":{"answer":true}}
```

A warning about a newer unsuccessful or unfinished prompt goes to stderr, not into the object. If no answer qualifies, stdout holds the general error object with the cause `usage`, and the command exits 2. Without `--json`, stdout is empty.

## Context

`uio status --json` includes a `context` object inside `conversation` (see [Status](#status)), with these fields:

- `conversation_id`: the inspected conversation.
- `run_id` and `last_completed_event_id`: the run and the newest event that the stored input holds. Both are empty before the first request.
- `model` and `context_window`: these come from the latest prompt's settings.
- `reserved_output_tokens`: the part of the window kept free for the next step, which is the answer and the output of its tools. It is a twelfth of the window, and at most 32,768 tokens. When the window is unknown, it is the output ceiling.
- `estimated_input_tokens`: the estimate that the run loop uses.
- `available_tokens`: the window minus the input and the reserved output, and at least 0. An unknown window makes `context_window` and `available_tokens` null.
- `run_active`: true while a run holds the conversation.
- `notes`: a list of sentences about the limits of the figures.
- `breakdown`: the sources of the estimate, in a fixed order. The order is `harness`, `project_context`, `conversation`, `command_results`, `attachments`, `summaries`, `notices`, `request_overhead` and `adjustment`. Each entry has `source`, `bytes` and `estimated_tokens`. The tokens add up to `estimated_input_tokens`. The `adjustment` entry has no bytes and can be negative.
- `estimate`: how the estimate was made. It has these fields:
  - `method`: `bytes`, or `reported_plus_bytes` when the estimate starts from a provider report.
  - `tokens_per_thousand_bytes`, `request_overhead_tokens` and `tokenizer`.
  - `reported_input_tokens`: null for `bytes`.

Two options add more fields to `conversation.context`. Empty lists are omitted.

- With `--files`, `files` lists the attachment names present whole in the next request (including those carried by a compacted start). `attachments` lists each attachment with `name`, `kind` (`text`, `image` or `pdf`), `state` (`whole`, `summarized` or `absent`) and `estimated_tokens` (`0` when not `whole`).
- With `--instructions`, `instructions` lists the instructions file and `skill:NAME` for each listed skill. `instruction_sources` lists each source in order with `kind` (`instructions` or `skill`), `name` and, for a skill, `state` (`listed` or `requested`).

```json
{"run_id":"run","last_completed_event_id":"event","model":"openai/gpt-6-sol","context_window":272000,"estimated_input_tokens":2140,"reserved_output_tokens":22666,"available_tokens":247194,"conversation_id":"conversation","breakdown":[{"source":"harness","bytes":1075,"estimated_tokens":323},{"source":"project_context","bytes":963,"estimated_tokens":289},{"source":"conversation","bytes":4200,"estimated_tokens":1260},{"source":"command_results","bytes":900,"estimated_tokens":270},{"source":"attachments","bytes":0,"estimated_tokens":0},{"source":"summaries","bytes":0,"estimated_tokens":0},{"source":"notices","bytes":0,"estimated_tokens":0},{"source":"request_overhead","bytes":0,"estimated_tokens":0},{"source":"adjustment","bytes":0,"estimated_tokens":-2}],"estimate":{"method":"bytes","tokens_per_thousand_bytes":300,"request_overhead_tokens":0,"tokenizer":"o200k","reported_input_tokens":null},"run_active":false,"notes":["The window, reserved output and tokenizer are those of the latest prompt; changed settings apply at the next prompt."]}
```

## Status

`status --json` returns `{"schema_version":1,"conversation":null}` when there is no current conversation. Otherwise it returns `conversation`, including the [context object](#context) under `context`:

```json
{"schema_version":1,"conversation":{"id":"conversation","name":"investigation","origin":"shell","parent_id":null,"work_dir":"/project","last_active_at_ms":123,"model":"openai/model-id","effort":"low","usage":{"input_tokens":10,"output_tokens":2,"cache_read_tokens":null,"cache_write_tokens":null,"cache_write_5m_tokens":null,"cache_write_1h_tokens":null,"uncached_input_tokens":null,"reasoning_tokens":null,"billed_tokens":12,"estimated_cost_usd":null,"api_equivalent_cost_usd":0,"unreported_requests":{"cache_read_tokens":1,"cache_write_1h_tokens":1,"cache_write_5m_tokens":1,"cache_write_tokens":1,"estimated_cost_usd":1,"reasoning_tokens":1,"uncached_input_tokens":1}},"last_run_id":"run","last_run_usage":{"input_tokens":10,"output_tokens":2,"cache_read_tokens":null,"cache_write_tokens":null,"cache_write_5m_tokens":null,"cache_write_1h_tokens":null,"uncached_input_tokens":null,"reasoning_tokens":null,"billed_tokens":12,"estimated_cost_usd":null,"api_equivalent_cost_usd":0,"unreported_requests":{"cache_read_tokens":1,"cache_write_1h_tokens":1,"cache_write_5m_tokens":1,"cache_write_tokens":1,"estimated_cost_usd":1,"reasoning_tokens":1,"uncached_input_tokens":1}},"sandbox":{"enabled":true,"network":"off","gaps":[],"hidden_files":[".env",".env.*"],"hidden_untracked_files":["credentials.json",".netrc",".pypirc","id_rsa","id_ed25519","*.pem","*.key","*.p12","*.pfx"],"protected_paths":[],"editable_paths":[],"problem":null},"undo":{"run_id":"run","file_count":3,"uncertainty":[]},"cleanup":{"eligible_at_ms":2592000123,"kept_by":"attached","deferred_conversations":0,"deferred_bytes":0,"crowded_snapshot_stores":0},"conversation_start":[{"key":"sandbox.network","value":"off","flag":"--network"}],"subagents":{"model":"openai/model-id","effort":null}}}
```

The fields mean the following:

- `usage` covers the conversation, and `last_run_usage` covers its latest run.
- `context` holds the [context estimate](#context) for the conversation (with `files`, `attachments`, `instructions` and `instruction_sources` populated when `--files` or `--instructions` is passed).
- `name`, `parent_id` and `work_dir` are `null` when unset.
- `last_run_id`, `last_run_usage`, `model` and `effort` are `null` for a conversation with no run. `effort` is also `null` when no explicit level is set.
- `conversation_start` lists the settings that flags chose when the conversation [started](../configuration.md#how-long-a-flag-counts), each with its `key`, `value` and `flag`. It is `[]` when there are none. Values that look like secrets are redacted.
- `subagents` holds the `model` and `effort` that a flag chose for new subagents. A part that no flag chose is `null`, and `""` stands for the main model or the provider's default effort. `subagents` is `null` when no flag chose either.
- `sandbox` is the shell sandbox that the conversation runs with. It has the fields of [doctor's `sandbox`](doctor-json.md).
- `instructions` is omitted when no `AGENTS.md` files were captured; when present, each entry holds `path`, `scope` (`global`, `root` or `project`) and `state` (`unchanged`, `changed`, `missing` or `unreadable`), without the file's text.
- `cleanup` tells when automatic cleanup may remove the conversation. `eligible_at_ms` is the first moment the age rules allow it. It can be in the past, and it is `null` for a subagent's conversation, which goes with its root. Eligible is not removed. `kept_by` names what keeps the conversation now (`running`, `attached`, `subagent` or `fork`), or is `null`. `deferred_conversations` and `deferred_bytes` count the large conversations of every project that automatic cleanup leaves to `uio cleanup`, and `crowded_snapshot_stores` the file snapshot stores that `uio cleanup` repacks. `cleanup` is `null` when the database could not be read for it.
- `undo` names the run that `uio undo` would restore next and how many files it changed. It is `null` when there is no such run. Its `uncertainty` holds the reasons of [`diff --json`](#conversation-commands), and with any reason undo needs `--run` and `--force`.

With `--requests`, `status --requests [-c REF] --json` prints the per-request object described under [History](#history) instead. With `--refresh`, `status --refresh [-c REF] --json` returns `{"schema_version":1,"conversation_id":"...","refreshed":true,"instructions":[{"path":"AGENTS.md","scope":"project","state":"refreshed"}]}`.

## List

`list --json` returns the live conversations. `list --project --json` returns the same object with only the [matching conversations](commands.md#project-listings). No matches gives `"conversations":[]`. A matching subagent can have a `parent_id` outside the filtered list.

```json
{"schema_version":1,"conversations":[{"id":"conversation","name":"investigation","origin":"shell","parent_id":null,"work_dir":"/project","last_active_at_ms":1796837093347}]}
```

The fields mean the following:

- `origin` is `shell`, `new`, `fork` or `subagent`.
- `parent_id` identifies the parent of a fork or a subagent, for tree rendering.
- `name`, `parent_id` and `work_dir` are `null` when unset.
- Deleted conversations are excluded.
- Nested names are scoped to their parent conversation.

## Active runs

`list --active --json` and `list --active --project --json` return full IDs and the elapsed time in milliseconds. An empty snapshot returns `{"schema_version":1,"runs":[]}`. Inside a primary agent run, `runs` contains only the children of that run.

```json
{"schema_version":1,"runs":[{"conversation_id":"conversation","name":"investigation","run_id":"run","root_run_id":null,"model":"fake/echo","elapsed_ms":1250,"owner":"live","phase":"provider","settled_requests":1}]}
```

The fields mean the following:

- `name` is `null` for an unnamed conversation.
- `root_run_id` is `null` for a primary run. Children follow their root, but they can appear without it.
- `owner` is `live`, or `unknown` when process inspection fails.
- `phase` is `provider` for a pending request, `tool` for a started tool without a result, and `unknown` otherwise. This records the last known state. It does not guarantee progress.
- `settled_requests` counts the requests with a recorded finish time, failures included.

## Search

`search [-c REF] QUERY --json` returns an object with `matches`, `total` and `next_cursor`:

```json
{"schema_version":1,"matches":[{"conversation":{"id":"conversation","name":"investigation","origin":"shell","parent_id":null,"work_dir":"/project","last_active_at_ms":1796837093347},"role":"user","event_id":"eysjqjrk1kekr1nxmhcks850dg","excerpt":{"before":"","match":"hello","after":""},"forks":[]}],"total":1,"next_cursor":null}
```

`matches` holds one page of entries (default 20, controlled by `--limit` and `--after`), ordered by most recently active conversation first (or chronologically with `-c REF`). Each entry has these fields:

- `conversation`: the conversation as in `list`.
- `role`: `user` for a user message, `assistant` for the text of an answer, `command` for a Bash command with `--commands`, or `name` when the conversation name matched.
- `event_id`: the event that holds the match (`""` when only the conversation name matched). `uio fork --at` with it branches right before the run of that event.
- `excerpt`: `before`, `match` and `after`. They hold the earliest match of the matched text, with the text around it, on one line. `before` and `after` start or end with `…` where text was cut.
- `forks`: the IDs of the live forks that inherit the matched message, or `[]`.

`total` counts every matching conversation (or every matching event with `-c REF`), also those not in `matches`. `next_cursor` is the cursor to pass to `--after` for the next page, or `null` after the final page. No match is `{"schema_version":1,"matches":[],"total":0,"next_cursor":null}`.

## History

`history [-c REF] --json` and `history --events [-c REF] --json` return the events in durable history order. This includes inherited fork events and nested conversation events:

```json
{"schema_version":1,"events":[{"event_id":"3k7q0d9w2hx5bmr8tq4yc1nzfa","conversation_id":"conversation","run_id":"run","kind":"user_message","call_id":null,"payload":{"instruction":"hello","cwd":"/project"}}]}
```

The fields mean the following:

- Every event has `event_id`, `conversation_id`, `run_id`, `kind` and `payload`.
- In `history --events`, each `user_message` keeps only its `local_settings.settings_digest` by default. Add `--settings` to expand the stored settings snapshot inline. A message also keeps `local_settings.conversation_start`, the values that flags chose when the conversation started, and `local_settings.kept_subagents`, the `model` and `effort` that a flag chose for new subagents. Each is absent when no flag chose any.
- An event ID is a random string. It stays the same when a conversation moves to another database. Every `event_id` of the JSON output uses it, and so does a payload that points at another event.
- `call_id` is set for `tool_started` and `tool_result` events. It is `null` for the others.
- `payload` is an object specific to the event kind. It is not a string that contains encoded JSON.
- Kind values and their lifetime rules are documented in [storage events](../technical/storage.md). The tool events are described with the [Bash tool](bash-tool.md).
- Payloads include raw provider diagnostics and stored replay representations. These can differ across protocols.
- History and tool output can contain sensitive content. Treat all stored text as data when you display it in a terminal.
- An empty history is `"events":[]`.

History keeps every event of a compacted conversation. A `context_compacted` event holds these fields:

- `document`: the summary. Its `references` are the IDs of the events it cites.
- `text`: the start text that replaced the earlier history.
- `through` and `tail_from`: the IDs of the latest summarised event and of the first event kept verbatim.
- `kept_steps`, `cause` and the estimates.
- `usage`: the usage of its summary request. A `requested` compaction has no summary request, and its `document` holds only `objective`, the text the agent wrote.

With [provider compaction](../compaction.md#provider-compaction), the event adds these fields:

- `checkpoint`: the provider's compaction, as the epoch replays it. It is an Anthropic block with its readable `content`, or the encrypted OpenAI output items.
- `checkpoint_text`: the start that follows the checkpoint.
- `checkpoint_protocol`, `checkpoint_model` and `checkpoint_fingerprint`: the contract of the requests that can send the checkpoint back.
- `checkpoint_reason`: this field replaces `checkpoint` when there is none.
- `usage` then describes the provider compaction request.

For provider compaction on Anthropic, `document.objective` holds the provider's summary. On OpenAI, `text` is empty, and `document.objective` only says that the compaction is encrypted.

`status --requests [-c REF] --json` returns one entry per settled model request of the conversation. A request is settled when it completed, failed or was interrupted. The list includes requests inherited through a fork. It excludes subagent conversations:

```json
{"schema_version":1,"requests":[{"conversation_id":"conversation","run_id":"run","event_id":"3k8v2m5c0rq7bxn1hd9wf4tyas","turn":1,"step":2,"intent":"turn","status":"completed","model":"chatgpt/gpt-6.1-sol","effort":"low","usage":{"input_tokens":21002,"output_tokens":75,"cache_read_tokens":20752,"cache_write_tokens":0,"cache_write_5m_tokens":null,"cache_write_1h_tokens":null,"uncached_input_tokens":250,"reasoning_tokens":68,"billed_tokens":325,"estimated_cost_usd":0,"api_equivalent_cost_usd":0.0031,"unreported_requests":{"cache_write_1h_tokens":1,"cache_write_5m_tokens":1}},"cache_read_share":0.988,"cache_miss_reason":null,"rebuild_cause":null,"duration_ms":4210,"first_output_ms":3105,"output_tokens_per_second":67.9}]}
```

The fields mean the following:

- `turn` counts user messages from 1. `step` counts requests within that turn.
- `intent` is `turn`, or `compaction` for the summary or provider compaction request of a compaction. A `compaction` request repeats the step it followed. The plain-text form prints `compact` as its step.
- `event_id` is the request's `assistant_turn` event, or the `context_compacted` event of a summary request. It is `null` for a failed or interrupted request. Such a request follows the requests its run sent before it.
- `status` is `completed`, `failed` or `interrupted`. The plain-text form prints it as the step of a request that did not complete.
- A request's counters and cost add up all its attempts, retries included. So the rows add up to the run totals.
- `usage` is the request's [usage object](#usage-object).
- `cache_read_share` is `cache_read_tokens` divided by `input_tokens`. It is `null` when either is unknown.
- `cache_miss_reason` is `null` when the request read what the cache could hold. Otherwise it is `first`, `rebuilt`, `below_minimum`, `expired`, `schema`, `unexplained` or `unknown` (see the [conversations guide](../conversations.md#prompt-cache)).
- `rebuild_cause` is `compacted`, `rejected_reasoning`, `rejected_checkpoint`, `model`, `provider`, `endpoint` or `renderer` for a `rebuilt` miss. It is `null` otherwise.
- `model` is the `provider/model` that answered. `effort` is the effort it was sent, or `null` for the provider default.
- `duration_ms` runs from recording the request before it was sent to recording how it ended. So it includes retries and the reading of the whole response.
- `first_output_ms` is the time from that start to the first output delta of any kind. The delta can be text, reasoning, a tool call or the start of an output item.
- `output_tokens_per_second` divides `output_tokens` by the time from the first output to the end.
- Timing is `null` when it was not recorded. The rate is also `null` when that time is zero.
- A conversation without settled requests returns `[]`.

The plain-text form prints the same values as a table with a total row. Unknown values read `unknown`, and a cache hit leaves the miss reason empty.

`history [-c REF] --reasoning --json` returns one entry per completed model request. The entries are numbered like those of `status --requests`:

```json
{"schema_version":1,"requests":[{"conversation_id":"conversation","run_id":"run","event_id":"3k8v2m5c0rq7bxn1hd9wf4tyas","turn":1,"step":1,"reasoning":"**Calculating modular equations** ...","usage":{"input_tokens":21002,"output_tokens":75,"cache_read_tokens":20752,"cache_write_tokens":0,"cache_write_5m_tokens":null,"cache_write_1h_tokens":null,"uncached_input_tokens":250,"reasoning_tokens":68,"billed_tokens":325,"estimated_cost_usd":0,"api_equivalent_cost_usd":0.0031,"unreported_requests":{"cache_write_1h_tokens":1,"cache_write_5m_tokens":1}}}]}
```

`reasoning` is the stored readable reasoning. It can be Anthropic thinking text, a Responses reasoning summary or reasoning text, or Chat `reasoning_details`, `reasoning` or `reasoning_content` that the profile replays. It is `null` when the turn holds none. `usage` is the request's [usage object](#usage-object).

`history --runs [REF...] --json` returns one entry per named conversation, in argument order. Each entry lists the runs of that conversation in history order. The runs include those inherited through a fork. They exclude subagent conversations:

```json
{"schema_version":1,"conversations":[{"id":"fork","name":"alt","runs":[{"conversation_id":"parent","run_id":"run","kind":"prompt","turn":1,"inherited":true,"model":"chatgpt/gpt-6.1-sol","effort":"low","status":"completed","cause":null,"steps":2,"tool_calls":1,"failed_tool_calls":0,"usage":{"input_tokens":21002,"output_tokens":75,"cache_read_tokens":20752,"cache_write_tokens":0,"cache_write_5m_tokens":null,"cache_write_1h_tokens":null,"uncached_input_tokens":250,"reasoning_tokens":68,"billed_tokens":325,"estimated_cost_usd":0,"api_equivalent_cost_usd":0.0031,"unreported_requests":{"cache_write_1h_tokens":1,"cache_write_5m_tokens":1}},"cache_read_share":0.988,"duration_ms":9420,"provider_request_ids":["req_123"],"checks":[{"command":"make test","attempts":1,"status":"passed","exit_code":0}],"answer_preview":"346"}]}]}
```

The fields of a run mean the following:

- `conversation_id` is the conversation that stores the run. For an `inherited` run, it is an ancestor.
- `kind` is `prompt` for a run that answered a message, and `compaction` for a run that only summarised the history: `uio compact`, or the summary before a switch to another model. A compaction run has no steps of its own, but it has usage. The text form adds `(compaction)` to its turn.
- `turn` numbers the runs of the named conversation from 1. So the same turn of two forks has the same number.
- `status` and `cause` are the run's final status and cause, as in the prompt result. Both are `null` while the run has not finished. `cause` is also `null` for a completed run.
- `steps` counts its completed model requests. It is the `↹` value of the completion line.
- `failed_tool_calls` counts calls whose command exited nonzero or did not complete.
- `usage` holds the run totals that the completion line showed. They cover every completed, failed and interrupted request of the run, without subagents. Its `api_equivalent_cost_usd` prices the subscription requests like the completion line's `~$` estimate.
- `duration_ms` is the time from admission to the end of the run. It is `null` while the run is active.
- `provider_request_ids` lists the request IDs the provider returned in its response headers (`x-request-id`, `request-id` or `x-oai-request-id`) across the run's attempts, in order, or `[]` when the provider sent none.
- `checks` (omitted when no checks ran) lists each recorded project check outcome: `command`, `attempts`, `status` (`passed`, `failed`, `skipped`, `not_yet_run` or `unavailable`) and nullable `exit_code`.
- `answer_preview` is the start of the run's last answer text on one line, at most 80 terminal columns. It ends in `…` when it is shortened.
- A conversation without runs has `"runs":[]`.

The plain-text form prints a table per conversation. All tables have the same column widths. The values are formatted like the completion line: compact token counts, the cache read with its share, the `~$` estimate for subscription runs and `unknown` for missing values.

`history --runs --run RUN_ID [REF] --json` inspects one run read-only without creating storage or starting recovery:

```json
{"schema_version":1,"run_id":"run","conversation_id":"conversation","conversation_name":"work","kind":"prompt","model":"openai/gpt-6-sol","status":"completed","cause":null,"owner_alive":false,"owner_state":"dead","has_ending":true,"has_answer":true,"recovery_pending":false,"file_coverage":"complete","started_at_ms":1796837093000,"finished_at_ms":1796837095000}
```

- `owner_alive` is `true`, `false` or `null` when process inspection could not verify the owner; `owner_state` is `"alive"`, `"dead"` or `"unknown"`.
- `has_ending` and `has_answer` report whether a stored finish marker and final assistant answer exist.
- `recovery_pending` is `true`, `false` or `null` when missing owner evidence prevents deciding.
- `file_coverage` is `"complete"`, `"partial"`, `"none"` or `"unknown"`.

## Usage

`usage --json` totals every settled request in the data directory. A request is settled when it completed, failed or was interrupted. The totals cover all conversations, including subagents, deleted conversations and purged ones:

```json
{"schema_version":1,"by":null,"since":null,"rows":[{"label":"Today","start":"2026-12-07","end":null,"requests":42,"usage":{"input_tokens":10,"output_tokens":2,"cache_read_tokens":null,"cache_write_tokens":null,"cache_write_5m_tokens":null,"cache_write_1h_tokens":null,"uncached_input_tokens":null,"reasoning_tokens":null,"billed_tokens":12,"estimated_cost_usd":null,"api_equivalent_cost_usd":0,"unreported_requests":{"cache_read_tokens":42,"cache_write_1h_tokens":42,"cache_write_5m_tokens":42,"cache_write_tokens":42,"estimated_cost_usd":42,"reasoning_tokens":42,"uncached_input_tokens":42}}},{"label":"All stored","start":null,"end":null,"requests":802,"usage":{"input_tokens":10,"output_tokens":2,"cache_read_tokens":null,"cache_write_tokens":null,"cache_write_5m_tokens":null,"cache_write_1h_tokens":null,"uncached_input_tokens":null,"reasoning_tokens":null,"billed_tokens":12,"estimated_cost_usd":null,"api_equivalent_cost_usd":0,"unreported_requests":{"cache_read_tokens":802,"cache_write_1h_tokens":802,"cache_write_5m_tokens":802,"cache_write_tokens":802,"estimated_cost_usd":802,"reasoning_tokens":802,"uncached_input_tokens":802}}}],"total":null}
```

The rows depend on the options:

- Without `--by`, `rows` holds today, this week (from Monday), this month and everything stored, in local time. `start` is the first date a row covers, and `end` is the last. `start` is `null` for `All stored`. `end` is `null` for every row without `--by`.
- With `--since`, `rows` holds one row, `Since DATE`.
- With `--by day`, `week` or `month`, `by` names the grouping and `total` sums every row. Each row has `label` (`2026-12-07`, the ISO week `2026-W50` or `2026-12`), `start` and `end`. Rows are sorted newest first, and only periods with requests appear.
- With `--by model` or `--by project`, rows are labelled with the `provider/model` or the working directory. The row with the most requests comes first. Requests of purged conversations keep their directory. Requests without a directory share the row `(no project)`.

`by` and `since` repeat the options. They are `null` when the option was not given. `total` is `null` without `--by`. Each row and `total` hold `requests` and a [usage object](#usage-object).

`usage cache --json` totals the completed requests of the same journal. It groups them by `cache_miss_reason` and `rebuild_cause`:

```json
{"schema_version":1,"reasons":[{"cache_miss_reason":null,"rebuild_cause":null,"requests":3,"usage":{"input_tokens":10,"output_tokens":2,"cache_read_tokens":null,"cache_write_tokens":null,"cache_write_5m_tokens":null,"cache_write_1h_tokens":null,"uncached_input_tokens":null,"reasoning_tokens":null,"billed_tokens":12,"estimated_cost_usd":null,"api_equivalent_cost_usd":0,"unreported_requests":{"cache_read_tokens":3,"cache_write_1h_tokens":3,"cache_write_5m_tokens":3,"cache_write_tokens":3,"estimated_cost_usd":3,"reasoning_tokens":3,"uncached_input_tokens":3}}},{"cache_miss_reason":"first","rebuild_cause":null,"requests":1,"usage":{"input_tokens":10,"output_tokens":2,"cache_read_tokens":null,"cache_write_tokens":null,"cache_write_5m_tokens":null,"cache_write_1h_tokens":null,"uncached_input_tokens":null,"reasoning_tokens":null,"billed_tokens":12,"estimated_cost_usd":null,"api_equivalent_cost_usd":0,"unreported_requests":{"cache_read_tokens":1,"cache_write_1h_tokens":1,"cache_write_5m_tokens":1,"cache_write_tokens":1,"estimated_cost_usd":1,"reasoning_tokens":1,"uncached_input_tokens":1}}}],"total":{"requests":4,"usage":{"input_tokens":10,"output_tokens":2,"cache_read_tokens":null,"cache_write_tokens":null,"cache_write_5m_tokens":null,"cache_write_1h_tokens":null,"uncached_input_tokens":null,"reasoning_tokens":null,"billed_tokens":12,"estimated_cost_usd":null,"api_equivalent_cost_usd":0,"unreported_requests":{"cache_read_tokens":4,"cache_write_1h_tokens":4,"cache_write_5m_tokens":4,"cache_write_tokens":4,"estimated_cost_usd":4,"reasoning_tokens":4,"uncached_input_tokens":4}}}}
```

Groups are ordered as follows: hits first, then `first`, `rebuilt` (by cause), `below_minimum`, `expired`, `schema`, `unexplained` and `unknown`. Each group and `total` hold `requests` and a [usage object](#usage-object). Without requests, `reasons` is `[]` and `total.requests` is 0. The plain-text form labels the hit group `none (hit)`. It labels a rebuilt group with its cause, such as `rebuilt (model)`.

## Models

`models [PROVIDER] --json` returns the models sorted by full model ID:

```json
{"schema_version":1,"models":[{"model":"anthropic/claude-sonnet-5-5","default":false,"preview":false,"capability_record":true,"efforts":["low","medium","high","xhigh","max"],"context_window":1000000,"evidence":{"source":"builtin","stale":false,"observed_at":null,"profile":"builtin/anthropic","base_url":"https://api.anthropic.com/v1","protocol":"anthropic","field_sources":{},"overridden_leaves":[]}}]}
```

The fields mean the following:

- `efforts` and `context_window` are `null` for unrecorded models. A `null` value does not prove that the model lacks effort support.
- `preview` is `true` for the models of the built-in `gemini` and `chatgpt` providers. Their behaviour may still change between releases, so it is not part of the stability promise yet.
- `capability_record` shows that the model has usable recorded limits.
- `evidence` shows the source, the observation and its freshness, the profile with its endpoint, the per-field sources and the overridden leaves.
- A custom endpoint's record can be built from its listed `max_model_len`. Then `evidence.source` is `provider`, and `field_sources` is `provider` for both limits. A configured field shows `user_config` or `project_config` there.

A failed refresh keeps the saved lists and recorded models, and it prints a warning. Cached listings do not establish current account entitlement. No models is `"models":[]`.

`models refresh [PROVIDER] --json` emits the object below for every provider, or only for `PROVIDER`:

```json
{"schema_version":1,"status":"installed","providers":[{"provider":"openai","status":"installed","reason":null,"message":null}]}
```

- The overall `status` is `installed`, `partial` or `failed`.
- A provider's `status` is `installed`, `embedded` (its `model_listing` is `disabled`) or `failed`.
- A failed provider has a `reason` code and the error text in `message`. The codes are `credentials_missing`, `request_failed`, `metadata_conflict` and `write_failed`. Both fields are `null` for other providers.
- Provider failures exit 1.

## Settings and doctor

`settings --json` and `settings describe --json` are described in [Settings JSON](settings-json.md), and `doctor --json` in [Doctor JSON](doctor-json.md).

## Conversation commands

`clear`, `continue REF`, `name`, `fork` and `restore` with `--json` emit the object below for the conversation they changed or attached. `name` is `null` for an unnamed conversation.

```json
{"schema_version":1,"conversation":{"id":"...","name":null}}
```

`delete --json` emits the same object with `"purged":false,"wal_pending":false`. With `--purge`, the fields change:

- `purged` is `true`.
- `subagents` is added when nested subagent conversations were removed with the conversation.
- `wal_pending` is `true` when another process was reading. Then the write-ahead log (the database's log of recent writes) still holds the removed content until a later prompt or `uio cleanup` ends while no other process is reading.
- `snapshot_cache` is `{"kept":bool,"dropped":bool,"taken_at_ms":int|null}`: whether the project's latest snapshot cache reference stayed or was dropped (when the last conversation of the project was purged), and when it was taken.
- `usage_requests` counts orphaned accounting rows for this project that remain in storage.
- `next_command` is added when something remains for this project and gives the shortest command to remove the rest without touching other projects.
- `upgrade_copy` is added when the copy of the database from the last upgrade exists, because that copy still holds the purged conversation. Its fields are those of `upgrade_copy` in `cleanup --json`.
- `recorded_folder` is added when the folder of the conversation stays in the list of folders that commands could change.

`cleanup --forget-folder DIR --json` emits only `forgotten_folder`, the resolved path.

`cleanup --json` emits an object like this:

```json
{"schema_version":1,"conversations":["..."],"attachments":0,"deferred":0,"kept":{"attached":1},"bytes_before":0,"bytes_after":0,"wal_pending":false,"sandbox_folders":[],"snapshot_bytes":0,"upgrade_copy":null,"saved_prompts":[],"usage_requests":null,"schedule":null}
```

The fields mean the following:

- `conversations` lists the IDs of every purged conversation, subagents included. With `--dry-run`, it lists every conversation that would be purged. It is `[]` when there are none.
- `attachments` counts the shell attachment rows removed with the conversations or on their own.
- `deferred` counts large groups that an automatic pass left for an explicit one. So it is 0 for `uio cleanup`.
- `kept` counts the conversations that are old enough to go but that a protection kept, by reason. A reason with no conversations is left out, so `kept` is `{}` when nothing was kept. The reasons are:
  - `running`: a lease or an unfinished run.
  - `attached`: the conversation of a live shell, or of a shell whose owner cannot be verified.
  - `subagent`: tied to a subagent run whose budget link must stay.
  - `fork`: a surviving fork or summary reads its history.
- The `kept` counts come from the snapshot the pass planned from. So a conversation that became protected only after planning is not counted.
- `bytes_before` and `bytes_after` are the database size in bytes before and after the pass. They include free pages and exclude the write-ahead log. A dry run reports the current size in both.
- `wal_pending` is `true` when another process was reading as the pass ended. Then the database file has not shrunk to `bytes_after` yet, and the write-ahead log still holds removed content, until a later prompt or `uio cleanup` ends while no other process is reading.
- `sandbox_folders` lists the folders of commands removed. With `--dry-run`, it lists those that would be removed. It is `[]` when there are none. These kinds qualify:
  - The folder of a project that no stored conversation works in any more, with its private home.
  - The temporary folder, the [output folder](bash-tool.md#whole-output) and the [session folder](bash-tool.md#bash_session) of a run that is not active, when the folder is older than 30 minutes. A run that crashed left it behind.
  - The private cache of Go, npm or Cargo in a project that had no turn for five days, or for the age of `--older-than` when that is shorter, and that has no unfinished run. A later command fills it again. Packages that only a command downloaded are downloaded again.
  - A link in `~/Library/Caches/uio` whose folder is gone.
- `snapshot_bytes` is the size of the file snapshots that `uio undo` restores from, across all projects, after the pass dropped those of purged conversations.
- `upgrade_copy` is the copy of the database that the last upgrade kept. It is `null` when there is none. It has these fields:
  - `path` and its size in `bytes`.
  - `remove_at_ms`: when cleanup removes it (7 days after the upgrade).
  - `removed`: `true` when this pass removed it, or, with `--dry-run`, would remove it.
- `saved_prompts` lists the prompt files of `uio --edit` that were never sent and that cleanup removed. With `--dry-run`, it lists those it would remove. A file qualifies when it is older than `retention.inactive_days` (or `--older-than`). It is `[]` when there are none.
- `usage_requests` is the number of request records of purged conversations that cleanup removed (or would remove with `--dry-run`).
- `schedule` is `null` without `--dry-run`. With `--dry-run`, it lists each surviving non-subagent conversation in eligibility order with `conversation_id`, `eligible_at_ms` (when the age rules first allow automatic cleanup to remove it, which does not mean it is removed immediately) and `kept_by` (`running`, `attached`, `subagent`, `fork` or `null`).

`diff --json` emits an object like this:

```json
{"schema_version":1,"run_id":"...","state":"applied","undone":false,"files":[{"path":"a.go","status":"modified","state":"applied"}],"uncovered":[],"uncertainty":[],"patch":"diff --git a/a.go b/a.go\n..."}
```

The fields mean the following:

- `state` describes the whole run: `applied`, `partial` or `undone`.
- `undone` is true only for a fully undone run.
- Each entry of `files` has a `state` (`applied` or `undone`) and a `status` (`added`, `modified` or `deleted`). A file can also have `"recovered":true` when the final snapshot was taken during recovery.
- The default lists only applied paths. `--run` includes all original paths and the full patch.
- `uncovered` lists files over 10 MiB and repositories inside the project that the snapshots left out. The name of a repository ends with `/`. The patch cannot show their changes.
- An entry of `files` whose permission bits changed has `permissions`: `{"before","after","in_patch"}`, with the bits in octal, such as `"0600"`. A Git patch only records whether a file is executable. So `in_patch` is true only when the patch holds the whole change, as for `0644` to `0755`.
- `uncertainty` lists why the snapshots may hold work that the run did not do: `overlapping_run` (another conversation ran in the project at the same time), `overlap_expired` (the same, but that conversation's record has been deleted) and `recovered_snapshot` (recovery took the final snapshot). Undo then needs `--run` and `--force`.
- `patch` is the text that `uio diff` prints. It is `""` when the run changed no files. `--name-only` prints the paths of `files`, one per line.
- Paths after `--` limit `files` and `patch` to the selected names.

`diff --all --json` and `diff --since RUN_ID --json` emit an object like this:

```json
{"schema_version":1,"runs":[{"run_id":"...","state":"applied"}],"files":[{"path":"a.go","status":"modified"}],"totals":{"files":1,"added_lines":3,"removed_lines":1},"uncovered":[],"omitted":[],"conflicts":[],"warnings":[],"uncertainty":[],"patch":"diff --git a/a.go b/a.go\n..."}
```

The fields mean the following:

- `runs` lists the selected runs, oldest first, with the `state` of each: `applied`, `partial` or `undone`.
- `files` lists the net changes with the `status` `added`, `modified` or `deleted`. A change of permission bits counts as a change, and the entry has `permissions` as for a single run.
- `totals` counts those files and their added and removed lines. Binary files count no lines.
- `uncovered` lists files over 10 MiB and repositories inside the project that the snapshots of any selected run left out.
- `omitted` lists `{"path","run_id","reason"}` for selected changes that the patch leaves out. The `reason` is `undone` for an undone path of that run, or `no_net_change` when the runs together left the path as it was.
- `conflicts` lists `{"path","run_id","previous_run_id"}` for each path that changed between `previous_run_id` and `run_id` outside the runs. With any conflict, `files` is `[]` and `patch` is `""`. The command prints the object and then exits 11.
- `warnings` holds the notes that text output writes to stderr.
- `uncertainty` lists `{"run_id","reasons"}` for each selected run whose snapshots may hold other work, with the reasons of a single run.
- `patch` is `""` when the runs change nothing in total.

For primary agents, restore reports are previews only. `dry_run` is true. The same conflict checks apply. But `overlapping` and `commits` are empty arrays, and `reset_command`, `left_branch` and `fork_event_id` are null.

`undo --json` and `redo --json` emit an object like this:

```json
{"schema_version":1,"action":"undo","state":"undone","run_id":"...","dry_run":false,"files":[{"path":"a.go","action":"restored"}],"kept_count":0,"path_count":1,"remove_count":0,"uncovered":[],"coverage_exclusions":[],"recovered_final_snapshot":false,"overlapping":[],"uncertainty":[],"can_apply_without_force":true,"commits":[],"reset_command":"git reset --soft abc1234","left_branch":null,"fork_event_id":"3k7q0d9w2hx5bmr8tq4yc1nzfa"}
```

The fields mean the following:

- `action` is `undo` or `redo`.
- `state` is the run state after the command: `applied`, `partial` or `undone`. A preview or a conflict reports the unchanged state.
- `files` includes only the selected paths. Each entry has an `action`: `restored`, `removed`, `recreated` or `kept`. A kept file has a `reason` string. A conflict keeps every file.
- `kept_count` counts the kept files. Above zero, the command prints the object and then exits 11. A preview exits 0.
- `path_count` is the number of selected paths.
- `remove_count` is the number of new files that this restore will remove.
- `uncovered` lists files over 10 MiB and repositories inside the project that the snapshots left out. The name of a repository ends with `/`.
- `coverage_exclusions` lists every path or folder excluded from the run's snapshots (ignored files, skipped dependency folders, hidden files, unreadable paths and oversized files).
- `recovered_final_snapshot` is `true` when crash recovery supplied the run's final snapshot.
- `overlapping` lists `{"conversation_id","run_id","files"}` for runs of other conversations in the same project whose snapshots overlapped in time. `files` holds the files that both runs changed. A run whose record has been deleted is not listed. `uncertainty` still names it.
- `uncertainty` holds the reasons of `diff --json`. Agents see it too.
- `can_apply_without_force` says whether the same command without `--dry-run` would change files without `--force`. It is false when a file changed after the run or `uncertainty` is not empty.
- `commits` lists the commits the run made as `"abc1234 subject"`, newest first.
- `reset_command` is the command that moves the branch back. It is `null` when the run did not move `HEAD`, when the run switched branches, and when another branch is checked out now.
- `left_branch` is the branch that the run switched away from, or the commit when no branch was checked out. It is `null` when the run stayed on its branch.
- `fork_event_id` is `null` for the conversation's first run.

`commits`, `reset_command`, `left_branch` and `fork_event_id` are for undo only. For redo, `commits` is `[]` and the other three are `null`.

`compact --json` emits the [prompt object](#prompt) of its run. `response` is empty, `steps` is 0, and `compactions` has one entry whose cause is `manual`.

## Primary agent inspection

These forms use `schema_version: 1`. Human reports keep their normal shapes. A scoped conversation or file report can exceed the tool output budget. In that case the command fails before it writes a partial JSON document. Request a smaller page or narrow the query.

- Agent `list` contains only the verified family. A fork does not expose its source as `parent_id`. Agent `list --active` contains the active children of the current run. `--name` and `--project` only narrow this set.
- Agent `search` returns `matches` and `next_cursor` (a full event ID, or `null`). Each match has `conversation_id`, `run_id`, `event_id`, `role` and `excerpt`. The `excerpt` has `before`, `match` and `after`. There is no global count and no fork list.
- History pages for agents and people return `events`, `has_more` and `last_event_id` (`null` when the page is empty). Each row has `conversation_id`, `run_id`, `event_id` and `kind`, and optional `text` and `status`. Use `last_event_id` as the next `--after` cursor. Inherited matches identify the visible fork.
- `uio agent checks --dry-run --json` returns `run_id`, `checks` (the command names) and `status`. That status is `disabled`, `would_run`, `no_visible_changes` or `unavailable`.
- `uio agent usage --json` returns `run_id`, `sampled_at_ms`, `step_limit`, `steps_used`, `steps_remaining`, `deadline_ms`, `remaining_ms`, `token_limit`, `billed_tokens`, `remaining_tokens` and `pending_requests`. A null limit means unlimited, and what remains of it is then null too. Unknown or pending billing makes the two token counters null. Zero remaining means the budget is exhausted. The counters for child runs are `child_limit`, `active_children`, `available_slots`, `child_token_limit`, `child_spent_or_reserved` and `child_remaining_tokens`. A subagent's result leaves them out.
- `uio agent compact --json` returns `run_id`, `status` (always `requested`) and `summary_bytes`. The run applies the summary later, so the result does not say whether it was applied.
- `status --json` includes the [context report](#context) under `conversation.context` for the run's own conversation. Names that the run's hidden-file rules cover are left out of every list.
- `uio agent diff --json` returns `run_id`, `files` (path and status), `patch` and `warning`. It has no completed restore state. Paths after `--` limit `files` and `patch`.

## Other commands

- `trust list --json` emits `{"schema_version":1,"directories":["/project"]}`. `trust remove DIR --json` emits `{"schema_version":1,"directory":"/project","trusted":false}`.
- `login --json` and `logout --json` emit `{"schema_version":1,"provider":"chatgpt","signed_in":true,"account":"user@example.com"}`. `account` is `null` after logout or when the sign-in names none.
- `--version --json` emits `{"schema_version":1,"version":"1.0.0","revision":"abc1234","target":"darwin/arm64","go":"1.27.4","sqlite":"3.53.4","database_schema":33,"renderer":2,"tool_schema":3}`.

## Exit codes

Read the exit code next to the JSON: a run that stopped at a limit still prints its result. The codes are listed in [command contracts](commands.md#exit-codes). SIGTERM and SIGHUP finalise like Ctrl+C.

[Reference index](README.md)
