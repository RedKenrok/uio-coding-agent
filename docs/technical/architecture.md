# Architecture

A prompt is a disposable Go process over durable local state. The CLI parses input, probes shell ancestry and resolves routing. The packages below do the rest.

**Commands**
- `internal/app` is the composition root. One command table lists every command with its flags, arguments, help text, agent policy, setup step and handler. `internal/cli` parses the command line against that table. Each invocation probes the shell route, the data directory and signal handling once. Then dispatch checks the agent policy and runs the command's setup. Setup is settings and storage for most commands, read-only storage for `settings`, and nothing for help, version and doctor. Dispatch then calls a small handler. A handler only selects what the command acts on and calls a use case or a view.
- `internal/usecase` holds what a command does: send a prompt, compact, fork, delete, restore and clean up old conversations. Each use case takes an explicit `usecase.Dependencies` (store, settings, presentation, verified parent run, data directory, test pause, JSON flag) and an input struct or arguments, never the invocation state. Use cases share one lease helper. `internal/usecase` also decides what happens to work whose owner stopped (`recovery.go`: stale leases, the agent ancestry walk, the `not_run` or `unknown` result for unfinished tool calls).
- `internal/report` holds the read-only views (status, list, history and usage) and the table and label formatting that other commands share. Every command writes JSON or text through one `report.Reporter`.
- Every command attaches its exit code through `internal/exitcode`, which `app.Main` reads back.

**Configuration and models**
- Command-line choices reach configuration as typed overrides. `internal/config` applies them over environment variables and files. In `internal/config`, `Settings` is only the TOML schema, including the fields a `[models]` table can assert. `Loaded` wraps it with the per-source layers that decide whether a key is set and the origin of each value.
- One explicit table lists every scalar setting with its type, unit, bounds, choices and description. Validation, `uio settings`, the generated defaults table and the shell completions all read it. Provider and model record leaves are listed by reflection over their record types. `uio settings set`, `add`, `remove` and `unset` edit changed lines in place so comments and layout stay intact (falling back to a full encode for unsupported TOML layouts), under a lock with an atomic rename.
- `internal/models` holds everything uio knows about models:
  - The embedded records (`records.toml`, in the shape of the `[models]` settings table, checked against the record rules on first use).
  - How settings files and downloaded provider listings refine the records.
  - The resolution of a model and effort into a `models.RunPlan`.
  - Delegation defaults, replay fingerprints and cost estimates.
- `internal/models/listing` downloads, validates and stores the provider listings. It knows nothing about records.
- `models.Catalog` embeds `config.Loaded` and adds the resolved records, so a command holds one value for both. `config` never imports `models`. `models.Registry` adds record provenance and model-dependent choices to the settings registry.

**The run loop**
- `internal/core` coordinates admission, requests, tools and finalisation. It imports no SQL and no concrete providers. `core.Loop.Run` alternates a request step with a tool step. The request step is the projection, the token limit check, a request journal that records each physical attempt, and the durable turn.
- Turns, summaries and checkpoints all reach the provider through `Loop.send`. `Loop.send` checks the token limit, journals the attempts, bills failed attempts, records a failed request and prices a completed one. So an accounting fix happens once.
- The loop works against one `core.Repository` interface that the store implements in full, so the loop has no fallback paths for partial repositories. `core.Repository` is composed of smaller interfaces by concern, plus `Finish`:
  - `History` for projection, turns and epoch resets.
  - `Journal` for requests and attempts.
  - `ToolLedger` for supervised processes and their results.
  - `BudgetTree` for the child runs a root finalises.
- So a part such as the request journal, or a test double, can depend on one concern alone.
- Every repository call, tool launch and provider receives a `core.Run`. It holds only what is read after admission: identity, lease, the request in flight, epoch, cache key and policy, protocol and tool access. The model choice, limits, delegation policy, replay fingerprint and cache policy travel in a `core.Admission`.
- `usecase.newLoop` builds the loop of a prompt, a compaction and recovery from the admission and the model plan. The loop reads its step, token, output and command limits from one `core.LoopLimits`.
- Only run preparation in `internal/usecase`, message composition in `internal/prompt` and the store's admission read a `core.Admission`. A reset or compaction later in the run reads the replay contract from the run's current epoch instead.
- Summary generation goes through the loop's summary step, which applies the same attempt journaling and billed-token rules as other requests. `core` decides when to compact. `internal/compaction` builds the summary request, validates the model's answer with `internal/summary` and assembles the compacted start. The store only saves the result.
- The crash-boundary hook that tests use to stop a process at a named point is `core.PauseFunc`. The app passes it down to the store, the providers and the use cases.

**Storage and text**
- `internal/store` owns persistence and transactions and nothing else. It imports no configuration, discovery or provider package. It writes model-visible text only as it receives it. It renders that text into each protocol's request bytes through `projection.For` inside the transaction that reads the history, so the stored bytes always match it. It asks an injected process inspector whether a recorded owner still runs.
- `internal/store` stays one package, because snapshot bookkeeping, retention primitives and the run records share its transactions and private connection helpers. A split would have to export those internals.
- `internal/prompt` owns all model-visible harness text: the frozen system prompt and tool schema, the project context of the first message, change notices and request labels.
- Longer model-visible texts live in embedded `.txt` files next to the code that reads them (`internal/prompt`, `internal/summary` and `internal/compaction`). Such texts are the tool description, the summary format and the compaction headers. So a wording change shows as a plain text diff.
- `internal/retention` holds the cleanup policy over store primitives. The policy covers eligibility, what a shell attachment protects, removal order, batch limits, the automatic time budget and vacuum bounds. The store primitives recheck and delete under the write lock and know nothing of that policy.

**Requests and output**
- `internal/projection` owns immutable request segments behind one renderer per protocol (`projection.For`).
- `internal/provider` owns wire validation. Each adapter's `Next` receives a `core.Request` with the segments, the context estimate, the cache key and the attempt journal. So an adapter holds only its endpoint settings, and nothing reaches it through the context.
- `internal/output` owns terminal presentation. Every command writes stdout and stderr through one `output.Presentation` per invocation, which also owns the run's activity line and the renderer that streams its answer.
- `internal/textutil` holds the shared text filter, credential redaction and JSON encoding that storage, providers, tools and output all use.

**Small packages that stay separate**

A few small packages stay separate because of who imports them:
- `internal/exitcode` imports the store, so it cannot live in `core`. `report` imports it, so it cannot live in `usecase` either.
- `internal/baseurl` is shared by the configuration, the model records, the model listings and the provider transport.
- `internal/report` stays apart from `internal/app`, because the use cases write their output through its `Reporter`.
- `internal/retention` stays apart from `internal/usecase`. It is a self-contained cleanup policy with its own tests. It plans from one snapshot that the store rechecks under the write lock. Merging it would mean planning with a recheck per candidate, which costs more queries in the automatic pass and gains nothing but one package fewer.
- `internal/doctor` gathers the facts of `uio doctor` and only reads and probes. So `internal/app` keeps just the handler that prints its report.

## Follow one prompt

1. Parse arguments against the command table and resolve the shell or explicit conversation. Help, version and doctor need no settings or storage.
2. Load user settings, the selected project path and the [start values](requests-and-replay.md#start-values) of the conversation. On the first message, discover and capture the directory, instructions and skill metadata. Read bounded text input and verify trust.
3. Acquire the conversation lease, recover stale work, validate the model and limits, then atomically admit the run and user message.
4. Build the immutable projection, check the context window and token limit, record a request attempt before sending, then stream through the adapter.
5. Persist each completed assistant turn before authorising its tools. Persist each tool result before the next request.
6. Finalise missing results, append the terminal event, release the lease and print the answer. Bounded automatic retention follows completion.

```mermaid
flowchart LR
  CLI --> Routing --> Admission --> Projection --> Provider
  Provider --> DurableTurn --> Bash --> DurableResult --> Projection
  DurableTurn --> Finalizer --> Output
```

## Follow an interruption

Handled signals cancel provider I/O and supervised process groups. SIGKILL can leave behind an admitted run, an ambiguous billing attempt and running tools. The next writer claims the stale lease, verifies process identities and makes sure tracked surviving processes have stopped, before it admits any new request. It supplies `not_run` for declarations without a durable start. It supplies `unknown` for starts without durable results. It records recovery and completion once. If it cannot verify identity or cleanup, it refuses continuation. This preserves history without repeating a possibly executed command or billed request. See [storage](storage.md) and [supervision](tools-and-supervision.md).

## The model in six sentences

1. You talk to the agent by running an ordinary command: `uio "..."`.
2. The shell session you type in decides which conversation receives that turn.
3. The process is disposable: it loads the conversation, runs the agent until it finishes, saves every event as it happens, and exits.
4. The conversation is an append-only event log in a local SQLite database.
5. Another terminal starts another conversation unless you explicitly continue an existing one.
6. A `uio` invoked by the agent's own Bash tool becomes a subagent with its own conversation, and the shell provides concurrency, redirection and orchestration. Subagents cannot start subagents of their own.

Everything below exists to protect those six sentences.

## Principles

**Continuation is implicit.** Normal use never mentions a session, ID or name.

**Process lifetime and conversation lifetime are independent.** A process lives for seconds. A conversation lives for months.

**No daemon.** After a command finishes, `ps` shows no `uio` process. uio has no persistent listening socket, background service or supervisor. Short-lived internal helpers may exist only while a run or tool is active or being cleaned up. This stays a hard constraint unless measurements prove the experience impossible without one.

**History is append-only.** Ordinary operation never edits or deletes an event. Corrections, recoveries and cancellations are new events. Only storage management removes data: `delete`, and `cleanup`, which also runs automatically after prompts. Both remove whole conversations, never individual events.

**Replay has an explicit compatibility boundary.** Within a projection epoch, previously transmitted semantic request segments are immutable. A change of provider, model, endpoint or renderer version starts a recorded new epoch. So does a recovery that requires restructuring. Events remain append-only across every epoch ([request replay](requests-and-replay.md)). uio stores the rendered segments instead of rendering them from events for each request, so identical bytes do not depend on a renderer staying deterministic across builds. Only the latest epoch of a conversation, and an epoch that a fork inherits, keeps them ([storage](storage.md#store-invariants)).

**The shell is the orchestration layer.** Pipes, `&`, `wait`, redirection and scripts replace bespoke features. A new command or flag has to show that the shell cannot already express it.

**Startup overhead is a product feature.** The local work between `execve(uio)` and the model request leaving the machine must stay negligible next to network latency.

## Shell identity

The conversation key for normal use is the identity of the interactive shell session that `uio` runs under.

### Rule

uio walks the process ancestry from its parent upward, staying inside its own POSIX session (`getsid`). The shell identity is the **outermost** process in that chain whose executable is a known shell (`zsh`, `bash`, `fish`, `sh`, `ash`, `busybox`, `dash`, `ksh`, `mksh`, `nu`, `csh`, `tcsh`, `pwsh`, `elvish`, `xonsh`). An ancestor that cannot be inspected because it is gone or belongs to another user that `/proc` hides (`hidepid=1` or `2`, which give `EACCES` or `ENOENT`) ends the walk. The user's own shell and every uio run sit below such a process, so the walk has already passed them. The nested agent check walks the same way. The key is `boot_identity:pid:start_time`. The OS supplies the boot identity and the start time, to defeat PID reuse across boots. The executable name identifies shell candidates but is not part of the key, so replacing a shell with `exec` preserves continuity.

Why outermost in the session rather than nearest:

- Shells fork subshells for `$(...)`, `( ... )`, pipelines and some background jobs. A nearest-shell rule would see a short-lived subshell and start a new conversation every time. So `result=$(uio "...")` would silently lose context. All of those subshells sit inside the interactive shell, so outermost-in-session gives the same answer for all of them.
- Terminal emulators may launch the shell through a wrapper such as `login`, so "the session leader" alone is not reliably the shell.
- A new terminal window, tab, tmux pane or SSH login is a new session, so it gets a new conversation, as intended.

Consequences, accepted deliberately:

- Typing `bash` inside a zsh tab stays in the same session, so it continues the same conversation.
- A script run from the terminal joins the terminal's conversation. Scripts that should be isolated use `--new` or `-c REF` ([output](terminal-output.md)).
- `exec zsh` keeps the PID and start time, so it keeps the conversation.

### Resolution order

uio chooses the routing candidate at startup. It validates nested candidates after it opens the database, before attachments or provider access:

1. Suspected nested invocation ([delegation](tools-and-supervision.md)): `UIO_PARENT` is set, or an ancestor carries the name `uio`, `uio-*` or the name of this executable. After opening the DB, uio looks for an unfinished run or an authorised tool supervisor among the ancestors, by PID and start time, and validates the parent metadata. Shell attachments are never read or written for nested routes. uio refuses unverifiable nesting only when `UIO_PARENT` claimed it. A name alone that matches no run belongs to a person, such as an editor that `uio --edit` started or a script named `uio-wrapper`, so the invocation continues as theirs. `--edit` also removes `UIO_PARENT` from the editor's environment.
2. `-c/--conversation` or `UIO_CONVERSATION`: use that conversation. Do not touch attachments.
3. `--name NAME`: use the live conversation with that name, or create one with that name. Do not touch attachments. For a subagent, names are scoped to its parent conversation ([delegation](tools-and-supervision.md)).
4. `--new`: create an unattached conversation.
5. `UIO_SHELL_KEY` set: use its value verbatim as the routing key. The key is the identity, so the attachment records no owner process. Integrations often start each invocation in its own short-lived `sh -c`, and that shell's exit must not end the attachment. Cleanup keeps the current and the previous conversation of the key, as it does for a live shell, and removes older attachment rows. `uio doctor` still names the shell the walk found. This is the escape hatch for unusual environments (an editor that wants one conversation per buffer, a terminal that does not create sessions).
6. The ancestry rule above.
7. No shell found (cron, CI, a process with no session shell): create an unattached conversation for this invocation. With `-v`, say why continuation was unavailable.

The fallback always favours isolation. Attaching unrelated commands to one conversation is worse than losing continuity.

### Process inspection

`unix.SysctlKinfoProc("kern.proc.pid", pid)` (`sysctl` with `KERN_PROC_PID`, through `golang.org/x/sys/unix`) returns parent PID, start time and command name in one call per ancestor. `unix.Getsid` gives the session, and `kern.bootsessionuuid` gives the boot identity. uio never spawns `ps`.

The ancestry rule has been exercised in Terminal.app, iTerm2, tmux, VS Code and SSH. Substitutions, pipelines, scripts, nested Bash and shell replacement retain the outer shell key. An invocation in a separate POSIX session without a shell uses the isolated fallback. Integrations can set `UIO_SHELL_KEY` explicitly. The compiled-binary tests `TestShellIdentity`, `TestTmuxIdentity` and `TestSSHIdentity` in `e2e/shell_test.go` keep these routing forms covered. Each skips when zsh, tmux or sshd is unavailable.

## Shell attachments

Routing from a shell to a conversation is an append-only log, in the same spirit as the event log. Each row says "from this moment, shell key K is attached to conversation C", and carries an increasing sequence number. The shell's current conversation is the conversation in the row with the highest sequence number for its key. Rows are never updated.

- `uio "..."` from a shell with no attachment row creates a conversation and appends the first row, in one transaction.
- `uio clear` creates a new, empty conversation and appends a row pointing at it, in one transaction. The previous conversation is untouched. The shell is immediately on the fresh one: `status` shows it, and `name` can name it before any prompt is sent.
- `uio continue REF` appends a row pointing at REF. Several shells may be attached to the same conversation. The run lease ([leases](storage.md)) prevents simultaneous runs.
- `uio continue -` appends a row pointing at the conversation of the previous row, like `cd -`. This makes an accidental `clear` a one-command undo.
- `uio fork` creates the branch and appends a row pointing at it, in one transaction.

There is no fallback. Resolution looks only at rows for the exact shell key and never at "the most recently active conversation", so an older conversation cannot come back by accident. Empty conversations created by `clear` and never used cost one small row. Cleanup removes them ([retention](storage.md)).

**Invariant:** a run resolves its conversation once, at startup, and holds that ID for its whole life. Attaching the shell elsewhere from another terminal while a run is in progress cannot redirect that run's events.

For shell prompt status without spawning a subprocess on every prompt redraw, `Store.SyncPromptCache` writes each attached shell's current label (conversation name or short ID) atomically to `<data directory>/prompts/pid-<pid>.txt` with mode `0600`, and removes files for detached or exited shells. The `uio_prompt` helper generated by `uio init` reads that file directly in the shell, falling back to the hidden `__prompt` subcommand only when `UIO_SHELL_KEY` overrides the shell identity.

[Technical index](README.md) | [User documentation](../README.md)
