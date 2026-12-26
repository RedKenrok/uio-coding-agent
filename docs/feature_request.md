# Feature requests and open ideas

The requests describe proposed behaviour, not implemented features. The [documentation index](README.md) describes the current app. The [plan index](plans/README.md) lists the recommended implementation order of processed feature requests; individual plans contain implementation steps, open decisions and acceptance criteria.

## Open ideas

These ideas need a concrete use case or a design decision before they become plans.

### Conversations and context

- **Conversation handover.** Produce a concise brief for a new conversation or another developer. Decide what to include about unfinished work, decisions and changed files without sharing private tool output.
- **Named checkpoints.** Give a conversation boundary and its file state a name. Decide how names interact with forks, retention and changes outside uio. A conversation fork alone does not restore files.
- **Bookmarks.** Mark individual answers or decisions for later retrieval without creating a fork. Decide whether search should include bookmark labels.
- **Archive.** Hide completed conversations from normal lists without deleting them. Define whether archived work remains searchable and how cleanup treats it.
- **Persistent project memory.** Let users explicitly save selected facts across conversations. Decide where to keep them, how to review or forget them and how they differ from `AGENTS.md`. Do not learn automatically from every conversation.

### Inputs and documentation

- **Directory attachments.** Include selected files using patterns, exclusions and a total size limit. Decide how to preview the selection and handle hidden files, ignored files and links before sending anything.
- **Offline documentation search.** Search locally available dependency documentation without opening the network. Determine whether existing package tools and a skill already cover this need.

### Providers and cost

- **Local model profiles.** Name a combination of provider, model, effort and limits. Decide how a profile interacts with conversation settings and the prompt cache.
- **Automatic provider fallback.** Allow an explicit fallback after availability failures. Require prior consent for each destination that can receive history and attachments. Account for different capabilities, prices and duplicate requests.
- **Prompt cache inspection.** Explain which parts of the next request are likely to reuse the cache. Distinguish local evidence from provider cache state that uio cannot observe. `uio usage cache` already describes past requests.

### A Bash session that keeps its state

Each Bash command starts a fresh shell, so its variables, functions and working directory are gone in the next one. The model must write a result to a file or compute it again. With a session, it could load data once, look at a small part and decide the next step, while the full data stays out of the context.

The session could be a command on `PATH`, like `apply_patch`, so the Bash tool and the prompt cache stay unchanged:

```sh
bash_session <<'EOF'
files=$(rg -l 'retryPolicy' internal)
wc -l <<<"$files"
EOF
```

A later `bash_session` could then use `files`. There are two ways to build it:

- **Saved state.** Each call starts a new Bash, restores the variables, functions and working directory from a file, runs the script and saves them again. No process stays alive, so timeouts, output limits and the sandbox work as they do now. A prototype worked with the Bash 3.2 of macOS and with Bash 5.3. A call took under 20 ms with little state, and up to 70 ms with a variable of 1 MB. Open files and background jobs are not kept. A script that is killed, or that sets its own `EXIT` trap, does not save its changes.
- **A live process.** One Bash stays open until the run ends and keeps everything. Design it together with [background processes](#background-processes-during-a-run), because supervision ends each process group with its command.

Saved state is the simpler first candidate. OpenCode [reports](https://anoma.ly/notes/codemode/) 15 to 20% fewer input tokens from keeping values between scripts, but in JavaScript and by its own measurement. Whether large models gain the same from Bash is unknown, so compare both arms with `tools/eval` on several model sizes. First add tasks that need the same data in several steps.

Decide what happens when two sessions run at the same time, how large the state may grow, whether it may last beyond the run, how secrets in variables are protected, and whether each subagent gets its own session.

## Deferred

These ideas are not prioritised. Each one keeps its open questions until it is picked up again.

### Isolated workspaces

Use external Git worktrees and separate conversations today. Consider connecting `uio fork` to a new worktree only if manual setup proves awkward. A design must say which uncommitted changes to copy, how to handle the pinned directory and who owns cleanup. Never delete a worktree with unsaved changes as part of conversation cleanup.

### Read-only review mode

A prompt mode where the agent can read and run commands but cannot change the project. `Policy.ReadOnly()` in `internal/sandbox/sandbox.go` already exists for hooks. Deferred until it is clear that every command path, including subagents, checks and Git, can be held to it. A promise the sandbox cannot keep is worse than `--no-tools`.

### Sandbox exceptions and a command classifier

A command that needs more access than the sandbox gives fails today. The user can only loosen the settings for a whole run or conversation. An exception would let the model ask to run one command with more access, such as `git push`. The user approves it on the terminal. A classifier, a second model that judges an action before it runs, could later be an optional reviewer when nobody is there to answer.

A classifier cannot replace the sandbox. It guesses, while the operating system enforces. Anthropic [reported in March 2026](https://www.anthropic.com/engineering/claude-code-auto-mode) that its classifier missed 17% of 52 real overeager actions and 5.7% of synthetic data theft attempts. Codex keeps its sandbox and mainly uses [a reviewer model](https://developers.openai.com/codex/sandboxing/auto-review) for requests to cross that limit. A classifier also adds delay and tokens to each check, and needs a suitable model for every provider, including local ones.

Deferred because uio has no approval requests for a classifier to review, and it is unknown how often the sandbox blocks real work. Measure that first. If it is common, design the exception with human approval before adding a classifier. Decide what happens without a terminal, how long an approval lasts and whether subagents may ask. A classifier could also check commands that run with `--network=on` or without the sandbox, where `uio undo` cannot reverse data sent out or changes to a remote system. Narrow access through `proxy` and `sandbox.allowed_domains` remains the first defence there.

### Resource limits for commands

A sandboxed command can use all memory and start processes until the user's own limit. Only its time and output are bounded. macOS has limits per process and per user, not per group. Deferred until a runaway command proves to be a real problem. Decide which limits still allow large builds.

### Conversation export and import

`uio export REF > FILE` and `uio import < FILE` would move a conversation between machines or attach it to a bug report, optionally without tool output. Event keys are already globally unique and a copied conversation replays unchanged. Deferred because the export becomes a file format that later versions must keep reading; decide its scope and redaction first.

### Binary patch export

`uio diff` shows a binary change as "Binary files differ", and `git apply` cannot use it. A `--binary` option could write Git's binary patch with full object IDs, with a size limit and a refusal before writing when a selected change cannot be represented, such as a permission-only change.

### Background processes during a run

Every Bash command ends its process group, so a dev server started in one step is gone in the next. Today a single command can start a server, wait, test and stop it. A process that leaves its group with `setsid` survives, because macOS cannot hand such a process to the supervisor; that is a known gap, not a mechanism to rely on. The lightest design keeps the existing Bash tool: a field such as `background: true` that keeps a command's group alive until the run ends and writes its output to a file in the private temporary folder for `tail`. It changes the tool definition once, so pair it with another renderer epoch.

### Enterprise sign-in

AWS Bedrock, Google Vertex and Azure OpenAI need their own signing; plan a sign-in hook in `internal/provider/transport` once a real account is available to test against.

### Plain-text summary fallback

When a compaction summary fails validation twice, the run stops with a context limit. Accepting a plain-text summary, marked as less reliable, would keep small local models going. Decide after the evaluation suite shows how often it happens once summaries use structured output.

### A `view_file` command

A built-in command next to `apply_patch` that prints a file or a range with line numbers, the total line count and a note when more lines follow, and refuses binary files. Models already read with `cat -n`, `nl -ba`, `sed -n` and `rg -n`. Decide after the evaluation suite counts re-reads before an edit and patches that fail on a pasted gutter; a line of guidance may be enough.

### Answer freshness in `uio last`

`uio last` prints the last successful answer and warns only on stderr when a newer prompt failed. A field such as `has_newer_prompt` would let a JSON reader see that. Scripts can use `uio last --run RUN_ID` with the run ID from the prompt's own result today.

### Monetary budgets

A per-run `--max-cost` could stop new requests once estimated spend reaches a chosen amount. This is not a simple conversion from the existing token limit. Some providers omit prices or cache counters. Subscription estimates do not represent actual charges. Concurrent subagents and retries may spend money before a request settles.

Decide whether an estimated stop is useful, when to refuse unpriced models and how to reserve spend across concurrent requests. Daily or monthly limits also need a shared accounting period and rules for missing usage. Keep token limits for now. See [provider accounting](technical/providers-and-accounting.md).

### Web search as a command

The model can search the web with a `web_search` command, built into uio like `apply_patch`. Bash commands of a run find it on `PATH`, and the first message names it among the available commands:

```sh
web_search "go sqlite3 fts5 build tag"
web_search --limit 5 "golangci-lint unused receiver"
```

It prints one result per block: title, URL and a short excerpt, as text the model reads like any other command output. `uio web_search QUERY` runs it by hand.

Why a command and not a tool the provider declares: Anthropic and OpenAI both document a built-in web search tool, but it goes into the request's tool list, which is at the start of every request. Turning it on or off would discard the [prompt cache](conversations.md#prompt-cache), and it would only work for those providers. As a command, the tool list stays the same, every provider can use it, and the model calls it the way it calls everything else.

How it could work: the sandbox has no network, so the command hands the query to the run outside the sandbox, the way a `uio` command a model runs is handed over today. The run then searches with one of these, which is an open question:

- a separate, small request to the conversation's provider with the provider's own search tool turned on, which needs no other account but only works on providers that offer search;
- a search API with its own key, such as a configured search provider, which works with every model, including local ones.

Open questions:

- **Is it on by default?** A query leaves the machine even when `sandbox.network` is `off`. A repository's text can steer the model into putting project content in a query. One answer: the command follows `sandbox.network`, so it works with `proxy` and `on`, and a setting such as `tools.web_search` can turn it on separately.
- **Cost.** Each search costs extra on top of tokens. It should count against the run's token budget and show in `uio usage`.
- **Reading a page.** Whether a companion `web_fetch URL` command should return a page as text, since the sandbox's network proxy only allows package registries by default.
- **Subagents.** Whether subagents may search, and whether searches share one limit per run.

## Not implemented on purpose

Keep uio a short-lived shell command. Prefer existing tools and user-defined workflows when they can do the job without special access to uio's state.

| Feature | What to use instead |
| --- | --- |
| Full-screen interactive interface | Run commands in the existing terminal. |
| Built-in terminal multiplexer | Use terminal tabs, panes or tools such as tmux. |
| Interactive conversation picker | Pipe conversation lists into a selector such as `fzf`. |
| Built-in Git commit and pull request commands | Use Git, `gh` or a project skill. |
| Built-in plan mode | Define a planning skill or ask for a plan in a prompt. |
| Dedicated code review command | Describe the review in a prompt or skill. |
| Dedicated translation, explanation or documentation commands | Use prompts or reusable skills. |
| Built-in task board | Keep tasks in Markdown or an issue tracker. |
| Agent marketplace | Choose and inspect skills directly rather than adding a distribution and trust system. |
| Built-in scheduler | Use the operating system's scheduler. |
| General-purpose plugin framework | Compose shell commands, skills and structured output. |
| Automatic commits after every change | Use snapshots for recovery and choose when to commit with Git. |
| Fallback to `CLAUDE.md` when no `AGENTS.md` exists | A repository without `AGENTS.md` may leave it out on purpose. Link or copy the file when it should apply. |
| Protecting named conversations from automatic cleanup | Names do not change retention. Raise `retention.inactive_days` to keep conversations longer. |
| MCP client | Use command-line tools and skills. |
| Agent Client Protocol (ACP) server | Use `--json-stream`, or a separate adapter built on it. |
| Built-in web browser | Use command-line tools, or a skill that drives one. |
| A signal that the answer is a question | The answer itself is the question. Reply with another `uio` prompt. |
| JSON report from `apply_patch` | Read `git status` or `uio diff --json`. |
| Syntax highlighting of code blocks | Keep rendering simple. Pipe `uio last` into a highlighter. |
| Refreshing model records from a remote catalogue | Provider listings are refreshed already, and only meta providers such as OpenRouter publish prices. Use `extends` for a new model. |
| New conversations by default in scripts | Pass `--new` or `--name`. The project guard stops the dangerous case. |
| Automatic learning from every conversation | Save useful facts explicitly. Avoid carrying private data or mistaken assumptions into unrelated work. |
