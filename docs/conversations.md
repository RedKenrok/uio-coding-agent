# Conversations

Every command in the same shell continues one conversation (including subshells and pipelines). A new terminal, tmux pane or SSH session starts its own. Set `UIO_SHELL_KEY` for custom integrations; run `uio doctor` if continuity looks wrong ([troubleshooting](troubleshooting.md)).

```sh
uio status
uio name investigation
uio list
uio history
uio clear
uio continue -
uio continue --last
```

- `name NAME` names or renames a conversation; `clear` attaches a new empty conversation without deleting the old one.
- `continue REF` attaches by exact name, full ID or unambiguous ID prefix (at least 6 characters; IDs beat names). `continue -` returns to the previous conversation; `continue --last` attaches the most recently active conversation in the current project.
- `list` marks the attached conversation with `*` and indents subagents under their parent. Add `--project` to show only conversations from the current Git worktree (or folder outside Git).
- `history` prints turns and tool blocks; `--reasoning` shows stored reasoning (enable OpenAI summaries with `uio settings set output.reasoning_summary true`); `--events` prints raw events and fork IDs (`--settings` expands the settings snapshot).

## Save or inspect the last answer

```sh
uio last > design.md
uio last -c investigation | pbcopy
uio history --runs
uio last --run RUN_ID
```

`uio last` prints the last successful answer (or compact JSON for `--schema`) without contacting a provider. If a newer run failed or is still running, uio warns on stderr first.

## See what is running

```sh
uio list --active
uio list --active --project --json
```

`list --active` takes a read-only snapshot of running primary and subagent runs, showing `OWNER` (`live` or `unknown`), `PHASE` (`provider`, `tool` or `unknown`) and `SETTLED` completed requests.

## Search past conversations

```sh
uio search '"rate limit" retry' --project
uio search --commands migrate
uio search -c investigation migrate
```

`search` finds conversations whose user messages, answers or conversation names match every word (case-insensitive) or quoted phrase, and shows the matching `event_id` so you can branch there with `uio fork --at EVENT_ID`. Use `--limit N` and `--after CURSOR` to page past 20 results, or `-c REF` to list every match inside one conversation in chronological order. `--commands` searches Bash commands instead; command output and `apply_patch` edits are never searched. Shared fork history appears once on the parent with forks listed below. Searching does not extend retention.

## Retry a prompt

```sh
uio retry
uio retry --repeat
```

`uio retry` resends the latest stored prompt with the exact same text, piped input, attachments and `--schema`. The earlier attempt stays in history. Without `--repeat`, retry only runs when the previous attempt stopped before running tools, subagents, checks or hooks; it keeps the stricter limits of the earlier run. It does not renew tools or network that a flag gave to the earlier run alone. See [retry](reference/commands.md#retry-details) for all flags.

Five ways to change course:

- `uio retry`: resend the same prompt, keeping history and files.
- `uio "..."`: continue with a new instruction.
- `uio fork --at EVENT_ID`: branch history at an earlier run without changing files.
- `uio undo`: restore files changed by a run without changing history.
- `uio rewind`: restore files and fork before that run in one step, keeping the parent branch intact.

## Check the status

```sh
uio status
```

```text
Conversation: (unnamed) (jnhpb4)
Directory: /Users/me/project
Model: chatgpt/gpt-6.3-astra, effort: provider default
Subagents: openai/gpt-6-sol, effort: low
Started with: --max-steps 20 --network
Context: ~16,769 of 272,000 tokens (6.2%)
Tokens: 208,725 input, 5,583 output
Last run: 33,298 input, 66 output
API-equivalent cost: ~$0.2769 (+ 6 unpriced)
Undo: run 402ptbsmrygc, 1 file
Instructions: AGENTS.md (unchanged)
Sandbox: on, network proxy
Cleanup: from 2027-01-23 19:37 (kept: attached to a running shell)
```

- **Subagents** and **Started with** show what earlier flags chose and the conversation still uses ([how long a flag counts](configuration.md#how-long-a-flag-counts)). Each line is left out when no flag did.
- **Context** estimates the input of the next request against the active window. uio [compacts](compaction.md) before the window is full.
- **Tokens** and the cost cover the whole conversation. `unpriced` counts the requests without a known price. The API-equivalent cost is what a subscription's requests would cost at the public API prices.
- **Undo** names the run that [`uio undo`](data-and-recovery.md#undo-the-file-changes-of-a-run) restores next. `needs --run and --force` means that its snapshots can include other work; `uio undo --dry-run` shows why.
- **Sandbox** gives the state and the network mode. `uio doctor` also lists the hidden and protected files.
- **Cleanup** is the first moment that automatic cleanup may remove the conversation, and what keeps it now. A new prompt moves the date ([data and recovery](data-and-recovery.md)).

## Check context usage

```sh
uio status --files --instructions
```

`status` estimates how much of the context window is filled by harness, project context, conversation text and command results. `--files` lists retained attachments; `--instructions` lists captured `AGENTS.md` files and skills. Use `uio compact` to summarise history or `uio clear` to start fresh ([status and context](reference/commands.md#status-and-context)).

## Branch, switch projects and compare models

```sh
uio fork alternative
uio fork earlier --at EVENT_ID
uio fork --here in-other-project
uio history --runs base alternative
```

The first message pins the conversation's working directory and project root. Running a prompt from another project exits 2 (`conversation.project_mismatch`) and points to `uio fork --here`, `uio clear` or `uio --new`. Choosing a conversation explicitly with `-c REF` or `--name` still runs in its pinned folder.

`fork` branches at the latest completed run (or `--at EVENT_ID`) and attaches the shell to the fork. The fork inherits the model choices and the [flags that started the conversation](configuration.md#how-long-a-flag-counts). `--here` moves the branch to the current folder, keeps only the model choices and appends a notice with the new project's instructions and sandbox rules on its first prompt. File snapshots before the fork stay with the parent. `history --runs REF...` aligns columns across forks so you can compare models, effort, steps, cache reads, cost and answers side by side.

## Parallel work and Git worktree recipe

Only one prompt can run per conversation at a time (a second exits 3 unless `--wait` is passed). Use separate names for parallel work:

```sh
uio --name lexer "investigate the lexer" &
uio --name parser "investigate the parser" &
wait
```

When two agents need to edit files in the same repository at the same time without overlapping snapshots or conflicting edits, give each one its own Git worktree with a short shell function:

```sh
uio_worktree() {
  local name="$1"; shift
  local dir="../${PWD##*/}-${name}"
  git worktree add -b "uio/${name}" "$dir" && (
    cd "$dir" && uio --name "$name" "$@"
  )
}

# Example: run two independent tasks in parallel worktrees
uio_worktree fix-auth "Fix the token refresh bug" &
uio_worktree add-docs "Update the API guide" &
wait
```

Each worktree counts as its own project, so its `uio undo` snapshots, file edits and Git branch stay completely separate.

## Prompt cache

```sh
uio status --requests
uio usage cache
```

uio keeps every request an exact extension of the previous one so providers reuse their prompt cache; forks reuse their parent's cache, and conversations in the same project share their opening project context. Switching tools off and on (`--tools=off`, `--tools`) keeps the cache. Changing model, provider or endpoint, compacting, or sending a new `--schema` starts a new cached prefix.

A provider keeps the prompt cached only for a limited time after the last request, by default 5 minutes on Anthropic and 30 minutes on the OpenAI API. The last line of each run shows when it ended, so you can judge whether the next prompt is likely to reuse the cache. Local servers such as `oiu` have rules of their own.

`uio status --requests [-c REF]` shows per-request input, cache read/write, read share, output tokens per second, cost and any miss reason (`first`, `rebuilt (CAUSE)`, `below_minimum`, `expired`, `schema`, `unexplained` or `unknown`). `uio usage cache` totals those reasons across all stored requests.

Continue with [data and recovery](data-and-recovery.md) for undo, retention and purging.

[User documentation](README.md) | [Implementation](technical/architecture.md)
