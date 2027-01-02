# Providers and accounting

Adapters validate that a response is complete before any tool can run. A run resolves its request limits and prices once, when it starts. Usage values can be null (unknown), so uncertainty survives retries and recovery.

## Wire protocols

uio implements four wire protocols. Each endpoint combines a protocol, a base URL, a credential source and a model capability record. Streaming, tool round trips, signed reasoning replay and projection resets have recorded fixtures and permanent tests.

| Protocol | Used for | Reasoning state carried between turns |
|---|---|---|
| `anthropic` | Claude through the Anthropic Messages API | `thinking` blocks with signatures, replayed unchanged |
| `openai-responses` | OpenAI models, including the Codex models, through the Responses API | reasoning items with `encrypted_content`, replayed unchanged |
| `openai-chat` | Any Chat Completions compatible endpoint: OpenRouter, Ollama, vLLM, LM Studio, llama.cpp, and other hosted gateways | extra message fields listed in the endpoint profile (for OpenRouter, `reasoning_details`), replayed unchanged |
| `gemini` | Google Gemini through the native `streamGenerateContent` REST API | `thought` parts and `thoughtSignature` fields on text and `functionCall` parts, replayed unchanged |

All four protocols use the same internal interface. The caller sends a context and tool definitions. It receives streamed text deltas, completed turns, usage and errors. A completed turn is the raw provider JSON plus a neutral summary of text and tool calls. The interface does not try to model every feature of every API.

### Adapter structure

Each adapter in `internal/provider` is mostly its stream parser. The per-protocol state machines stay separate, because the event streams really differ.

The Messages and Chat parsers keep their state in a struct (`messageStream` in `anthropic/stream.go`, `chatStream` in `openaichat/stream.go`). The struct has one method per event or part of an event, and one method that builds the turn. The parsers decode usage into typed structs with pointer fields, so a missing counter stays unknown.

Streamed text, thinking, signatures, string replay fields and merged OpenRouter reasoning details are collected in `strings.Builder` values. They are encoded once, when their block stops or the stream ends. Encoding the whole text again for every delta would make a 30,000-token answer allocate gigabytes ([measurement](performance/findings.md#streamed-text-built-once)). The replay bytes are identical to those of whole-text encoding, which the captured fixtures check at every chunk size.

The rest is shared through `internal/provider/transport`:

- `Options.Run` is the request skeleton. It checks the credential, renders the request (measured as `request_rendering`), sends it, closes the body and parses the stream.
- `Options.Turn` ends every stream the same way. It decodes the replay with the projection of the protocol, records the response and builds the `core.Turn`. Before this, it can check the decoded text and calls against the finish reason. `transport.FullOutput` chooses the error for a response whose finish reason says that its output is full: `transport.OutputLimit` for the output ceiling, or `transport.LoopLimit` for [a token loop](#token-loops-reported-by-oiu). Both carry the reported usage.
- `baseurl.Parse` (`internal/baseurl`) reads every `base_url` before a request or a model listing is sent. [Base URLs](#base-urls) below describes the accepted forms.
- A `Dialect` carries what differs at the HTTP level:
  - the path
  - how the credential is placed (a bearer token by default, `x-api-key` with `anthropic-version` for Messages)
  - the usage field names that an error envelope reports
  - the credential remedy

  Responses requires a key even without a named environment variable. It names the sign-in remedy that fits `openai` or `chatgpt`. The transport itself contains no protocol names.
- `Split` sorts projection segments into system, tools and conversation items by the `core.Segment*` roles. It keeps the items as the stored text between the brackets of each segment. `Encode` writes them into the request body as text instead of decoding and encoding them again. This gives the same bytes and saves about 9 ms per request with 4 MB of history ([findings](performance/findings.md#long-conversations)).
- Other helpers in the transport:
  - `Items.ReplaceFirst` decodes only the first segment, for the Messages cache marker on the first message.
  - `CacheControl` builds the request-level cache marker for Messages and OpenRouter.
  - `Usage` validates the cached and cache-write counters for the protocols whose input total includes them (Chat Completions and Responses). It derives the uncached remainder.
  - `Record` encodes the retained events, the finish reason and the replay of the message protocols.
  - Every adapter uses the wire mapping of the capability for effort.
- Every completed turn stores the bare model ID in `Turn.Model` and the provider name in `Turn.Provider`. All adapters export `Stream`, which the scripted fake provider reuses for Chat Completions.

#### Base URLs

`baseurl.Parse` accepts two kinds of URL:

- An `http` or `https` URL is the base that the path of the protocol is appended to.
- A `unix` URL names a socket. The request URL becomes `http://localhost` followed by the API root (`/v1`, or the `path` query). So servers get `localhost` as the `Host` header.

For a `unix` URL, `Address.Client` gives the client an `http.Transport`. Its `DialContext` always dials the socket. It never uses a proxy from the environment. The client keeps the rule that redirects are never followed.

`Address.Explain` turns a failed dial into one message. The message names the socket path and asks whether the server runs. It is a `provider.unavailable` failure. `sanitizedCause` keeps the path, because the path is not secret.

The endpoint is part of the replay contract as its `base_url` text. So moving a provider between a port and a socket starts a new projection epoch.

`config` refuses every `providers.*` key in a project file (`projectRestrictions`). A repository must not choose where conversation content goes. It must also not choose which environment variable is sent as the API key.

#### Token loops reported by `oiu`

oiu stops a response that repeats itself. It reports the finish reason of a full output, because the protocols have no reason for this, and adds the field `oiu_stop_detail` with the value `"loop"`:

| Protocol | Field | Finish reason next to it |
| --- | --- | --- |
| Chat Completions | `choices[0].oiu_stop_detail` | `finish_reason` `length` |
| Responses | `response.incomplete_details.oiu_stop_detail` | `reason` `max_output_tokens` |
| Anthropic Messages | `delta.oiu_stop_detail` in `message_delta` | `stop_reason` `max_tokens` |

The adapters read the field only next to that finish reason. A missing value, or one this build does not know, counts as a normal output limit. So every combination of older and newer versions of uio and oiu works. The adapters do not check which server sent the field. The run then [asks again](requests-and-replay.md#repeating-responses).

#### Automatic `oiu` discovery

`internal/config/oiu.go` reads `~/Library/Application Support/oiu/endpoint.json` (version `1`) during settings layering (`layered`). When the file is missing, `oiu` is omitted from `Settings.Providers` so it counts as having no credentials and causes no error. When the file exists with an unknown `version`, loading fails with an error naming that version unless user settings explicitly set `providers.oiu.base_url`. Valid files prefer `socket` (`unix://...`, no API key, Chat Completions with `chat.cache_key = "standard"`), falling back to `https` and then `http` with an internal `Endpoint.KeyFile` read on demand by `ResolveAPIKey`. Because `oiu` has no fixed model identity, `ChooseDefaultModel` places `oiu` after the cloud credentials and returns `"oiu/"`; `resolveOIUDefaultModel` in `internal/usecase/prepare.go` then reuses a fresh cached listing or fetches `/v1/models` from `oiu` and caches it so `max_model_len` applies on the first prompt.

#### Errors

An error event inside a successful stream keeps the message of the provider. An example is `anthropic stream failed: Overloaded`. The message is flattened to one line of at most 300 bytes, with the credential and endpoint redacted.

A non-200 HTTP body exposes the status and the `error.type` and `error.code` of the body. The adapter keeps each of these only when it is a short identifier: letters, digits, `_`, `-` and `.`, at most 64 bytes. An example is `provider HTTP 400 (invalid_request_error)` (`problem.label` in `internal/provider/transport/http.go`). For 400, 404 and 422, `error.message` follows after a colon. It passes through `textutil.Redact`, the provider key is replaced whatever its length, whitespace becomes single spaces and the text is cut to 240 bytes (`shownMessage`). A body without an `error` object, as vLLM sends, is read from its top level. A 401 names `providers.NAME.api_key_env` and the variable it reads.

Context overflow is recognised from the code `context_length_exceeded`, the llama.cpp type `exceed_context_size_error` and the phrases that OpenAI, Anthropic, vLLM, OpenRouter, llama.cpp, Gemini and Ollama use (`overflowPhrases`). The fixtures in `testdata/provider-errors/overflow` record each server's body. Each field is decoded on its own. So a numeric `code`, as vLLM sends, does not hide the `type`. The run stores the same text as the `message` of its `run_finished` event.

Each failure is a `core.ProviderError`. It holds the HTTP status (0 when no response arrived), the error type or code of the provider, and a cause (`core.ProviderFailure`):

| Cause | Used for |
|---|---|
| `provider.auth` | 401, 403 and missing credentials |
| `provider.quota` | 402 and `insufficient_quota` |
| `provider.rate_limit` | 429 |
| `provider.unavailable` | 5xx, transport failures and stream failures |
| `provider.rejected` | everything else |

Inside a stream, three types mark a failure as `provider.unavailable`:

- `idleBody` types a read that failed because the connection broke.
- `transport.Incomplete` types a stream that ended before its finish event.
- `StreamFailure` types an error event.

`streamError` in `transport.Options.Run` gives any other stream error a cause. Such an error means that the provider sent something the protocol does not allow. Before any output it becomes `provider.unavailable`, because a server that failed while it began the answer can recover. After output it becomes `provider.rejected`. A prompt or an answer that Gemini blocks because of its content is `provider.rejected` too (`StreamRejection`), with the reason in the message. ChatGPT plan errors map through `openaiauth.PlanFailure`. `Retryable` and `ExitCode` follow from the cause.

#### Projection

Protocol rendering and decoding live in `internal/projection`. There is one file per protocol (`responses.go`, `chat.go`, `anthropic.go`) behind `projection.For(protocol)`. The returned renderer does these jobs:

- It renders events, the history for epochs without declared tools, tool declarations and standalone requests.
- It decodes and validates replay.

The Responses decoder is the one place that removes the `functions.` namespace prefix that subscription endpoints may return.

### Scripted fake provider

The network-free `fake/echo` model ships in release binaries, because these programs run the installed executable without credentials:

- the release smoke test
- the upgrade fixture generator
- `tools/bench`
- the generated Homebrew formula test

The model catalogue in `internal/models` lists `fake/echo` with provider `fake`, protocol `openai-chat` and a capability record without a window or an output limit. So only configured limits bound it.

`internal/provider/fake` renders each request with the Chat Completions adapter and records one physical attempt. It parses a scripted event stream with the parser of the adapter. Because of this, its turns, replay bytes and projection segments have exactly the Chat Completions shape. Storage, the agent loop and summary acceptance contain no fake-specific branches. Only the provider and tool selection in `internal/usecase` know the provider name.

The scripted replies behave like this:

| Prompt | Reply |
|---|---|
| any prompt | echoes the prompt |
| `what did I say?` | lists earlier requests |
| `fake:tools` | returns two tool calls |
| a compaction request | writes a valid scripted summary that keeps `rule: ` requests and the constraints of an earlier summary |
| `fake:fail` | fails |
| `fake:escapes` | emits terminal escapes |

The fake reports usage as zero tokens.

### Stateless requests

`uio` always sends the full projection. It never relies on provider-side conversation state. For `openai-responses`, this means three things:

- It sends `store: false`.
- It asks for `reasoning.encrypted_content` in the response.
- It replays the reasoning items itself, instead of chaining with `previous_response_id`.

The local event log stays the only source of truth. It works the same way for every provider. It also survives a provider that forgets a conversation.

## Delegation selection and budget

Each primary run captures a durable delegation policy after it resolves its own sticky model and effort. The policy records the starting model and effort for new children. These come from `subagents.model` and `subagents.effort`, or from the root flags `--subagent-model` and `--subagent-effort`. Each key follows the usual [precedence](../configuration.md#locations-and-precedence). The [settings reference](../reference/settings.md#additional-setting-leaves) describes unset and empty values. The starting choice is not a restriction. The agent may choose another model or effort for each child.

```bash
uio settings set subagents.model chatgpt/gpt-6-sol
uio --subagent-effort low "split this investigation over subagents"
# Inside the primary's Bash tool, a child may choose its own pair.
uio --name lexer --model chatgpt/gpt-6-sol --effort high "inspect the lexer"
uio --name lexer "follow up using the admitted choice"
```

### Resolving a child's choice

A child resolves each field from these sources, in this order:

1. An explicit child flag.
2. The saved choice of the child conversation.
3. The starting choice of the root.

Ordinary child model config and model environment variables do not compete with these choices.

A new child loads the project settings file of its root conversation. It does not use a file found from its own folder (`config.LoadDirectoryWithProject`). The child runs outside the shell sandbox, and a sandboxed command can write a settings file into any folder it may change. The root file still selects model records and other settings under the restrictions of the root. Root delegation flags (`--subagent-model`, `--subagent-effort`) on child prompts are usage errors.

Named and ID-selected follow-ups keep their last admitted pair. This holds across changed starting choices of the root and across later root runs. Explicit child flags can change the pair. An incompatible pair of effective model and effort fails before admission. It does not silently reset the effort. An empty `--effort` selects the provider default. An empty `--model` is invalid. A rejected admission changes no saved choice, message or run.

### Policy, pool and inspection

The verified live root owns the policy, the deadline, the tools, the limits and the shared token pool. The policy is stored on the root run. It is not rebuilt from the child environment or from current files. Admission checks the child scope inside the transaction.

Each child gets a fixed share of one shared billed-token pool when it is admitted ([subagents](tools-and-supervision.md#subagents)). Mixed-model children check each request against that cap. They use their own capability and output ceiling, and they report costs with their selected models. The token pool is an operational token cap, not a dollar ceiling. Follow-ups under a new primary run charge the pool of that new root.

`settings` exposes the resolved starting choice and where it came from. Local settings snapshots keep the historical policy and the child root IDs. A finished policy cannot authorise a child run. The system prompt does not name the starting choice, and `uio help prompt` explains the per-child flags. Children omit the delegation guidance. Frozen prompts and replayed messages stay unchanged.

## Replay and transport attempts

Each protocol has its own replay rules:

- **Anthropic:** The configured model capability record decides the reasoning mode, the effort parameters, the tool choice and the replay requirements. The default tool choice is `auto` when tools are enabled and supported. A provider refusal is reported as a normal outcome with a clear message. It is not retried as an error.
- **OpenAI Responses:** Function calls and their outputs are separate items linked by `call_id`. A reasoning item must be replayed together with the function call that followed it.
- **OpenAI-compatible:** Streamed tool calls arrive as fragments keyed by index. The adapter must assemble them before use. Endpoints differ in which fields they accept, so each endpoint profile lists the extra message fields to replay unchanged. Every other unknown field is stored with the raw response for diagnosis. It is not sent back, because strict endpoints reject fields they do not know.

**Replay rule for all protocols:** The raw provider response is stored for diagnosis. Separately, the adapter stores the replay representation of each turn once, when the turn completes. This is the assistant message or the output items, without the response envelope. That stored JSON is sent byte for byte on every later request in the epoch.

### Timeouts

Provider requests have no total timeout, because a long answer may stream for longer than any fixed limit. When `limits.timeout_seconds` is set, the run's deadline bounds the whole request. Silence is limited instead.

`transport.IdleTimeout` is 7 minutes. This is longer than the slowest first byte seen, 389 seconds from Gemini. It runs from the moment a request is sent. It starts again on every read of the body that returns bytes. When it runs out, the context of the attempt is cancelled. The attempt fails as `provider.unavailable` (`internal/provider/transport/idle.go`).

Keepalive comments and pings count as bytes, so a broken connection that still sends them never reaches that limit. `transport.StallTimeout` covers it: 30 minutes without output from the model. It also runs from the moment a request is sent. Only output starts it again: text, reasoning, or a part of a tool call, which each adapter reports through its `delta` function. When it runs out, the attempt also fails as `provider.unavailable`. The limit is this long because a model can think for a long time while the provider sends only keepalives.

For both limits, a stream that failed before any output is retried once. A stream that failed after output is not.

### Retries

A 429 or 5xx response is retried, up to `core.PhysicalAttempts` attempts in all.

- **A network failure before the response starts:** a closed keep-alive connection (`EOF`), a reset, a timeout or an HTTP/2 stream reset is retried with the same backoff. A refused connection, a failed name lookup and a refused certificate stay final, because they fail the same way again.
- **Every retry** calls `Options.Retrying`, which prints one line such as `uio: rate limited by the provider; retrying in 4s (attempt 2 of 3)`.
- **With a `Retry-After` header:** The header is in seconds or a date. A value of at most 30 seconds is waited out. A longer value ends the request at once as `provider.rate_limit`. Holding the run that long helps nobody, and a script can schedule its own retry.
- **Without the header:** `backoff` waits 4 seconds after the first failure and 12 seconds after the second. Each wait is up to a quarter shorter or longer, chosen at random. So a short overload, such as Anthropic's 529, does not end a long run. Runs that failed together do not retry together.

A stream can fail as `provider.unavailable` or `provider.rate_limit` before any output. An example is the `overloaded_error` event of Anthropic right after `message_start`. `Options.Run` sends such a request once more. The failed attempt is journaled as failed with unknown usage. The retry continues the attempt numbering, so all attempts of a request stay within `core.PhysicalAttempts`. Output means any call of the delta function. Every adapter makes this call for the first text, thinking or tool block.

A stream that the parser refuses before any output, such as a malformed event, also counts as `provider.unavailable` (`streamError`), so it gets the same retry and ends with exit 9. After output, the same failure counts as `provider.rejected`. A stream that fails after output is not retried, because the user already saw part of an answer. Its tool calls never run. An interruption while the body streams reads as `interrupted while the answer was streaming` (`internal/provider/sse`).

The Chat parser accepts a `role` of `null` or `""` on later chunks, and keeps the first non-empty chunk `id` when later chunks carry others. The Anthropic parser ignores a delta type it does not know in a text or thinking block, and refuses one in a tool block, whose input is what runs.

Requests to a Unix socket share one `http.Transport` per socket path (`socketTransport` in `internal/baseurl`), so a run reuses the connections that a server keeps open.

### Accounting of attempts

- Each admitted prompt attempt is persisted before it is sent.
- Completed turns and failed physical attempts are accounted separately, without double-counting the final usage.
- Summary generation uses a bounded durable attempt journal in draft storage.
- Missing counters and ambiguous failures stay unknown.
- Normal builds keep the standard transport.

## Authentication

### ChatGPT sign-in

Besides `OPENAI_API_KEY`, `uio login chatgpt` signs in with a ChatGPT subscription through OpenAI's Sign in with ChatGPT. So OpenAI models can be used through the `chatgpt` provider without API billing. The command runs an OAuth flow in the browser. It stores the resulting tokens in the macOS login Keychain, or in `credentials.json` in the data directory (mode `0600`) when the Keychain cannot hold them, and refreshes them when they expire. uio writes the Keychain item through `security -i`, so the tokens never appear in process arguments. That command cuts a line after 4,095 characters, and the tokens are sent as hex, so a sign-in above about 1,950 bytes goes to the file. A failed Keychain write also deletes the older item, because uio reads the Keychain first. When both hold a sign-in, `saved_at` decides, so one made while the Keychain was locked counts after the unlock. A refresh stores the new refresh token before it checks the rest of the answer, because the issuer has replaced the old one by then. An interruption does not stop that step, which has a limit of 10 seconds. `Logout` revokes the sign-ins of both copies, and fails when the Keychain cannot be used but still holds an item. A Keychain value that is not valid JSON counts as unavailable, so uio reads the file instead. `uio logout chatgpt` removes them. The `openai` provider always uses the API key. The two providers never fall back to each other.

The implementation follows the documented open-source Sign in with ChatGPT flow. The first sign-in registers uio as its own agent with `client_id=dynamic_agent_client` and `agent_name_hint=uio`. So OpenAI sees uio and not the Codex CLI. Later sign-ins and refreshes use the client ID that OpenAI issued.

OpenAI makes ChatGPT plan usage available to open-source projects and to personal projects that run locally. This covers uio, because it is an AGPL-licensed program that the user runs on their own machine. Paid or remotely hosted apps need OpenAI's approval first.

Sources, read on 8 December 2026: the [Sign in with ChatGPT quickstart](https://developers.openai.com/siwc/), the [open-source integration guide](https://developers.openai.com/cookbook/articles/sign-in-with-chatgpt), [registration and sign-in](https://developers.openai.com/siwc/token-sharing-open-source/sign-in), [errors and recovery](https://developers.openai.com/siwc/token-sharing-open-source/errors-and-recovery), [preview limitations](https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations) and the [UI guidelines](https://developers.openai.com/siwc/ui-ux-guidelines).

### Plan errors

The errors guide describes the plan usage error codes. `openaiauth.PlanFailure` maps them for the subscription dialect (`transport.Dialect.Reject`). It also maps them for an `error` or `response.failed` event inside the stream, where a real usage limit arrives ([provider fact review](provider-fact-review.md#chatgpt-plan-usage-limit)). The mapping works like this:

- These cases stop at once. They do not take the shared 429 and 5xx retries.
  - a usage limit (`subscription_sharing_usage_limit_exceeded`)
  - an ineligible account
  - a request that plan usage does not support
- An invalid sign-in asks for a new sign-in.
- The codes for a temporary outage keep the retries.

Each `openaiauth.PlanError` keeps the status, the code and the `x-request-id` header (or `x-oai-request-id`). When the error came from the stream, `transport.Options.Run` adds the header from the response headers. The remedy table in `internal/app/remedy.go` adds the usage page for a person and "do not retry" for an agent.

A token without `chatgpt.tokens.use.direct` is refused with `openaiauth.ErrPlanNotGranted`. The user gets such a token by declining plan usage on the consent page.

### Host registration and testing

The host ID (`ext_agent_host_id`) and the issued registrations live in `chatgpt-host.json` in the data directory. The file is written atomically with mode `0600`. So a new database or a logout keeps it. OpenAI asks each installation to keep one host ID and to reuse a registration when the same account signs in again. Rotation of tokens still takes the `oauth_rotation` claim in the `meta` table of the database. The claim only serialises processes. It holds nothing that must outlive the database.

A real account confirmed the registration name, its reuse and a declined consent in the browser ([provider fact review](provider-fact-review.md#chatgpt-sign-in-registration)). Sign-in, refresh and logout have offline protocol tests. Manual subscription inference has exercised answers and Bash tools, including completion envelopes whose `output` array is empty. Automated live verification of the browser flow is deferred. Account eligibility and service availability still apply.

The subscription profile uses namespace tools and leaves the control of output length to the service. So the local check of `--max-tokens` uses the full output ceiling of the model. Compaction does not: it keeps the same [reserve for the next step](compaction.md) free for every provider. Subscription usage does not borrow API-key prices for stored or reported cost. Only the completion footer shows a `~$` API-equivalent estimate, described in [terminal output](terminal-output.md#completion-footer).

### Credentials

Credentials come from environment variables named in the config, or from the ChatGPT sign-in above. They never come from the config file itself. They never enter events, logs or debug output.

Bash commands never get the variables that `api_key_env` names. So the model cannot print a key with `env`, and a command cannot send it elsewhere by accident. A subagent started from Bash still finds its credentials, because the supervisor of the command starts it from uio's own environment ([delegation](tools-and-supervision.md#shell-sandbox)). Without the sandbox, this is not a hard boundary. A command that runs as the same user can still read a key from a file such as `.env`, or from another process.

## Model metadata generations

Model commands fetch model lists and metadata directly from the configured providers. Ordinary prompt, status and settings preparation stays offline. It reads the last saved generations.

- Providers without a listing API use embedded records.
- `chatgpt` defaults to disabled listing.
- `providers.NAME.model_listing = "disabled"` also disables refresh and cache use for that provider.

### Data and precedence

Each source supplies different data:

- **OpenAI-compatible listings** provide IDs.
- **A custom endpoint's listing** (any protocol, profile `custom`) also supplies `max_model_len`, or else `context_length` or `context_window`. This is the window with which vLLM and oMLX were started. It becomes both `context_window` and `max_output_tokens` (`deployedFields` in `internal/models/listing/data.go`). The server refuses a request that does not fit that window, so the window bounds both values. uio does not read fields that state a trained window, such as llama.cpp's `meta.n_ctx_train`, because a run that is budgeted with them overflows a server that was started with less. The fixtures in `testdata/model-listings` record which servers report the field.
- **Anthropic metadata** supplies input and output limits, explicitly listed effort levels and adaptive-thinking support, where reported.
- **The shipped `gemini` profile** reads Google's native `GET /v1beta/models` beside the compatible base URL, instead of `/models`. Only the native list has limits (`geminiModels`).
  - The key goes in `x-goog-api-key`.
  - Pages follow `nextPageToken`.
  - Only models with `generateContent` are kept, under their bare ID.
  - `inputTokenLimit` and `outputTokenLimit` become `context_window` and `max_output_tokens`. For speech models that list more output than input, the window bounds the output.
- **The official OpenRouter profile** supplies context and output limits, USD token prices converted to prices per million tokens, and tool support from its list of supported parameters.

A generic reasoning parameter does not establish an effort vocabulary. Unsupported or absent prices stay unknown. They do not become zero.

Sources: [Anthropic model metadata](https://platform.claude.com/docs/en/api/http/models/retrieve), [Gemini models](https://aistudio.google.com/api-reference/models), [OpenRouter model metadata](https://openrouter.ai/docs/api/api-reference/models/list-all-models-and-their-properties), [OpenAI model objects](https://platform.openai.com/docs/api-reference/models/object).

Resolution merges by field. The sources, from the lowest to the highest priority, are:

1. Embedded records (`internal/models/records.toml`). Each group of records also carries a comment on where its values come from and when they were last checked.
2. Applicable provider metadata.
3. User settings.
4. Selected project settings.

A configured `context_window` can be below an output limit that no settings file sets. Then the output limit drops to the window (`Catalog.assert`). So lowering a listed window alone gives a valid record. The field source of the output limit then reads `fallback`.

Explicit zero prices and empty effort lists override earlier values. New models with partial metadata receive the limits assumed for their service for the missing fields (`assumedLimits` in `internal/models/assumed.go`). A model without any record gets the same limits, and `RunPlan.WindowAssumed` marks its window for the compaction notice. A listing that has only an ID does not become a capability record. Hosted assertions cannot follow a changed URL, protocol or profile into another service.

`models --json` distinguishes the presence of a capability record from a listing. Its evidence exposes these items:

- the source: `builtin`, `provider`, `provider_list`, `configured` or `fallback`
- the endpoint and profile binding
- the observation time and the stale status
- the record digest
- the overridden leaves
- the per-field sources for combined records

`preview` marks the models of the built-in `gemini` and `chatgpt` providers (`config.Preview`). Their behaviour is not yet part of the stability promise. Saved account lists do not prove current entitlement or availability.

### Refresh and storage

`uio models [PROVIDER]` refreshes the enabled selected providers before it lists. A failed refresh keeps the embedded and configured records and the prior valid saved lists. It shows a bounded warning (`warnUnlisted`): `baseurl.ErrOffline` shortens a socket without a listener to `PROVIDER is offline`, and `errNoCredentials` is silent unless the command names the provider. Listings stay usable offline. They exit successfully when the fallback succeeds.

`uio models refresh [PROVIDER] [--json]` loads global settings only. It refreshes all enabled providers, or only `PROVIDER`. It creates no conversation database. [JSON](../reference/json.md#models) describes its output.

- Any provider failure exits 1.
- Invalid grammar or settings exits 2.
- An explicit refresh in agent context is refused.
- Subscription credential rotation requires conversation storage, so this independent command cannot do it. The default subscription profile uses embedded lists instead.

Fetches have these limits:

| Item | Limit |
|---|---|
| Timeout | 15 seconds, cancellable |
| Redirects and cookies | no cookies; only a permanent redirect (301 or 308) on the same server |
| Anthropic pagination | 16 pages |
| Download size | 8 MiB in total |
| Model identities | 10000, each at most 512 bytes |

A fetch uses the configured authentication. Validation comes before publication. OpenRouter metadata parsing is limited to its official routed profile. A renamed custom Chat service is list-only.

Each global private cache is `provider-models-<source SHA-256>.json`. The identity includes the provider, the normalised URL, the protocol and the API, subscription, routed or custom profile. Credentials are excluded. A cache is fresh for 24 hours. Stale generations stay usable with their provenance.

**Lookup before a run.** `lookUpLimits` in `internal/usecase/prepare.go` fetches the list when `Catalog.LacksLimits` reports that uio would guess the limits of the chosen model. This holds for every endpoint except the services in `hostedLimits` and providers with `model_listing = 'disabled'`. A saved list that is still fresh, `--dry-run` and a missing key all prevent the request. The request may take 2 seconds, not counting `api_key_command`, whose key the run uses again. It never fails the run. When the server has no usable list, an empty file with the suffix `.refused` keeps prompts from asking again for 24 hours. A failure that can be temporary (`listing.TemporaryError`) leaves no file. Examples are a server that is off or too slow, a wrong key, and a status such as 429 or 503. `uio models` ignores that file.

Reads follow these rules:

- A read creates no files.
- A read never follows a final symlink and never blocks on a FIFO.
- A read rejects files that are oversized, not private or not regular.
- A corrupt cache falls back without repair. Remove the rejected cache before you refresh it.
- Files of any other name are not read, except that the time of a `.refused` file is checked. An example is the binary `.catalog` files of earlier alpha builds. The next refresh writes the JSON file.

Publication uses these safeguards:

- private folders and files
- a bounded lock of two seconds
- synced temporary files
- an atomic rename

An older concurrent observation cannot replace a newer generation. The next refresh replaces a damaged or unreadable cache, because the cache only holds data that the refresh downloads again. Cache files contain public model metadata and account-observed IDs. They never contain credentials or provider inference responses.

### Stored listings and lookup

A cache file is the JSON of one validated generation (`internal/models/listing/storage.go`). It has these fields:

| Field | Meaning |
|---|---|
| `schema_version` | The schema version of the file. |
| `source` | The source of the generation. |
| `observed_at` | The time of the observation. |
| `models` | A list of models. Each has an `id` and its normalised `fields`. |
| `validation_key` | The name of the validation that the refresh applied. |

Reading loads the whole file, at most 8 MiB. It decodes the file strictly. It rejects duplicate keys, unknown fields, trailing data and nesting deeper than 24 levels. It checks that the stored source is the one that was asked for. It validates the generation as a whole, with the same checks that a download passes. The records are then kept in a map by identity, so resolving a model is one map lookup. A file that fails any check leaves the cache of that provider out with the `unavailable` warning. Reading 10000 records costs about 50 ms. The findings on the [plain JSON model catalogue](performance/findings.md#plain-json-model-catalogue) explain why uio accepts that cost.

A refresh validates the whole generation with `models.ValidateProviderData` before publication. It overlays every record on the embedded records. It stores the name that `models.CatalogValidation()` returns. The name has two parts:

- a rules number (`catalogRules`), which is raised whenever the overlay or the record validation accepts or refuses records differently
- the SHA-256 of the embedded records and their evidence

When the name matches the running build, loading skips the overlay of the records that a command does not resolve. Two kinds of cache are overlaid and validated in full on every load, exactly as a whole-catalogue load works:

- a cache with another name
- a cache that supplies effort lists for an `openai-chat` provider whose local `effort_parameter` is `disabled` (the only record check that depends on local settings)

A failure leaves the cache of that provider out with the `incompatible` warning. A refresh replaces the cache.

Loading (`models.Load`, through `loadProviderData` and `Catalog.apply`) overlays the downloaded records of two kinds of model. These are the embedded models and the models that a settings file asserts, because local fields merge into them. It validates them with the local settings. An invalid record found there leaves the whole cache of that provider out with the `incompatible` warning.

Every other downloaded record is overlaid when a command first resolves its model (`Catalog.record`). It gets the same endpoint binding, validation and evidence. Results are kept per process. An invalid record found at this point is an error that names the provider. It does not silently fall back to conservative limits.

Commands that show the whole catalogue call `Catalog.LoadAllModels`. These are `models`, `settings --all` and `settings get models.…`. The function overlays and validates every admitted generation in full. It reports failures with the same warning.

### Runs and replay

One resolver, `Catalog.Plan` in `internal/models`, turns the selected model, the effort, the catalogue and the limits into a `RunPlan`. The plan holds the protocol, the capability, the output ceiling, the cache lifetime and the prices that apply under it. Runs, compaction, fork suggestions and `uio settings` all read that plan, so they cannot disagree.

The context window of the plan is the smallest of these values:

- the window of the capability
- `limits.max_context_tokens`
- `long_context_threshold`, for a record with `long_context_cap`

Compaction, the overflow check of the transport, fork suggestions and the footer all use this capped value. The replay fingerprint does not include it, so changing the setting rebuilds nothing.

The output ceiling is the smaller of `limits.max_output_tokens` and the output limit of the capability. There are two exceptions. The `chatgpt` provider uses the full capability limit. `fake/echo` has no output limit in its catalogue record, so it uses the setting. Summary generation applies the same rules to its own 8,192-token bound.

An unsupported cache lifetime fails the plan. A one-hour lifetime without a recorded one-hour write price leaves cache writes unpriced.

The run keeps no copy of the plan. The loop estimates requests and costs from the catalogue as the run loaded it. Only the cache policy travels in the admission of the run. The credential-free replay fingerprint goes to the projection epoch of the run. A subagent resolves its model against the catalogue as it is when the subagent starts, like any run. So a refresh while its root runs applies to children that start after the refresh. No database transaction is held during model API work or cache publication work.

Requests, retries and cost estimates use the plan that the run resolved once, when it started. A refresh affects later admissions. It never reprices historical runs and never rewrites immutable segments. Changes to prices, limits and freshness do not reset replay. Semantic changes to the endpoint, protocol or adapter use a recorded projection reset. Credentials and listing policy are outside that fingerprint.

The settings snapshot of each message (`Catalog.RuntimeSnapshot`) contains the scalar settings and only the records of the selected model and subagent model, with their providers. Its `model_scope` is `selected`, keeping new snapshots under 10 KB. Unrelated built-in, configured and downloaded records stay out of the snapshot. Inspection derives the provenance of fields without expanding every catalogue leaf during startup.

`transport` extracts the provider's request identifier from `X-Request-Id` (`x-request-id`), `Request-Id` (`request-id`) or `X-Oai-Request-Id` (`x-oai-request-id`), validating it as a short safe identifier. It stores the ID on `provider_attempts.provider_request_id` for both completed and failed attempts, attaches it to `core.ProviderError` so failed runs print it with `-v`, and `history --runs --json` lists each run's IDs in `provider_request_ids`. Failed attempts also store the redacted provider error message in `provider_attempts.error_message` and show it with `-v` for every failed HTTP status.

The Chat Completions and Anthropic Messages stream parsers validate the decoded replay without retaining every SSE frame in `Turn.Raw` (`transport.Record` writes the finish reason, replay and any unknown Anthropic delta types recorded in `ignored_deltas`). Across Chat Completions, Responses and Anthropic, a stream error event with code `memory_pressure` discards the partial answer (never running partial tool calls), retries up to `core.PhysicalAttempts` with backoff, and exits 9 (`provider.unavailable`) with an out-of-memory message if all attempts fail.

### Prices and cache writes

The [dated provider fact review](provider-fact-review.md) records official fallback sources and sanitised public metadata.

- `cache_write_price` prices a five-minute creation where it applies.
- `cache_write_1h_price` supplies a separately published one-hour rate.
- OpenRouter refresh keeps its reported one-hour rate.
- Anthropic TTL creation subdivisions serialise as the nullable fields `cache_write_5m_tokens` and `cache_write_1h_tokens`. This includes aggregate usage.
- Mixed TTL creation requires a complete and consistent breakdown, and both applicable prices.
- Missing subdivisions or an unsupported schedule leave the estimate unknown. The requested TTL never replaces the billing evidence that the provider reported.

The long-context tier is data too. A record with `long_context_threshold` names two factors:

- `long_context_input_factor` multiplies every input price, including cache reads and writes.
- `long_context_output_factor` multiplies the output price.

A request above the threshold without both factors stays unpriced. `warnLongContext` in `internal/usecase/prompt_report.go` warns at the end of a run that sent such a request. A history can grow past the threshold in two cases: when `limits.max_context_tokens` is raised, and when a record has a threshold lower than the default of 272,000. A record with `long_context_cap` cannot cross its threshold, because `Catalog.Plan` caps the window at it.

The provider can report a cost. An example is OpenRouter's `usage.cost` in the last Chat event. It travels in `core.Usage.ReportedCostUSD` and replaces the estimate in `RunPlan.Estimate`. The reason is that OpenRouter may route a request to another upstream, or to the user's own key. The API-equivalent price of a subscription still uses the prices of the record.

### Related pages

uio has no separate signed-publication parser or refresh infrastructure. [Storage](storage.md#initialisation-and-compatibility) describes how the database is upgraded, or refused for other schema versions. [Provider fact review](provider-fact-review.md) records the reviewed embedded facts. [Performance findings](performance/findings.md) hold the controlled process and memory measurements and the separate measurements of the public metadata refresh.

## Custom transport and usage

### Chat options

The Chat options are:

| Option | Values |
|---|---|
| `output_token_field` | `''`, `'max_tokens'`, `'max_completion_tokens'` |
| `effort_parameter` | `''`, `'reasoning_effort'`, `'openrouter'`, `'disabled'` |
| `cache_key` | `''`, `'standard'`, `'disabled'` |
| `document_part` | `''`, `'file'`, `'image_url'` |
| `include_usage` | nullable |

- `image_url` rewrites each PDF `file` part of the rendered request into an `image_url` part with the same media reference. The transport expands it to a `data:application/pdf` URL. Stored segments keep the `file` part.
- An empty or disabled `cache_key` omits `prompt_cache_key`. The value `standard` sends the project-scoped key of the run ([caching](requests-and-replay.md#caching-across-invocations)), as the shipped OpenRouter provider does.
- An omitted `include_usage` defaults to true. An explicit false sends `stream_options.include_usage = false`.

These options are Chat-only. They preserve the presence and origins of settings. They can be inspected offline. `model_listing = 'disabled'` keeps configured entries without a request to `/models`.

### Unmetered runs

`include_usage = false` permits unmetered primary runs without a token budget. It refuses token-budgeted runs and child runs before admission. It also disables delegation from that primary run. Such primary runs can use validated Bash tools. But their input and output totals and their estimated costs stay unavailable.

A profile that requires usage stops with an accounting failure before tools run, when the input and output counters unexpectedly disappear. Missing counters serialise as null. A provider-reported zero stays zero.

A run with a token limit, including every child, sends no further request after one that billed an unknown amount. A finished child with unknown usage counts its whole cap against the shared pool. Failed or killed coordinator requests are kept apart from the model history. They are never settled as free.

### Request journal

Each admitted prompt request records its transport attempts before it is sent. A failed attempt keeps its reported input and output counters when they are complete, also when the answer stopped at the output limit (`LimitError.Usage`). Otherwise they stay unknown.

The request journal sums the attempts of each request. So a retry is counted once, and the final response is not counted twice. Events carry no usage. Every total reads the journal ([storage](storage.md#shared-snapshots-summary-content-and-request-accounting)). Recovery preserves ambiguous billing.

The summary request of a compaction is a request of the run with intent `compaction`. It journals its attempts the same way. Its usage and cost count toward the totals, the budget and the footer of the run. This accounting model cannot promise exactly-once charging on the provider side.

### Streams and URLs

- Streaming Chat requires a supported terminal finish and `[DONE]`. An EOF alone does not certify completion.
- uio validates completed tool declarations, IDs and JSON arguments before execution. Matching tool results replay in order.
- Unknown extras are not reflected. Reasoning replay is selected only through supported explicit fields.
- Generation refuses every redirect. A listing follows only a permanent redirect (301 or 308) on the same server.
- A missing required credential fails without a request. An empty credential setting sends no Authorization header.
- URL userinfo, query and fragments are rejected. Local HTTP, roots with a trailing slash, IPv6 literals and proxy prefixes are supported.

### Replay changes and local models

A semantic change to the endpoint, protocol or replay under an unchanged alias creates a new recorded epoch. Credential rotation, listing and usage-only settings do not rewrite replay. Each run keeps its replay fingerprint in its projection epoch. The review and pricing of a hosted capability do not transfer to another endpoint under the same alias.

The [local model recipe](performance/local-models.md) records verified Ollama and llama.cpp deployments with Qwen3 0.6B. It covers tool loops, fragmented arguments, usage and cancellation. It does not certify every compatible deployment.

### Stream reading and stop reasons

`sse.Read` reads lines with a `bufio.Reader`. It bounds only the whole response, by the fixed provider response limit of 8 MiB. The reason is that the Responses API sends the whole output in the one line of its `response.completed` event.

Two Anthropic stop reasons need special handling:

- `model_context_window_exceeded` is the context limit. So the run compacts and repeats the step.
- `pause_turn` is a `provider.unavailable` failure. Anthropic uses it for its own server tools, which uio never declares. uio cannot send a paused answer back without a user message.

A subscription response can leave the output of its completed envelope empty. Then the Responses adapter rebuilds the envelope with the items that the stream finished, in index order. So the projection checks that turn like any other.

### Gemini protocol and compatibility options

The shipped `gemini` provider speaks Google's native REST API (`internal/provider/gemini`, `internal/projection/gemini.go`) directly at `/v1beta/models/{model}:streamGenerateContent?alt=sse` with `x-goog-api-key` authentication:

- Tool declarations use `parametersJsonSchema`; tool results use `functionResponse` parts (carrying multimodal `inlineData` parts directly), and parallel `SegmentToolResults` segments merge into one `user` content turn at render time.
- Streamed `thought` parts and `thoughtSignature` fields stay attached to their parts in replay; cross-provider replayed calls receive `skip_thought_signature_validator` on the first call of a turn.
- Effort levels map to `thinkingLevel` (`none` maps to `thinkingBudget` 0), and `output.reasoning_summary` sets `includeThoughts`.
- `usageMetadata` combines `candidatesTokenCount` and `thoughtsTokenCount` into output tokens, stores `thoughtsTokenCount` as reasoning tokens, and treats an omitted `cachedContentTokenCount` as zero when prompt tokens are known.
- `structured_output = "native"` sends `responseMimeType = "application/json"` with `responseJsonSchema`.

Custom OpenAI-compatible gateways that proxy Gemini through `openai-chat` remain supported via `replay_fields = ["extra_content"]`, `chat.document_part = "image_url"`, and `chat.unreported_cache = "zero"` (`openaichat.Provider.GeminiUsage`).

### Parallel tool calls

The nullable `parallel_tool_calls` sends an explicit standard Chat setting only with declared tools. These do not depend on tool access. Omission uses the server default. An explicit false is preserved. The local llama.cpp recipe enables the setting to exercise multiple calls in one response.

Missing price-sensitive cache counters or unsupported write schedules cannot produce a precise dollar estimate. [Performance evidence](performance/README.md) records the cache-policy experiments. It also records why the normal transport defaults stay as they are: preparing a connection early gave no useful improvement.

[Technical index](README.md) | [User documentation](../README.md)
