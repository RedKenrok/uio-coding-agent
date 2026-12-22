# Recommended implementation order

Start with the [user documentation](../README.md) for current behaviour. The plans below contain unfinished work.

## Goals

- **Fast shell invocation.** Start quickly and exit when a command finishes, keeping conversation history in local SQLite.
- **Stable prompt prefixes.** Keep JSON encoding (`SetEscapeHTML(false)` and key ordering) and replay segments stable so remote and local prompt caches stay warm.
- **Confined tool execution.** Run commands inside the macOS sandbox, hiding sensitive paths and enforcing network policy.
- **One platform, used fully.** Support macOS 26 and later on Apple silicon only. Use what the system offers, such as Seatbelt and the login Keychain, and ship one self-contained binary with clear privacy guarantees.

The feature plans propose interfaces, not current commands. The order keeps shared work together.

The product plans follow in recommended order. Open decisions are listed at the top of a plan.

1. [Release acceptance](release-acceptance.md): GitHub setup, CI, the first tagged releases through the release workflow, and clean-installation verification.

Completed work belongs in the [technical documentation](../technical/README.md), with measurements and their limitations in [performance evidence](../technical/performance/README.md). Remove completed steps from each plan; remove a finished plan and its references.

## Investigations

These end in measurements and a decision, not a feature. Each replaces itself with an implementation plan or is removed.

- [Longer prompt cache lifetimes](cache-lifetimes.md): pricing the real spread of pauses between prompts with the verified model in `tools/cachecost`, once uio has been used for real work.
