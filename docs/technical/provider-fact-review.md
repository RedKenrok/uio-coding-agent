# Provider fact review

This page holds the provider facts that uio relies on, with the date of each check. The probes behind them are described beside their fixtures, for [Responses](../../testdata/openai-responses/README.md), [Chat Completions](../../testdata/openai-chat/README.md) and [Anthropic Messages](../../testdata/anthropic/README.md).

## Models and prices

Reviewed on 2026-10-04. The sanitised [provider fixture](../../internal/models/testdata/provider-review.json) contains public metadata for the five routed fallback models. Availability in a public listing does not establish account access or supported effort levels. Prices are USD per token in that fixture; configuration uses USD per million tokens. Subscription profiles retain unknown prices.

[GPT-6.1 Sol](https://developers.openai.com/api/docs/models/gpt-6.1-sol) and [GPT-6 Sol](https://developers.openai.com/api/docs/models/gpt-6-sol) supply embedded context/output limits and effort restrictions. [Pricing](https://developers.openai.com/api/docs/pricing) supplies standard and long-context schedules. Native and routed endpoints have separate records and provenance. [OpenAI cache documentation](https://developers.openai.com/api/docs/guides/prompt-caching) documents a 1024-visible-token minimum for these models, writes at 1.25 times uncached input and a 30-minute lifetime renewed by reuse. Missing write counters leave costs unknown. uio has no setting for OpenAI's explicit cache controls.

[Sonnet 5.5](https://platform.claude.com/docs/en/models/sonnet-5-5/overview) and [effort documentation](https://platform.claude.com/docs/en/build-with-claude/effort) confirm the limits, adaptive thinking and five effort levels. [Claude cache documentation](https://platform.claude.com/docs/en/build-with-claude/prompt-caching) documents a 512-token minimum, five-minute and one-hour writes, separate TTL counters and renewal through reuse. Its reviewed per-million rates are input 2, output 10, read 0.1, five-minute write 2.5 and one-hour write 4; the [pricing page](https://platform.claude.com/docs/en/about-claude/pricing) gives the read rate as 0.05 times input, checked on 2026-12-12. The `openrouter/anthropic/claude-sonnet-5.5` record has the same rates, because OpenRouter passes Anthropic's prices on unchanged. [Haiku 5.5](https://platform.claude.com/docs/en/models/haiku-5-5/overview) has the same 1M window, 128K output, adaptive thinking, five effort levels and 512-token cache minimum. Its rates are input 0.1, output 0.5, read 0.01, five-minute write 0.125 and one-hour write 0.2 for a prompt up to 100,000 tokens, and five times each above it; the prompt length counts cache reads and writes. Its record sets `long_context_cap`, so runs compact before that tier. Claude 4.6 and later models other than Haiku 5.5 bill the whole 1M window at one rate. OpenAI prices GPT-6 and GPT-5.4 to 5.6 requests above 272,000 input tokens at twice the input and 1.5 times the output rates, which the default `limits.max_context_tokens` of 272,000 stays within; Gemini 3.1 Pro Preview is the only Gemini model with a tier, at 200,000 tokens. All checked on 2026-12-12. Mixed TTL writes require a counter breakdown. The CLI preserves these prices and subdivisions and leaves creation cost unknown when the required breakdown is absent.

Cache minimums and lifetimes for [cache miss reasons](requests-and-replay.md#requests-caching-and-the-frozen-prefix) were reviewed on 2026-10-08 against the same two cache guides. The OpenAI guide gives a 1,024-token minimum and a 30-minute lifetime for GPT-5.6 and later, so `openai/gpt-6-sol` and `openai/gpt-6.1-sol` record `cache_min_tokens = 1024` and `cache_lifetime_seconds = 1800`. The Claude guide lists Sonnet 5.5 among the 512-token models and gives a five-minute default lifetime measured from the start of the request that wrote or read the entry, so `anthropic/claude-sonnet-5-5` records 512 and 300. The subscription endpoint has no cache documentation of its own and OpenRouter chooses the upstream, so those records and the free routed models leave both unknown.

[Sonnet 5.6](https://platform.claude.com/docs/en/models/sonnet-5-6/overview) and [Opus 5.6](https://platform.claude.com/docs/en/models/opus-5-6/overview) have the same 1M window, 128K output, five effort levels, 512-token cache minimum and five-minute default lifetime as Sonnet 5.5. Sonnet 5.6 also has the same prices. Opus 5.6 costs 4 for input, 20 for output, 0.2 for a cache read, 5 for a five-minute write and 8 for a one-hour write. Both were checked against Anthropic's documentation on 2026-12-22, without a live request. Three documented changes from the 5.5 models touch uio. An answer that cannot match a `--schema` ends with the stop reason `schema_enforcement_failed`, which uio reports as a provider failure that a retry can fix. A request that changes anything before a replayed thinking block gets a 400 error, and uio's frozen replay is meant to prevent such a change. Opus 5.6 also requires 30-day data retention, so an account with zero data retention may get a 400 error.

The [model catalogue](https://developers.openai.com/api/docs/models) supplies the records of GPT-6.3 Astra, GPT-6.2 Astra and Sol, GPT-6.1 Terra, and GPT-6 Astra and Luna. All have a 1,050,000-token window and a 128,000-token output limit, and double the input rates and raise the output rate by half above 272,000 input tokens. GPT-6.1 Terra and GPT-6 Luna accept effort `none`; the others refuse it. The pages of GPT-6.2 do not list the levels they accept, so those records take the levels of GPT-6.3 Astra. [Fable 5.2](https://platform.claude.com/docs/en/models/fable-5-2/overview) and [Opus 5.5](https://platform.claude.com/docs/en/models/opus-5-5/overview) have the same limits, effort levels and cache rules as Opus 5.6. Opus 5.5 also has its prices. Fable 5.2 costs 8 for input, 40 for output, 0.2 for a cache read, 10 for a five-minute write and 16 for a one-hour write. All were checked on 2026-12-24 against the documentation, without a live request. uio assumes 272,000 tokens for an unknown OpenAI model. That is where the higher rates of the large models start, and what the 400,000-token window of GPT-5.2 and GPT-5.4 mini leaves for input next to their 128,000 output tokens. Claude Haiku 4.5 and Opus 4.5 have 200,000 tokens, below the 400,000 that uio assumes for an unknown Anthropic model; a refreshed Anthropic listing states their real window.

Dynamic provider fields retain their own observation timestamps. This review does not convert missing facts into provider evidence. Routed reasoning flags alone do not validate model-specific effort subsets, so the two free fallback models assert no undocumented levels. An explicit local capability assertion can supply independently verified levels. Endpoint redirects invalidate hosted capability and price assumptions.

## Chat Completions cache key

Reviewed on 2026-10-09 for `providers.NAME.chat.cache_key`. The [OpenAI Chat Completions reference](https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create) and the request parameters of the official [Python SDK](https://github.com/openai/openai-python/blob/main/src/openai/types/chat/completion_create_params.py) list `prompt_cache_key` as an optional string on chat completion creation, "used by OpenAI to cache responses for similar requests to optimise your cache hit rates", replacing the `user` field. The [OpenAI cache guide](https://developers.openai.com/api/docs/guides/prompt-caching) says keys influence routing without pinning a request to a machine or guaranteeing a hit, and that GPT-5.6 and later models do not need a key to optimise caching.

The [OpenRouter prompt caching guide](https://openrouter.ai/docs/features/prompt-caching#provider-sticky-routing) documents provider sticky routing: after a cached request OpenRouter routes later requests of the same conversation to the same provider endpoint, for 10 minutes of inactivity, and only where cache reads are cheaper than uncached input or no manual provider order is given. A body `session_id` or an `x-session-id` header names the conversation; "If neither is set, OpenRouter falls back to the OpenAI-style `prompt_cache_key` request field as the sticky routing key." The guide does not say whether OpenRouter forwards the field to an OpenAI upstream, and its [request parameters page](https://openrouter.ai/docs/api/reference/parameters) does not list it. A live request through OpenRouter with the key succeeded ([findings](performance/findings.md#prompt-cache-prefix-and-hit-rate)), so the shipped `openrouter` provider sends the key. Custom Chat providers keep it disabled unless configured, because a compatible server may reject an unknown field.

## Appending after an interrupt

uio appends the next prompt to the live epoch after an interrupt on every protocol, and no interrupt starts a new epoch. Live probes on 2026-12-05 and 2026-12-07 showed that this works. They interrupted a run during text, before a tool call, while a tool ran, after reasoning and after a tool loop, and also continued in a fork.

- Every request after an interrupt was accepted. No provider returned a role-order, reasoning or signature error.
- The appended request keeps every earlier reasoning item and signed thinking block. A reasoning item or thinking block that had only started is not part of the partial answer, so a request never holds one without its output.
- An interrupted tool run records no partial answer.
- Each Responses and Anthropic request read at least everything up to the previous completed request from the cache ([findings](performance/findings.md#prompt-cache-prefix-and-hit-rate)).

### Chat Completions after an interrupt

uio renders the partial text as a `system` message, so a `user` message never follows another one. The [Chat probe](../../testdata/openai-chat/README.md#interrupt-fixtures) used one free OpenRouter route. There the gain is the kept reasoning, not more cache reads.

### Responses and Anthropic Messages after an interrupt

Responses renders the partial text as a `developer` message before the new `user` message. On Anthropic the earlier user message, the notice and the new message are three `user` messages in a row, which the API accepts. The [Responses](../../testdata/openai-responses/README.md#interrupt-fixtures) and [Anthropic](../../testdata/anthropic/README.md#interrupt-fixtures) pages give the cache reads of each case.

## Structured output fields

Probed on 2026-12-07 with one `--schema` run per model. Every answer matched the schema on the first request.

| Models | Field |
| --- | --- |
| `gpt-6-sol` and `gpt-6.1-sol`, with an API key and with the ChatGPT sign-in | `text.format` |
| `claude-sonnet-5-5`, `claude-haiku-5-5`, `claude-opus-5-5` | `output_config.format`, next to the effort |
| `openrouter/nvidia/nemotron-3-ultra-550b-a55b:free` | `response_format` |

These OpenAI, ChatGPT and Anthropic records are `native`. The routed OpenRouter records also keep the prompt fallback: one accepted free route does not show that every upstream enforces `response_format`. The paid OpenRouter routes are not tested. The [findings](performance/findings.md#structured-output-and-the-prompt-cache) measure the effect of the field on the prompt cache.

## Subscription limit data

Probed on 2026-10-13 with the Sign in with ChatGPT access token. uio cannot read the 5-hour and weekly limits of a ChatGPT plan:

- `POST https://api.openai.com/v1/responses` returns none of the limit headers that the Codex CLI reads (`x-codex-primary-*`, `x-codex-secondary-*`, `x-codex-credits-*`) and no `x-ratelimit-*` headers. Its events hold no limit fields.
- The usage and account endpoints on `chatgpt.com/backend-api`, `auth.openai.com` and `api.openai.com/v1/me` refuse the token with HTTP 401 or 403. The token is limited to inference.
- Neither the access token nor the ID token names the account, so uio cannot send the `ChatGPT-Account-ID` header that the Codex CLI sends. The Codex CLI signs in with its own client and a different scope.
- OpenAI documents no usage or limit endpoint for Sign in with ChatGPT.

## ChatGPT plan usage limit

Probed on 2026-12-08 with a ChatGPT Plus account whose settings limited uio to 10% of the plan's usage.

- The limit does not arrive as HTTP 429. The response is HTTP 200 with an event stream that holds an `error` event and then `response.failed`. The code `subscription_sharing_usage_limit_exceeded` is in a nested `error` object, not at the top level that the Responses API documents. uio reads both places.
- The request ID is only in the `X-Oai-Request-Id` header, so `transport.Options.Run` adds it to the stream error.
- Neither the headers nor the body hold a reset time. So uio cannot wait for the reset and continue. It stops after one request, and the error points to the usage page, which shows when the limit resets.

The [fixture](../../testdata/openai-responses/README.md#usage-limit-fixture) holds the response, and `TestPlanUsageErrors` replays it. The HTTP 429 form in OpenAI's errors guide was not seen, so its test uses a made-up response.

## ChatGPT sign-in registration

Checked on 2026-12-10 with a real ChatGPT account. `uio login chatgpt` named uio as `uio`, and ChatGPT settings listed it under that name. After `uio logout chatgpt`, deleting `uio.db` and signing in again, OpenAI reused the same registration instead of adding a second uio, because `chatgpt-host.json` kept the host ID. Declining plan usage on the consent page ended with `ChatGPT plan usage was not allowed at sign-in` and stored no sign-in.

## Subscription compaction

Probed on 2026-10-13 against `POST https://api.openai.com/v1/responses` with the Sign in with ChatGPT access token and `gpt-6.1-sol`. The subscription refuses all three ways to create a compaction checkpoint:

- **Compaction trigger**, the way the Codex CLI does it: a `compaction_trigger` input item returns HTTP 400 `subscription_sharing_unsupported_capability`, with and without the `x-codex-beta-features: remote_compaction_v2` header.
- **[Standalone endpoint](https://developers.openai.com/api/reference/resources/responses/methods/compact)** `/v1/responses/compact`: HTTP 401 `rejected_by_hardened_oauth_boundary`.
- **[Server-side compaction](https://developers.openai.com/api/docs/guides/compaction#server-side-compaction)** with `context_management`: the API checks the argument (at least 1,000 tokens) but does not compact. An input of 1,450 tokens over a threshold of 1,000 returned only the assistant message.

The subscription does accept a `compaction` input item and verifies it: invalid `encrypted_content` returns HTTP 400 `invalid_encrypted_content`. But this token has no way to get a valid one.

## Native compaction

Both API-key providers document a compaction the client asks for at a point it chooses and replays afterwards. uio uses only the documented shapes ([provider compaction](compaction.md#provider-compaction)), one compaction request each; no live probe has checked them yet.

- **OpenAI Responses** ([compaction guide](https://developers.openai.com/api/docs/guides/compaction)): `{"type": "compaction_trigger"}` as the last input item of a `POST /v1/responses` request returns a `compaction` item, "opaque and not intended to be human-interpretable". The guide's examples replay the whole output of that request first in the next input. The standalone `/v1/responses/compact` endpoint returns a window the guide says to pass on as-is, and `context_management` compacts inside an ordinary request at a threshold; uio uses neither, because it chooses the kept steps and the moment itself. The guide names no supported models and documents nothing for the Sign in with ChatGPT token, which refused all three routes ([subscription compaction](#subscription-compaction)).
- **Anthropic** ([compaction on demand](https://platform.claude.com/docs/en/build-with-claude/compaction-on-demand), [keeping recent turns](https://platform.claude.com/docs/en/build-with-claude/compaction-keep-recent-turns)): beta header `compact-2026-09-04` on the compaction request and every later request that carries the block, on Claude Sonnet 5.5, Haiku 5.5, Opus 5.5 and other current models. The request sends the messages to summarise with the same `system` and `tools` and `"compaction": {"type": "summarize"}`; it may not carry `stop_sequences`, `output_config.format`, a forced `tool_choice`, `context_management` or an open tool call. The answer stops with `compaction` and holds one `compaction` block with a readable `content` and a `signature`; streaming delivers it whole in `content_block_start`. Top-level usage is zero and the cost is the `compaction` entry of `usage.iterations`. The block goes first, as its own assistant message or as the first content block of the first message, exactly as returned, with exactly one block per request; kept turns follow it unchanged. Errors are 529 `compaction_unavailable` (retry) and 400 `compaction_block_misplaced`, `compaction_signature_invalid`, `compaction_content_mismatch` and `compaction_nothing_to_summarize`, with the code in `error.details.error_code`.

## Responses reasoning summaries

Probed on 2026-10-13 for `output.reasoning_summary` with `chatgpt/gpt-6.1-sol` at effort `low`. The API-key endpoint was not probed.

- The subscription accepts `"summary": "auto"` and `"detailed"`, and reports `"detailed"` for both.
- A short answer with fewer than about 20 reasoning tokens returns an empty `summary` array. A task with 68 reasoning tokens returned a summary of about 80 words.
- The summary arrives only in the streamed `response.output_item.done` items, so uio keeps it in the replay from there.
- The summary does not count as output tokens. A replayed summary is accepted and costs at most a few input tokens.

uio therefore offers `output.reasoning_summary` as an opt-in setting that sends `"summary": "auto"`. It is off by default.

## Prompt cache lifetimes

Probed on 2026-12-07 with `claude-haiku-5-5` and `gpt-6-luna` for the [cache lifetimes plan](../plans/cache-lifetimes.md); the recordings replay with `go run ./tools/cachecost probe` ([findings](performance/findings.md#live-checks)). Each check wrote a fresh prefix of 2,000 to 12,000 tokens and sent it again.

- **Anthropic Messages** accepts mixed lifetimes in one request, a one-hour breakpoint on the system prompt before a five-minute one on the message, and reports the writes split in `cache_creation.ephemeral_1h_input_tokens` and `ephemeral_5m_input_tokens`. A one-hour breakpoint on a prefix that a five-minute entry already holds reads that entry and writes nothing, as the [Claude cache guide](https://platform.claude.com/docs/en/build-with-claude/prompt-caching) states; the prefix is not cached ten minutes later. A read also renews the shorter entries inside the prefix it read. When a one-hour breakpoint misses, a hit on a five-minute entry before it does not count, as the guide says.
- **OpenAI Responses** takes `prompt_cache_options: {"ttl": "30m" | "12h"}` for GPT-5.6 and later, and reports writes in `input_tokens_details.cache_write_tokens_details.ttl_30m_tokens` and `ttl_12h_tokens`. The [OpenAI cache guide](https://developers.openai.com/api/docs/guides/prompt-caching) prices a 12-hour write at 2.5 times the input price against 1.25 times, and a read keeps a 12-hour entry alive at least 30 minutes past the read. The older `prompt_cache_retention: "24h"` is accepted but has no effect on `gpt-6-luna`: its writes are 30-minute writes.
- **OpenAI Chat Completions** accepts `prompt_cache_options` with `"30m"` only; `"12h"` returns HTTP 400 `Invalid value: '12h'. Supported values are: '30m'.`
- **OpenRouter** passes Anthropic's mixed lifetimes on: the billed `usage.cost` of 0.001964 dollars for 11,492 written tokens matches about 7,000 tokens (the system prompt) at the one-hour price and the rest at the five-minute price, although its Chat usage does not split the writes. It accepts `prompt_cache_options: {"ttl": "12h"}` for `openai/gpt-6-luna` but bills the write at the 30-minute price, so the option does not reach OpenAI or is ignored.
- The **ChatGPT subscription** refuses any `prompt_cache_options` lifetime with HTTP 400 ([findings](performance/findings.md#live-checks)).

## Image input

Reviewed on 2026-12-07 for [images](../input-output.md#images).

- **Anthropic** ([vision guide](https://platform.claude.com/docs/en/build-with-claude/vision)) accepts JPEG, PNG, GIF and WebP as `image` blocks with a base64 `source`, in a user message and inside `tool_result` content. An animation is read as its first frame. One image may be 10 MB of base64 on the Claude API and 5 MB on Amazon Bedrock, and 8000 pixels per side; above 20 images in one request every image must stay within 3,000 pixels per side. An image costs `ceil(width / 28) * ceil(height / 28)` tokens after it is scaled to fit the model's tier: a 2,576-pixel long edge and 4,784 tokens for Claude 4.7 and later, 1,568 pixels and 1,568 tokens for older models. The Models API reports `capabilities.image_input.supported`; `claude-haiku-5-5` reports true.
- **OpenAI** ([images and vision guide](https://developers.openai.com/api/docs/guides/images-vision)) accepts PNG, JPEG, WebP and still GIF, up to 512 MB per request and 1,500 images. Current models count 32-pixel patches times a multiplier of 1.2. The default detail level `auto` scales only an image with a side above 65,535 pixels and rejects one above 30,000 patches, so a large screenshot can cost tens of thousands of tokens; `high` fits the image within 2,048 pixels and 2,500 patches, at most 3,000 tokens. The [Responses reference](https://developers.openai.com/api/reference/resources/responses/methods/create) lets `function_call_output.output` be an array of `input_text`, `input_image` and `input_file` parts; an `input_image` takes a data URL in `image_url`. The [Chat Completions reference](https://developers.openai.com/api/reference/resources/chat/subresources/completions/methods/create) allows only text parts in a tool message, and `image_url` parts with `url` and `detail` in a user message. The OpenAI model list states no input modalities.
- **OpenRouter** lists `architecture.input_modalities` per model. On 2026-12-07 five free models listed `image` together with tool support, among them `nvidia/nemotron-3.5-super-vl:free`, `google/gemma-4-31b-it:free` and `google/gemma-4-26b-a4b-it:free`. Its image guide documents the Images API, not Chat Completions; uio sends the OpenAI Chat shape. OpenRouter accepted it for `nvidia/nemotron-3.5-super-vl:free` in the [live check](performance/findings.md#images-through-cat).

uio uses the strictest limits: 5 MiB of bytes and 8000 pixels per side per image that it sends. It asks OpenAI for `detail: "high"`.

**Resize rules.** Both providers document the exact size they scale an image to, and uio shrinks images to that size (`internal/mediafile/fit.go`). A long-edge limit alone is not enough: for most photos and screenshots the token or patch budget decides the size.

- **Anthropic** ([coordinates guide](https://platform.claude.com/docs/en/build-with-claude/vision-coordinates#how-claude-resizes-and-pads-images)): the largest size with the same aspect ratio where each side, rounded up to a multiple of 28, stays within the edge limit, and `ceil(width / 28) * ceil(height / 28)` stays within the token budget. The guide gives a reference implementation in Go: a binary search along the long edge, with the short edge rounded half to even. The high-resolution tier (Claude 4.7 and later) allows 2,576 pixels and 4,784 tokens; the standard tier (older models) allows 1,568 pixels and 1,568 tokens.
- **OpenAI** ([images and vision guide](https://developers.openai.com/api/docs/guides/images-vision)): fit within the detail level's pixel limit. When `ceil(width / 32) * ceil(height / 32)` then exceeds the patch budget, scale by `sqrt(32 * 32 * budget / (width * height))`, adjust down so both sides fit whole patches, and round down. For `detail: "high"` the GPT-5.4 to GPT-5.6 models use 2,048 pixels and 2,500 patches. The guide lists `gpt-6-astra` with 2,500 patches and a 65,535-pixel limit instead. Tokens are the patches times 1.2.
- **GPT-6 Sol and Luna** are not in the guide, and their model pages state no image sizing. A probe on 2026-12-07 sent plain grey PNGs to `gpt-6-luna` and `gpt-6-sol` on Responses with `detail: "high"` and read `usage.input_tokens` (10 for the text alone). Both models gave the same counts: 1024x1024 cost 1,229 tokens (1,024 patches times 1.2), 3000x3000 cost 3,001 (the 2,500-patch budget), and 4096x512 cost 2,458, which is 2,048 patches at its full size. A 2,048-pixel limit would have scaled it to 2048x256 and 615 tokens. So both follow the `gpt-6-astra` rule, which uio calls `openai-patches`.

What the rules give, compared with a long-edge limit alone:

| Original | Long edge 2,576 | Claude, high tier | Claude, standard tier | Long edge 2,048 | GPT-5.4 to 5.6, `high` | GPT-6, `high` |
| --- | --- | --- | --- | --- | --- | --- |
| 5120x2880 (16:9) | 2576x1449 | 2576x1449, 4,784 tokens | 1456x819, 1,560 tokens | 2048x1152 | 2048x1152, 2,765 tokens | 2104x1184, 2,931 tokens |
| 2880x2160 (4:3) | 2576x1932 | 2212x1659, 4,740 tokens | 1270x952, 1,564 tokens | 2048x1536 | 1824x1368, 2,942 tokens | 1824x1368, 2,942 tokens |
| 6016x6016 (square) | 2576x2576 | 1932x1932, 4,761 tokens | 1092x1092, 1,521 tokens | 2048x2048 | 1600x1600, 3,000 tokens | 1600x1600, 3,000 tokens |
| 1170x2532 (phone) | unchanged | unchanged, 3,822 tokens | 725x1568, 1,456 tokens | 946x2048 | 946x2048, 2,304 tokens | 1056x2285, 2,852 tokens |
| 4096x512 (wide) | 2576x322 | 2576x322, 1,104 tokens | 1568x196, 392 tokens | 2048x256 | 2048x256, 615 tokens | unchanged, 2,458 tokens |

For a 4:3 image the exact rule stores about 16% fewer bytes than the edge limit, and for a square photo about 45% fewer.

## PDF input

Reviewed on 2026-12-07 for [PDFs](../input-output.md#pdfs).

- **Anthropic** ([PDF support](https://platform.claude.com/docs/en/build-with-claude/pdf-support)): a `document` block with a `base64` source and `media_type: "application/pdf"`. All active models support it. At most 600 pages per request, or 100 when the context window is under 1M tokens, and 128 MB per request on the Claude API. No passwords or encryption. Each page costs its extracted text (typically 1,500 to 3,000 tokens) and an image of at most 1,568 tokens, because page images use the standard resolution tier on every model. The guide asks for PDFs before text. A `tool_result` may hold `text`, `image`, `document` and `search_result` blocks ([handle tool calls](https://platform.claude.com/docs/en/agents-and-tools/tool-use/handle-tool-calls)), so a command's PDF can go inside its result.
- **OpenAI** ([file inputs](https://developers.openai.com/api/docs/guides/pdf-files)): Responses takes an `input_file` part with `filename` and `file_data` as a data URL, and an optional `detail` (`auto` means `high` from GPT-5.6 on). The API "extracts both text and page images and sends both to models that accept image inputs". Each file must be under 50 MB, and so must all files of one request together. `function_call_output.output` may hold `input_file` parts ([Responses reference](https://developers.openai.com/api/reference/resources/responses/methods/create)). Chat Completions takes a `file` part, `{"type": "file", "file": {"filename": ..., "file_data": ...}}`, in user messages only; tool messages carry text only, and file parts take no `detail`.
- **OpenRouter** ([PDF inputs](https://openrouter.ai/docs/features/multimodal/pdfs)): the Chat `file` part with a data URL. The `file-parser` plugin chooses the engine: `native` for models that read files themselves (charged as input tokens), `cloudflare-ai` (free, text only) and `mistral-ocr` ($2 per 1,000 pages, even with your own provider key). Without a choice, OpenRouter uses the model's native support and otherwise `mistral-ocr`, so a free model could cause an OCR charge. The model list states `file` in `architecture.input_modalities` for models with native support.

uio places documents after the message text, like images, so the line that names a file comes before the file in every protocol. The Anthropic guide recommends documents first for the best results; it is advice, not a requirement, and the live check below answered correctly with documents last.

A check on 2026-12-07 sent a one-page PDF inside a `function_call_output` to `gpt-6-luna` and inside a `tool_result` to `claude-haiku-5-5`. Both accepted it and read the payment reference from it. The [measurements](performance/findings.md#pdf-input) give the tokens per page.

## Gemini through the native API

The built-in `gemini` provider uses Google's native API. Checked on 2026-12-22 with `gemini/gemini-3.1-flash-lite` through uio, and on 2026-12-08 against Google's [thinking](https://aistudio.google.com/docs/thinking), [caching](https://aistudio.google.com/docs/caching) and [pricing](https://aistudio.google.com/docs/pricing) pages.

- **Listing.** `GET /v1beta/models` lists `inputTokenLimit`, `outputTokenLimit` and `supportedGenerationMethods`, takes the key only in `x-goog-api-key` and pages with `nextPageToken`. Gemini 4 model pages state a window of 1,048,576 tokens that input and output share.
- **Effort.** `gemini-3.1-flash-lite` accepts `low`, `high` and `none`. At `none` the API reports no thinking count, so uio shows it as unknown. Embedded records use the levels of the thinking guide, plus `none` for 3.1 Flash-Lite.
- **Thought summaries.** `high` returned a summary, which stayed out of the answer. `low` returned none for the same question, although it used thinking tokens.
- **Tool loop.** The API accepts the replayed `thoughtSignature` values over several steps and prompts.
- **Media and structured output.** A PNG and a PDF attached with `--file` were read correctly, and so was a PNG that a command printed. `--schema` returned matching JSON.
- **Prompt cache.** Implicit caching needs a 4,096-token prefix on Gemini 3 and 4 models and is best effort, for up to 24 hours, so records leave the lifetime unknown. Three of four follow-up requests read about 16,300 of 19,200 input tokens. One request a few seconds after a hit read nothing.
- **Prices** (USD per million tokens, paid tier: input, output, cache read): `gemini-4-carbon` 4, 20, 0.20; `gemini-4-neon` 3, 15, 0.15; `gemini-4-hydrogen` 1.50, 7.50, 0.075; `gemini-3.1-pro-preview` 2, 12, 0.20, with input and cache doubled and output times 1.5 above 200,000 input tokens; `gemini-3.5-flash-lite` 0.30, 2.50, 0.03; `gemini-3.1-flash-lite` 0.25, 1.50, 0.025. Implicit caching charges no write. `gemini-3.8-flash` and `gemini-3.6-flash` change price on 2027-01-01, so they have no embedded record.

A custom provider can use Google's OpenAI-compatible endpoint instead. The [Chat fixtures](../../testdata/openai-chat/README.md#gemini-through-the-openai-compatible-endpoint) describe how it differs.

[Technical index](README.md) | [User documentation](../README.md)
