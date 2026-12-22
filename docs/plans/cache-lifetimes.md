# Investigate longer prompt cache lifetimes

Status: investigation. The result decides whether uio chooses cache lifetimes by itself; no implementation is planned until it is in.

## Question

A provider keeps a prompt prefix cached only for a while: 5 minutes on Anthropic by default, 30 minutes on the OpenAI API. Requests within one run are seconds apart and read the cache, but the pause between two prompts is the user's reading and thinking time, often longer. The first request after such a pause pays full price for the whole history. Would a longer lifetime lower what conversations cost overall, and can uio choose it without the user configuring anything?

## What is known

- `Cache.TTL` (`""`, `5m` or `1h`) is an internal field (`toml:"-"`, not yet exposed as a user setting) that sets the lifetime on Anthropic and on Chat endpoints that take `cache_control` (`internal/models/plan.go`). It applies to every cache breakpoint of every request. uio places a breakpoint on the shared project context and one at the end of the request. uio sends no lifetime to OpenAI.
- The break-even model in `tools/cachecost` matched live conversations on Anthropic and OpenAI within 2% ([prompt cache lifetimes](../technical/performance/findings.md#prompt-cache-lifetimes)). The endpoint facts are in the [provider fact review](../technical/provider-fact-review.md#prompt-cache-lifetimes).
- On Anthropic, 1 hour everywhere is 44 to 57% cheaper at pauses from 10 minutes to an hour. It costs 14 to 19% more when every pause is shorter than 5 minutes, and 40 to 46% more when every pause is longer than an hour. A one-hour breakpoint only before the new prompt is never clearly better than 1 hour everywhere.
- On OpenAI, 12 hours (`prompt_cache_options.ttl`, on the Responses API only) costs 38 to 48% more when every pause is shorter than 30 minutes and saves 55 to 63% from 40 minutes. Chat Completions accepts only 30 minutes, and OpenRouter bills a 12-hour request at the 30-minute price.
- No policy meets the decision rule on the model alone; the answer depends on how real pauses are spread.
- A longer lifetime only for the last request of each turn cannot work. uio does not know a request is the last one until its answer arrives, and the cache entry is written from the request's input before that. On Anthropic a one-hour breakpoint that misses after five-minute entries also rewrites everything after the last one-hour entry at the one-hour price, so the turn would be paid twice.
- The ChatGPT subscription endpoint refuses `prompt_cache_options` with any lifetime and reports no cache writes ([findings](../technical/performance/findings.md#prompt-cache-lifetimes)), so a lifetime policy only concerns Anthropic, Chat endpoints with `cache_control` and the OpenAI Responses API.

## Experiments

1. **Real pauses.** Once uio has been used for real work, read how pauses between prompts are spread. `uio usage` totals the `expired` misses, and the run start times in `uio history --json` give the pauses. Price that spread with `tools/cachecost`: one run per pause, weighted by how often it occurs.
2. **A lifetime chosen per prompt.** Add a policy to `tools/cachecost` that sends the longer lifetime for a whole prompt when the conversation's recent pauses were longer than the default lifetime, and the default otherwise. It needs no knowledge of which request ends a turn. Price it on the same real spread, in the order the pauses occurred, against the default and the longer lifetime everywhere, and also with a few pause counts and thresholds, such as the last pause or the median of the last three.

## Decision rule

Adopt a policy as the default only if it costs less in total than today's default in the break-even model at pauses of 10 minutes or more, and never more for conversations whose prompts follow within the default lifetime. If no policy wins on every provider, keep per-provider defaults, expose `cache.ttl` as a user setting, and document when it is worth setting by hand. For OpenAI, that first needs `cache.ttl = "12h"` sent as `prompt_cache_options.ttl` on the Responses API. Record the results in the [findings](../technical/performance/findings.md), and replace this plan with an implementation plan or remove it.

## Acceptance

The priced spread of real pauses is in the findings, with their models and dates, and the decision is recorded.
