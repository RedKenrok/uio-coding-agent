# Captured Responses exchange

These are live fixtures from `https://api.openai.com/v1/responses`, using `gpt-6-sol`, `store: false`, medium effort, streaming and explicit `reasoning.encrypted_content` inclusion. The selected ID was checked against the model-list endpoint and the [official model documentation](https://developers.openai.com/api/docs/models/gpt-6-sol) before the exchange.

The controlled prompt asks for an integer from `get_number`, then asks whether it is prime. The tool result is the literal string `17`. No repository content, user files or credentials were sent.

1. `01-call` records a function call. This turn has no reasoning item, which is valid.
2. `02-result` sends that call back with its output and records encrypted reasoning plus the final assistant message.
3. `03-cancel` replays the earlier items, including encrypted reasoning, and adds a request for a long list of integers. The client cancels after two visible text deltas. The saved stream has no completed event.

Request JSON and SSE bodies are saved. Headers are never saved. Every save checks that the API key does not occur in the content. The [placeholders](#placeholders) keep the shape of the IDs and the encrypted reasoning, because both are part of the replay contract.

`model-not-found.json` records a separate failed attempt with `gpt-5.2-codex`. The model-list endpoint listed that ID, but the Responses endpoint refused it with `model_not_found`. Listing alone does not establish account access.

The permanent offline test compares earlier items byte for byte after canonical encoding, checks the function call/output linkage, checks encrypted reasoning replay and verifies that the cancellation fixture is incomplete. All provider-bound JSON uses the same encoder with `SetEscapeHTML(false)`.

The [reasoning guide](https://developers.openai.com/api/docs/guides/reasoning) now says encrypted reasoning is returned by default in stateless mode and the explicit include remains supported. The capture keeps the explicit include. Function item linkage and streaming are described in the [function-calling guide](https://developers.openai.com/api/docs/guides/function-calling).

## Placeholders

No fixture holds a value that OpenAI issued to an account. Response, item and call IDs are numbered placeholders, and the same ID has the same placeholder in every file. Encrypted reasoning is a run of `A` of the original length, because the context estimate depends on the size. Cache keys, the safety identifier and the moderation metadata are replaced or emptied too. So these files test parsing and replay, but OpenAI would refuse the encrypted items. Do the same with every new capture.

## Interrupt fixtures

`interrupt-append` (API key, `openai/gpt-6-sol`) and `interrupt-append-subscription` (ChatGPT subscription sign-in, `chatgpt/gpt-6-sol`) hold live evidence that the Responses API accepts a request appended to the live epoch after an interrupt ([provider fact review](../../docs/technical/provider-fact-review.md#responses-and-anthropic-messages-after-an-interrupt)). For each interrupt point, `NAME.next.request.json` is the request uio sent after the interrupted response and `NAME.next.sse` is the accepted answer with its usage. `fork` is the first request of a fork taken after the interrupt. The requests replay the encrypted reasoning items of the earlier turns. The working directory is replaced by `/workspace` and the account name by `user`.

Probed on 2026-12-07. A temporary build sent SIGINT to itself a set time after the first streamed bytes of the chosen kind, and then appended the next prompt to the live epoch. The runs used effort `medium` with tools on, in a scratch Git project whose `AGENTS.md` was padded to about 2,000 tokens so that the shared start passes every cache minimum. The table gives the input tokens read from the cache.

| Interrupt point | How the run was interrupted | Responses (API key) | Responses (subscription) |
| --- | --- | --- | --- |
| During streamed text of a final answer, after a turn with reasoning | SIGINT 1.5 s after the first text delta | accepted, 2,878 of 3,241 read | accepted, 2,688 of 2,948 |
| During streamed text before a tool call | SIGINT at the first text delta; no call had arrived | accepted, 2,673 of 2,703 | accepted, 2,560 of 2,705 |
| While a tool runs | SIGINT 5 s after the first call item, with the command running | accepted, 2,987 of 3,082 | accepted, 2,816 of 3,049 |
| After two turns with reasoning | SIGINT 1.5 s after the first text delta of the third answer | accepted, 3,087 of 3,452 | accepted, 2,944 of 3,220 |
| After a tool loop | SIGINT 1.5 s after the first text delta of the answer that followed two calls | accepted, 2,931 of 3,275 | accepted, 2,688 of 3,043 |
| In a fork taken after the interrupt | `uio fork`, then one prompt in the fork | accepted, 2,873 of 3,218 | accepted, 2,944 of 3,256 |

Every request answered HTTP 200 with a completed response, and none returned `invalid_encrypted_content`. The prompts before the interrupt produced 110 to 320 reasoning tokens per answer.

## Structured output fixtures

`structured-output/api` (`openai/gpt-6-sol`) and `structured-output/subscription` (`chatgpt/gpt-6-sol` with the ChatGPT sign-in) are live `--schema` runs that send the schema in `text.format` ([provider fact review](../../docs/technical/provider-fact-review.md#structured-output-fields)). Each has the request and the received stream, probed on 2026-12-07 at effort `low` with tools off and a schema of three fields. The working directory is replaced by `/workspace`. The Anthropic and Chat Completions runs of the same probe are in their own `structured-output` folders.

## Usage limit fixture

`subscription-usage-limit.sse` is the stream a ChatGPT plan answered once its usage limit for uio was reached, and `subscription-usage-limit.headers.json` is the status and the headers of that response ([provider fact review](../../docs/technical/provider-fact-review.md#chatgpt-plan-usage-limit)). The cookies, turn state, Cloudflare ray, model list tag and request ID in the headers are replaced too.

Probed on 2026-12-08 with `chatgpt/gpt-6-sol` at effort `low` and tools off. A temporary program sent requests of about 116,000 new input tokens through uio's `chatgpt` adapter, each with a random start so that none read the cache. The limit answered the sixth request, after about 580,000 input tokens, and every later request got the same stream.
