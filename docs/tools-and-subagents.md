# Tools and subagents

The agent works through Bash. Every command starts fresh in the pinned working directory with stdin from `/dev/null`, merged output streams, and the [shell sandbox](permissions.md#shell-sandbox) on by default.

```sh
uio --tools=off "explain this pasted code"
uio --max-steps 10 --max-tokens 20000 --timeout 120 "investigate this failure"
```

A prompt has no step, token or time limit by default: it runs until the model is done. `limits.max_steps`, `limits.max_tokens` and `limits.timeout_seconds` in the settings set a limit for every prompt, and the flags above set one for a [conversation or a single prompt](configuration.md#how-long-a-flag-counts). The value 0 means no limit, so `--max-steps 0` lifts a limit of the settings. Ctrl+C stops a run at any time. A single model request still ends when the provider sends nothing for 7 minutes, or only keepalive messages without output for 30 minutes.

Each command does have limits: a 300-second tool timeout and 8192 tokens of model-visible output per command (`tools.output_tokens`, keeping the first quarter and last three quarters around an omission marker). uio keeps at most 256 KiB of the output of a command in memory, and stores only what the model read. The hard command output cap is 16 MiB. Hitting a step, token, time or context limit stops cleanly with exit 4.

## When the model repeats itself

A model can get stuck in one response and write the same text again and again. The local server oiu notices this, stops the response and tells uio. uio then discards the response, tells the model what happened and asks again. No command of the discarded response runs.

- Text that you already saw stays on the screen as progress. It is never the answer, and the model does not get it back.
- `uio history` shows `[loop: the response repeated itself and was discarded]` in place of the text.
- The discarded tokens count toward `--max-tokens`, but the response does not count toward `--max-steps`.
- uio asks again once in a row, and at most three times in a run. After that, the run stops with exit 4 (`limit.loop`) and the message "the model repeated itself and was stopped". Another prompt or another model can help. A higher output limit does not.

## Which Bash runs

Commands run in the first `bash` on your `PATH`, whatever shell you use yourself. They do not load your shell profile, so your aliases and shell functions do not exist there. macOS comes with Bash 3.2, which lacks newer features such as associative arrays (`declare -A`) and `mapfile`. uio tells the model which version runs its commands. To give the model a newer version, install one and put its folder before `/bin` on your `PATH`. The standard setup of Homebrew does this for you:

```sh
brew install bash
```

With the sandbox on, commands must be able to read the folder of that `bash`. Homebrew's folder is readable. Add another folder to [`sandbox.read_paths`](permissions.md#loosening-sandbox-settings) if needed.

## Parallel commands and output minification

One Bash call can run up to `tools.max_parallel_commands` independent commands (default 8) at once; dependent steps stay chained with `&&`. Failing commands do not stop siblings, and results arrive early as each command finishes:

```text
> [1/2] go test ./...
> [2/2] golangci-lint run ./...
< [2/2] exit 0 (no output, 3.1s)
< [1/2] exit 1 (~610 tokens, 9.4s)
```

To save tokens across turns, `tools.minify_output` (default `auto`) compacts JSON, XML/HTML and whitespace on outputs of at least 1 KiB, and shortens strings, URLs and repeated log lines when output would otherwise be cut. File viewers (`cat`, `sed`, `grep`, `git diff`) and `verbatim: true` calls are never rewritten, and uio stores the output in the form that the model read ([details](reference/bash-tool.md#minified-output)):

```sh
uio settings set tools.minify_output lossless   # lossless transforms only
uio settings set tools.minify_output off        # no rewriting, cut only
```

### Whole output

When the model does not see all of a command's text output, uio keeps the whole output in a file until the run ends. The result names the file, so the model can search it instead of running the command again ([details](reference/bash-tool.md#whole-output)):

```text
[212 KiB omitted, about 60000 tokens; whole output until this run ends: $UIO_OUTPUT/3.txt]
```

### Keep state between commands

Every command starts in a fresh shell. With the tool `bash_session`, the model can run scripts that keep their variables, functions and working directory until the run ends. These scripts run one after another, in order. So it can load data once and look at it in steps ([details](reference/bash-tool.md#bash_session)). It is on by default. To turn it off:

```sh
uio settings set tools.bash_session false
```

### Images

When a command prints whole PNG, JPEG, GIF, WebP or PDF files (for example `cat screenshot.png` or `cat report.pdf`) and the model supports them (`image_input` or `pdf_input` = `"supported"`), uio attaches them to the tool result just like [attached images](input-output.md#images) and [PDFs](input-output.md#pdfs). Large images are shrunk to the model's `image_resize` rule ([details](reference/bash-tool.md#images)).

## Editing files

The model edits files with ordinary commands. The prompt explains two of them: `git apply` for several lines, which writes nothing unless every change fits, and `sed` for short replacements.

uio also has its own patch command, `apply_patch`, which is off by default. Turn it on with `uio settings set tools.apply_patch true`, or for one conversation with `--set tools.apply_patch=true` on its first prompt. The model then finds `apply_patch` on `PATH`, and the prompt explains it instead of `git apply` and `sed`. It accepts Codex patches, SEARCH/REPLACE blocks and unified diffs, applying changes only when every hunk matches uniquely so a failed patch never leaves a half-edited file. Claude models see SEARCH/REPLACE first and other models see Codex format first; override per model with `models."PROVIDER/MODEL".edit_format` ([apply_patch reference](reference/apply-patch.md)). It also makes parallel edits to one file safe, which `git apply` and `sed` do not. The setting does not limit what commands can change; see [permissions](permissions.md) for that. You can always run `uio apply_patch` yourself.

## Check commands after the model finishes

Configure commands that must pass after a primary run edits project files:

```toml
# .agents/uio.toml
[checks]
commands = ["make test", 'test -z "$(gofmt -l .)"']
attempts = 2
timeout_seconds = 600
```

Checks run in order from the project root inside the sandbox only when files changed; a failure returns its output to the model up to `checks.attempts` times before stopping with exit 7 (`check.failed`). Runs that stop at a step, token or context limit, or because the model repeated itself, run checks once as a report (keeping exit 4). Skip checks with `--set checks.commands=`: for the whole conversation on its first prompt, and once on a later one. Checks in `.agents/uio.toml` are listed in the [trust question](permissions.md).

## Hooks

Run formatters or notifications at two fixed moments:

```toml
# .agents/uio.toml
[hooks]
after_edit = ["./scripts/format-changed"]
after_run = ["./scripts/record-result"]
```

- `after_edit` runs once per batch of changed files after a final answer and before checks; its edits are included in `uio undo`, and a failure returns to the model up to `checks.attempts` times (exit 7, `hook.failed`).
- `after_run` runs once after a prompt finishes (except after interrupt, timeout or crash); failures warn on stderr without changing exit code.
- Each hook receives one JSON object on stdin (`version`, `event`, `run_id`, `conversation_id`, `project_root`, `paths`, `paths_truncated`, plus `status` and `cause` for `after_run`), with no prompt text or secrets.
- **User hooks** (in `~/.config/uio/config.toml` or `--set`) run outside the sandbox with your normal permissions. **Project hooks** (in `.agents/uio.toml`) run inside the sandbox (`after_run` read-only) and are skipped with a warning if the sandbox is off.
- Override empty with `--set hooks.after_edit=` or `--set hooks.after_run=`. Runs where hooks executed require `--repeat` on [`uio retry`](reference/commands.md#retry-details).

## Run without tools

`--tools=off` (or `tools.enabled = false`) revokes Bash while keeping the frozen tool definition so the [prompt cache](conversations.md#prompt-cache) stays warm. Any model call to Bash returns `not_run` ([exact text](reference/bash-tool.md#arguments)) and counts as a step. A conversation that starts without tools gets the instructions about them with the first prompt that allows them. Malformed Bash calls also return `not_run` with the expected shape so the model can retry.

On the first prompt, `--tools=off` counts for the whole conversation, and on a later prompt it counts once. `--tools` gives Bash back for one prompt, also when the settings disable it. A subagent gets no tools that its root run does not have ([how long a flag counts](configuration.md#how-long-a-flag-counts)).

## Delegate work

Primary agents can run subagents in parallel with `uio --name NAME "TASK"` (`&` and `wait`). Each subagent starts fresh with its own prompt, shares project files (use separate files or worktrees), and can never delegate further, grant trust or raise its parent's limits.

```sh
uio --subagent-effort low "delegate separate parser and lexer investigations"
uio --subagent-model openai/gpt-6-sol --subagent-effort low "start children with this pair"
```

A conversation keeps the subagent model and effort that a flag chose until another prompt changes them. Without such a flag, they follow the settings files. A flag of a subagent's own first prompt, such as `--max-steps`, also counts for its later prompts. The limits of the run that continues it still apply.

Defaults: at most 4 unfinished subagents (`subagents.max_count`) and a shared 2,000,000 billed-token pool (`subagents.max_tokens`, divided per child; see [settings reference](reference/settings.md#additional-setting-leaves)). Inspect a subagent from your shell with `-c PARENT/NAME` (or bare `NAME` when unique). While a subagent runs a command, your terminal status line shows the subagent's name and current command.

## Primary agent inspection

Inside a primary agent's Bash tool, `uio` allows read-only inspection of its own conversation and subagents:

```sh
uio list --active --name reviewer
uio history --runs
uio search "retry budget" --limit 5
uio last -c reviewer
uio usage
uio agent usage
uio agent checks --dry-run
uio agent diff
uio diff --all --stat
uio undo --dry-run -- README.md
```

Agents cannot switch conversations, inspect hidden files, write settings, or apply real restores. Subagents can only inspect themselves, with `uio agent usage`, `uio status`, `uio history`, `uio search` and `uio help`, and [compact their own history](compaction.md#let-the-agent-compact-itself) ([invocation constraints](reference/commands.md#invocation-constraints)). uio does not tell a subagent about these commands, so name them in the task when they are useful. Ctrl+C stops provider requests and tracked tool groups ([recovery](data-and-recovery.md)).

[User documentation](README.md) | [Implementation](technical/tools-and-supervision.md)
