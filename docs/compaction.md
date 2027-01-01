# Compaction

When a long conversation approaches the model's context window, uio compacts it automatically so the run continues: the model writes a summary of earlier work, and the next request starts from that summary, your latest message and the latest two steps. Nothing is deleted from SQLite; `uio history` marks each compaction and `uio history --events` shows the summary.

```sh
uio compact                             # compact now while the prompt cache is still warm
uio compact "keep the migration notes"  # tell the summariser what to keep in more detail
```

```text
context 67% of 66k; compacted (summary 1.1k tokens, kept the last 2 steps)
188.0s 18:42 chatgpt/sol-6.1/high ↹12 ↑84k ↓4.2k ↻267k/76.2% ◕55.4%/66k
```

## What carries over

- **Your latest message verbatim**, with its text attachments, images and PDFs. Earlier messages' images and PDFs drop out.
- **The last two steps verbatim**, with their tool calls and results.
- **A summary of earlier history** recording task, rules, denials, completed work and open items, plus the shared **project context** so prompt caching still applies.
- **The state of [`bash_session`](reference/bash-tool.md#bash_session)**, when the run has one. uio tells the model the working directory and the names of the variables and functions, without their values.

A summary is written by the model and can lose fine detail from old tool output. Restate critical constraints in your latest prompt, or ask for a handoff note and start fresh with `uio clear`.

## Let the agent compact itself

An agent can replace its own history with a summary that it writes itself. uio does not tell the model about this. Mention it in your prompt or in `AGENTS.md` when you want it:

```text
When you finish a phase and its details no longer matter, run "uio agent compact" with a summary of what the rest of the task needs on stdin.
```

The next step then starts from that summary, your latest message and the step that ran the command. No summary request is sent, so it costs only the tokens of the summary. The next request does miss the prompt cache for the replaced part, so it pays off at the end of a phase, not after every step. The agent decides what the summary keeps, and uio checks only its size (at most 64 KiB). When the summary would not make the history smaller, uio leaves the history as it is and tells the model.

Subagents can compact their own history in the same way. The automatic compaction below stays active in both cases ([exact behaviour](reference/commands.md#invocation-constraints)).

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
