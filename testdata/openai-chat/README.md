# Chat Completions fixture provenance

`captured` contains a live OpenRouter `qwen/qwen3.8-27b:free` tool exchange. `captured-nemotron` contains a live `nvidia/nemotron-3-ultra-550b-a55b:free` exchange. Each holds the sent requests, the received SSE and the completed frozen replay, without credentials and HTTP headers.

The capture supplied a deterministic `hello` tool result. Actual Bash execution, continuity and interruption recovery are exercised separately in the workflow and subprocess tests.

Response, message and call IDs, cache keys and signatures are placeholders of the same length. The same ID has the same placeholder in every file. Signatures are a run of `A`, so a provider would refuse them. Do the same with every new capture.

## Interrupt fixtures

`interrupt-append` holds live OpenRouter `nvidia/nemotron-3.5-lightning:free` evidence that the Chat protocol accepts a request appended to the live epoch after an interrupt ([provider fact review](../../docs/technical/provider-fact-review.md#chat-completions-after-an-interrupt)). For each interrupt point, `NAME.next.request.json` is the request uio sent after the interrupted response and `NAME.next.sse` is the accepted answer with its usage chunk. The working directory is replaced by `/workspace` and the account name by `user`.

Probed on 2026-12-05. OpenRouter served the model from Nvidia, and it returns `reasoning_details` as readable text without a signature. A probe drove the uio binary through a local recording proxy, sent SIGINT after the first streamed bytes of the chosen kind, and then sent one more prompt. One build appended that prompt to the live epoch, and another rebuilt the epoch.

| Interrupt point | How the run was interrupted | Request after the interrupt | Input | Cache read |
| --- | --- | --- | --- | --- |
| During streamed text of a final answer | SIGINT 1.5 s after the first content | accepted, HTTP 200 | 1,062 | 0 |
| During streamed text before a tool call | SIGINT at the first content; no tool call had arrived | accepted, HTTP 200 | 868 | 0 |
| While a tool runs | SIGINT 4 s into `sleep 25`, after a turn with `reasoning_details` and a call | accepted, HTTP 200, on both builds | 935 | 0 |
| After two turns with `reasoning_details` | SIGINT 1.5 s after the first content of the third answer | accepted, HTTP 200 | 8,206 | 6,336 |
| After a tool loop with `reasoning_details` | SIGINT 1.5 s after the first content of the answer that followed two calls | accepted, HTTP 200 | 1,394 | 0 |

- No request returned an error, so no role-order, reasoning or signature rule applies on this route. uio renders the partial text as a `system` message, so the new `user` message never follows another `user` message.
- The appended requests repeated the interrupted request byte for byte, including every earlier `reasoning_details` entry, and added only the notice and the new message. The rebuilt requests dropped the `reasoning_details` from the first assistant message on.
- An interrupted tool run records no partial, and neither build recorded a `projection_reset` there.
- Requests of about 1,000 tokens read nothing, because the shared prefix was below a cache minimum. The free route does report cache reads (`prompt_tokens_details.cached_tokens`) once the prefix is longer, so the reasoning runs carried about 4,000 tokens of padding in their first prompt and about 3,000 in their second.
- The cache read did not tell the builds apart. With both paddings, the request after the interrupt read 6,336 of 8,206 tokens (77.2 percent) when appended and 6,336 of 8,366 (75.7 percent) when rebuilt; with only the first padding, 4,224 of 5,258 (80.3 percent) and 4,224 of 5,137 (82.2 percent). The rebuilt request differs from the first assistant message on, yet read as much, so the upstream evidently does not count replayed `reasoning_details` as prompt bytes. For this route the gain is the kept reasoning and the missing reset, not more cache reads.

## Gemini through the OpenAI-compatible endpoint

`captured-gemini` holds live streams of Google's OpenAI-compatible endpoint with `gemini-3.1-flash-lite` at effort low: `01.sse` is two parallel calls without an index and with a `stop` finish, the first carrying the thought signature in `extra_content`, and `02.sse` is a text answer whose signature arrives as a message field.

Checked on 2026-12-08 with live requests to `https://generativelanguage.googleapis.com/v1beta/openai` on the free tier, mostly with `gemini-3.1-flash-lite`, and with Google's [OpenAI compatibility](https://aistudio.google.com/docs/openai) page. The built-in `gemini` provider uses the [native API](../../docs/technical/provider-fact-review.md#gemini-through-the-native-api) instead.

- **Tool calls.** Each call arrives whole in one chunk, with its `id` and without `index`; parallel calls arrive in separate chunks. A turn with calls ends with `finish_reason: "stop"`, not `"tool_calls"`.
- **Thought signatures.** The first call of a turn carries `extra_content.google.thought_signature`, and a text answer carries one as a message field `extra_content` in its last chunk. A follow-up request with the signature succeeds. Without it the endpoint answers 400 `INVALID_ARGUMENT` "Function call is missing a thought_signature in functionCall parts". The value `skip_thought_signature_validator` in its place is accepted, which is how uio sends calls that another model made.
- **Usage.** Every chunk repeats the usage so far. `completion_tokens` leaves the thinking out, and no `completion_tokens_details` is sent; the thinking is `total_tokens - prompt_tokens - completion_tokens`, and the pricing page bills it as output. Cache reads are `prompt_tokens_details.cached_tokens`; the field is absent when nothing was read. A repeated request of 11,101 tokens read 8,166 from the cache.
- **Effort.** `reasoning_effort` maps to Gemini's thinking level. `gemini-3.1-flash-lite` accepted `none` and `minimal` (no thinking tokens) and `low`, `medium` and `high`, and refused `xhigh`. `gemini-4-hydrogen` refused `minimal` although the compatibility page maps it to `low`. `max` is refused everywhere.
- **Images and PDFs.** An image as an `image_url` data URL works. A PDF as a `file` part is refused with 400 "Invalid content part type: file"; the same PDF as an `image_url` data URL with `application/pdf` is read correctly.
- **Errors.** The compatible endpoint wraps its error in a list of one, `[{"error":{"code":503,"message":...,"status":"UNAVAILABLE"}}]`; `status` names the kind of error.
- **Structured output.** `response_format` with a strict `json_schema` returned a matching answer.
- **Model listing.** The compatible `/models` lists IDs without limits.

## Other fixtures

`fragments.sse` is synthetic. It exercises indexed fragmented tool calls, encrypted reasoning and an unlisted extra field. The live Qwen fixture covers the repeated finish reason in an empty final usage chunk. Endpoint-specific fields in replay are constrained by the configured allowlist.

`structured-output/nemotron` is a live OpenRouter `nvidia/nemotron-3-ultra-550b-a55b:free` `--schema` run that sends the schema in `response_format` ([provider fact review](../../docs/technical/provider-fact-review.md#structured-output-fields)). It has the request and the received stream. The working directory is replaced by `/workspace`.
