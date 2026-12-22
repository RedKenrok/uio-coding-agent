# Anthropic fixture provenance

`captured` contains a live native `claude-sonnet-5-5` tool exchange. Adaptive thinking did not emit a thinking block on this simple task.

`captured-thinking` contains a separate live exchange at `max` effort, asking for a short mathematical proof and a `printf hello` call. Its completed first turn includes a signed thinking block. The second request replays that block and signature with the tool result, and the provider accepted the original.

Each directory contains the two sent request bodies, received SSE streams and frozen completed replay. Credentials and response headers are excluded. The capture supplied a deterministic benign tool result; the live workflow and subprocess tests separately exercise actual Bash execution.

Response, message and call IDs, cache keys and signatures are placeholders of the same length. The same ID has the same placeholder in every file. A signature is a run of `A`, so Anthropic would refuse it. Do the same with every new capture.

`signed-call.sse` and `signed-request.golden.json` are synthetic fixtures for deterministic adversarial parsing and request tests. Synthetic signatures prove local preservation and validation, not service acceptance.

## Interrupt fixtures

`interrupt-append` holds live `claude-sonnet-5-5` evidence that Anthropic Messages accepts a request appended to the live epoch after an interrupt ([provider fact review](../../docs/technical/provider-fact-review.md#responses-and-anthropic-messages-after-an-interrupt)). For each interrupt point, `NAME.next.request.json` is the request uio sent after the interrupted response and `NAME.next.sse` is the accepted answer with its usage. `fork` is the first request of a fork taken after the interrupt. The requests replay the signed thinking blocks of the earlier turns, and the partial notice is a user message between two other user messages. The working directory is replaced by `/workspace` and the account name by `user`.

Probed on 2026-12-07. A temporary build sent SIGINT to itself a set time after the first streamed bytes of the chosen kind, and then appended the next prompt to the live epoch. The runs used effort `medium` with tools on, in a scratch Git project whose `AGENTS.md` was padded to about 2,000 tokens so that the shared start passes every cache minimum. The table gives the input tokens read from the cache.

| Interrupt point | How the run was interrupted | Anthropic |
| --- | --- | --- |
| During streamed text of a final answer, after a turn with reasoning | SIGINT 1.5 s after the first text delta | accepted, 4,951 of 5,333 |
| During streamed text before a tool call | SIGINT at the first text delta; no call had arrived | accepted, 4,684 of 4,723 |
| While a tool runs | SIGINT 5 s after the first call item, with the command running | accepted, 4,679 of 4,878 |
| After two turns with reasoning | SIGINT 1.5 s after the first text delta of the third answer | accepted, 5,137 of 5,552 |
| After a tool loop | SIGINT 1.5 s after the first text delta of the answer that followed two calls | accepted, 5,033 of 6,359 |
| In a fork taken after the interrupt | `uio fork`, then one prompt in the fork | accepted, 4,951 of 5,311 |

Every request answered HTTP 200 with a completed response, and none returned a role-order or signature error.

## Structured output fixtures

`structured-output/sonnet` is a live `claude-sonnet-5-5` `--schema` run that sends the schema in `output_config.format` next to the effort ([provider fact review](../../docs/technical/provider-fact-review.md#structured-output-fields)). It has the request and the received stream. The working directory is replaced by `/workspace`.
