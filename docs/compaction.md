# Compaction

When a long conversation approaches the model's context window, uio compacts it automatically so the run continues: the model writes a summary of earlier work, and the next request starts from that summary, your latest message and the latest two steps. Nothing is deleted from SQLite; `uio history` marks each compaction and `uio history --events` shows the summary.

```sh
uio compact                             # compact now while the prompt cache is still warm
uio compact "keep the migration notes"  # tell the summariser what to keep in more detail
```

```text
context 67% of 66k; compacted (summary 1.1k tokens, kept the last 2 steps)
188.0s chatgpt/sol-6.1/high ↹12 ↑84k ↓4.2k ↻267k/76.2% ◕55.4%/66k
```

## What carries over

- **Your latest message verbatim**, with its text attachments, images and PDFs. Earlier messages' images and PDFs drop out.
- **The last two steps verbatim**, with their tool calls and results.
- **A summary of earlier history** recording task, rules, denials, completed work and open items, plus the shared **project context** so prompt caching still applies.

A summary is written by the model and can lose fine detail from old tool output. Restate critical constraints in your latest prompt, or ask for a handoff note and start fresh with `uio clear`.

## Provider compaction

Models whose record sets `compaction = "native"` (the built-in `openai` and `anthropic` records) ask the provider for a native compaction block in one request instead of writing uio's own summary ([settings reference](reference/settings.md#additional-setting-leaves)):

- **Anthropic** returns a readable signed summary.
- **OpenAI** returns an encrypted item usable only by that model; switching to another model first runs one extra `switch` compaction to produce a readable summary.
- If a provider refuses its own compaction later, uio falls back cleanly (marking `rebuilt (rejected_checkpoint)` in `uio status --requests`) and uses uio's own summary if needed.

## When it happens

uio compacts automatically when estimated input passes 85% of the active window, or when the next step and summary would not both fit, or once on a provider "too long" error. The first message of a conversation is sent as it is when it fits, because there is no history to summarise yet. When uio does not know the model's window, the notice marks it as `assumed` ([assumed windows](providers-models.md)). The active window is the smaller of the model's context window and `limits.max_context_tokens` (272,000 by default; Claude Haiku 5.5 caps at 100,000 via `long_context_cap`):

```sh
uio settings set limits.max_context_tokens 1050000
uio settings set 'models."chatgpt/gpt-6.1-sol".context_window' 200000
```

Compaction requests count toward `--max-tokens`, cost and `uio usage`. If a run cannot free enough room (for example the latest message alone exceeds half the window, or four compactions already ran), it stops with exit 4 (`limit.context`). Subagents compact independently.

Run `uio compact` before stepping away so the summary reads from the warm prompt cache instead of resending full uncached history later; it accepts an optional focus note, `-c` and `--json`, and is refused inside agent runs ([exact options](reference/commands.md#compact-details)).

[User documentation](README.md) | [Implementation](technical/compaction.md)
