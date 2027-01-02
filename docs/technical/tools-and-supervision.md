# Tools and supervision

The shell is how the agent runs commands and delegates work. Supervision protects the lifecycle of each supported process. Durable identities (records that name a process exactly) stop recovery from sending a signal to a reused PID (process ID).

## Subagents

The primary agent uses the same CLI to start subagents. Its Bash tool can run `uio "investigate the lexer"`. To run subagents in parallel, the agent starts each one with `&` and then calls `wait`.

There is exactly one level of subagents. The primary agent may start subagents. A human, a script or CI starts the primary agent. A subagent may not start subagents of its own. This limits the depth. Depth alone does not limit the cost, so two more limits apply: a shared token pool and a cap on unfinished children. Together they limit breadth, time and token use.

The Bash tool sets these environment variables for every command it runs:

```text
UIO_PARENT=<conversation id>:<run id>:<tool call id>
UIO_TOOLS=0 | 1
```

`UIO_PARENT` is only a routing hint. uio decides whether a primary agent or a subagent runs the command from the run record that the verified ancestry finds. So there is no role variable to trust or to forge.

A `uio` started from a primary agent's Bash tool:

- creates a new conversation with origin `subagent` and the parent links.
- **never reads or writes shell attachments**. So a subagent can never become the conversation that the human shell resumes, even when it outlives its parent.
- starts with only its own prompt, not the parent's history. The parent writes what the subagent needs into the prompt. This keeps the boundary real and keeps the subagent's knowledge inspectable.
- uses the subagent system prompt, which does not mention starting subagents.
- defaults to quiet stderr and final-answer-only stdout ([output](terminal-output.md)). So the parent's tool result contains the answer and no progress noise.
- prints `uio: conversation <id>` as its last stderr line. The parent can then follow up with `uio -c <id> "..."`. A follow-up is still a subagent run of the same conversation, not a new level.

Parallel subagents need separate conversations, because one conversation runs one prompt at a time. Each plain `uio "..."` from the Bash tool already creates a new conversation. The `--name` option also lets the primary agent follow up by name. Subagent names are scoped to the parent conversation. So two primary agents can both use the name `lexer` without a clash. The primary agent's initial context shows the pattern:

```bash
uio --name anne "..." & uio --name bea "..." & wait     # parallel
uio --name anne "follow-up question"                   # later, same subagent
```

If two prompts start with the same name at the same time, the second one fails with exit 3.

**Commands from a primary agent.** A `uio` that a primary agent's Bash tool starts may run prompts and read-only inspection. A prompt runs as a subagent, under the rules on this page. The [invocation constraints](../reference/commands.md#invocation-constraints) list the allowed and refused commands, the refusal message and the exit codes.

Read-only inspection stays inside the live primary family. That family is the primary agent's conversation and the subagent conversations it started, without deleted ones (`familyScope` in `internal/store/subagents.go`). `store.Scoped` resolves exact IDs, prefixes and names inside that family. The scope applies before the check for ambiguous prefixes. `Store.WalkInspection` starts from the authorised IDs. It follows only fork edges, and it sets an event boundary at each edge. A match names its visible holder. Project selection first intersects the permitted conversations, and then it matches. Command search first reduces each call to a closed vocabulary of operation labels, and then it matches. It skips patches and the assistant turn that requested the inspection. The model never receives saved command arguments through this search.

`uio agent usage` reads the ledger of the inspecting run and, for a primary agent, `childSpending` in one read transaction. Pending billing stays unknown. Child reservations count against the child pool only. `uio status` uses three inputs for its embedded context report: the committed projection, the last completed input count and `core.ContextEstimate`. The admitted window and the tokenizer travel in the stored turn settings. Check runners keep per-command counters in memory. They put the counters in the existing final event. They add no check output to history or replay.

Agent file reports use the verified parent conversation instead of the shell attachment. Before they read a patch or compare files, they check the project root and the hidden-file rules that were captured at admission. A nested preview uses the existing parent lease without acquiring a new one. It never writes a restore intent and never performs recovery. An overlap check reads only whether another run overlapped. It does not read the identity or the files of that run. The active run query restricts `root_run_id` to the verified run before it checks any process owners.

`uio help` shows the agent an overview of only these commands. `uio help COMMAND` shows the agent text of each command. That text is the `agentHelp` field beside the `agent` policy in `internal/app/table.go`. For a person, help and version open no storage. When `UIO_PARENT` is set, they first verify the parent run read-only, and so do refused commands. So the answer fits whoever asks. Help topics carry an `Agent` mark in `internal/app/topics.go`. An agent reads only the marked topics, which are `exit-codes` and `json`. A test scans every text that an agent reads, those topics included, for `uio WORD`. It fails when a text names a command that has no agent policy.

**Commands from a subagent.** A `uio` that a subagent's Bash tool starts may only inspect or [compact](compaction.md#compaction-the-agent-asks-for) the subagent's own conversation. The [invocation constraints](../reference/commands.md#invocation-constraints) list the allowed commands and give the refusal message. The message lands in the subagent's tool result.

Each row in `internal/app/table.go` has a separate `subagent` policy with its own `subagentHelp`. `authorize` applies only that policy once the parent run is verified, and a command without one is refused. So a new command stays closed to subagents until its row says otherwise. Subagents get no context about these commands: the system prompt does not mention them.

`Store.InspectionParent` replaces the verified parent with the subagent's own run, its admitted limits and its own conversation as the scope. So a subagent reaches neither its primary agent nor its siblings. If it could inspect them, it might coordinate with them when it should report back.

**Advice in errors.** Subagents cannot send prompts, so the primary agent reads every error of a prompt that an agent started. It usually sees the error as a failed subagent run. Lower packages return the cause only, as sentinel errors (fixed error values that callers compare against), such as `prompt.ErrFrozenTools`, `prompt.ErrSkillNotInCatalog` and `openaiauth.ErrNotSignedIn`. Then `dispatch` appends the remedy from one table in `internal/app/remedy.go`. A remedy is one of two kinds:
- a command for a person, such as `use uio clear to start a new conversation`;
- advice that an agent can follow, such as `this subagent cannot continue; start a new subagent with another --name`.

The advice texts live in `internal/usecase`. Notices written there choose their text directly from the verified parent. Examples are a full context window and a missing or different working directory.

Environment variables are hints, not authority. A model could run `env -u UIO_PARENT uio ...`. So uio checks the process ancestry instead:
- The ancestry walk identifies suspected nesting.
- The store validates the ancestors against active run identities (boot, PID, start time).
- Internal supervisor processes do not count towards the agent depth.
- One verified primary ancestor permits a budgeted child.
- A verified subagent ancestor makes uio apply the subagent policy to every command that opens storage, even without environment variables.
- Help without `UIO_PARENT` opens nothing and shows the human overview, because it acts on nothing.
- Missing metadata may be recovered from the verified run and tool records. If it cannot be recovered, uio refuses before any provider or tool access.
- uio never creates an unbudgeted nested conversation with unknown parentage.

The primary agent's initial context explains four things: how to run `uio` inside Bash; that subagents need their own context and cannot delegate further; how to run subagents in parallel; and the maximum concurrency. Without this text, the model would not use subagents.

A dedicated spawn tool is out of scope. It becomes a topic only when real use shows something that shell composition cannot express.

### Admission and token budget

uio admits each child in one transaction, which also records the child's run. That transaction does three things:
- It counts the unfinished children of the active root run.
- It gives the child a fixed token cap. The cap is stored as the child run's `token_limit` (`Store.childTokenLimit` in `internal/store/subagents.go`).
- It renders the child's user message after the cap is fixed. So the settings snapshot of the child records the cap. A follow-up's `token budget changed` notice compares caps, not the limits that the children asked for.

The [settings reference](../reference/settings.md#additional-setting-leaves) gives the defaults. It also gives the rule that computes the cap from what is left in the root run's `subagents.max_tokens` pool (see **Token limits** under [tools](#tools)).

The pool counts finished children as follows:
- The billed usage of a finished child comes from its rows of the request journal.
- A finished child whose usage is unknown counts its whole cap, because the cap is the most it was allowed to spend.
- A child's usage can still exceed its cap by the estimate error of one request, as **Token limits** explains. So the pool bounds the caps exactly, but it bounds the actual usage only approximately.
- A child that died keeps its place and its cap until recovery finishes its run. From then on it counts as finished.

This simple rule has a price. A cap is fixed when the child starts. A child cannot borrow tokens that a running sibling leaves unused. Tokens that a finished child did not bill only reach children that are admitted after it.

Children inherit the root deadline and the tool permission. They take their cap from the pool. They may lower these limits, but never raise them. A child also takes the `sandbox.*` values from the settings snapshot of the root run (`holdToRootSandbox` in `internal/app/storage.go`). `Loaded.ResolveSettings` applies them again after the child's [start values](requests-and-replay.md#start-values) and flags, so only a stricter `sandbox.network` remains. `usecase.RootRestrictions` then applies the tool access, steps and tokens of the root run. A follow-up uses the present root run, not the one that started the child. A prompt with `--new` opens the database before it loads its settings, so these limits hold for it too.

A full pool, or a pool with nothing left, refuses the child immediately with exit 4. This avoids a deadlock in which parent and child wait for each other. The refusal happens at admission, inside the transaction that would record the child. So a refused child leaves no run and no prompt message behind.

A child sends a request only while its root run is alive. `BeginRequestAttempt` checks this in the transaction that records the request. `watchRoot` (`internal/usecase/subagents.go`) cancels a running child via `procinfo.WatchExit` (`kqueue` `EVFILT_PROC`) when the root process exits, with a 500 ms store poll for store-level cancellation and a cached `procinfo.BootID()`. Run deadlines, command timeouts and `procinfo.AwaitGroupExit` measure intervals monotonically inside each process, and stored timestamps clamp negative elapsed durations to zero and future deadlines to the configured limit so wall-clock jumps neither end a live run early nor release a live lease. Follow-ups from a new primary run use the root budget of that run. User-facing conversation resolution (`resolve` in `internal/store/route.go`) also accepts `PARENT/NAME` and unique bare subagent names. uio refuses a nested run with missing parent or budget metadata before any network or tool access, so removing environment variables cannot produce an unbudgeted child. This protects the normal supported invocation paths. It does not protect against adversarial programs that detach or disguise their ancestry.

Subagents share the filesystem. The primary agent assigns disjoint editing areas or separate worktrees. It reviews the combined changes before it claims success. Conversation leases do not prevent conflicting file edits.

## Tools

The model receives the tools `bash` and [`bash_session`](#bash_session). There are no dedicated read, edit, write or spawn tools. The model reads and changes files through shell commands. It starts subagents through the same CLI. `bash` accepts these arguments:
- `commands`: a list of one to `tools.max_parallel_commands` commands.
- `timeout_seconds`: null uses the configured default timeout. A positive value replaces that timeout for each command of the call, also when it makes the timeout longer.

A run deadline, if one is set, still applies. The [Bash tool reference](../reference/bash-tool.md) has the exact schema and result format.

Each command runs as `bash -c <command>`. This is not a login shell. The `-l` option reads the shell profiles again on every call, which is slow and has side effects. It is also not needed, because the environment is already the user's: `uio` was started from the user's shell. The command:

- never gets the provider keys. `bash.Tool.KeyVariables` holds the `api_key_env` names of every configured provider. Without the sandbox, `Launch` removes these variables from the command's copy of uio's environment. A sandboxed command starts from the policy's short environment, which never had them. A `uio` that the command starts needs a key. It reaches the provider through [delegation](#shell-sandbox), with or without the sandbox. Without this rule, a model could print a key with `env` or send it elsewhere. A project script that needs a key can read it from a variable with another name.

- runs in the conversation's working directory ([captured context](requests-and-replay.md)), wherever the user's shell currently is. Each call is a fresh process, so `cd` and `export` do not carry over between calls. The tool description says so.
- has stdin connected to `/dev/null`, so it cannot read the caller's terminal through stdin. Programs that open `/dev/tty` are still possible. Deadlines stop them. EOF alone is not a universal guarantee that a command is noninteractive.
- has an environment that also sets `UIO_PARENT`, `UIO_TOOLS` and `UIO_EDIT_FORMAT`. The [uio and apply_patch links](#editing-with-apply_patch) come first on `PATH`. The environment also holds the variables that the [settings reference](../reference/settings.md#environment-variables) lists for Bash commands.
- runs in its own process group, managed by a short-lived supervisor (a helper process that watches the command).
  - Graceful cancellation and a timeout first terminate the tracked group and then kill it. The supervisor then reaps it (collects its exit status).
  - A parent-liveness pipe closes when the parent dies, also on SIGKILL. This makes the supervisor clean up.
  - The supervisor and group identities are durable before the command is released to run.
  - Recovery verifies those identities. It quiesces (stops) the surviving tracked processes before it continues.
  - A process that leaves the group with `setsid` outlives the run, because macOS cannot hand such a process to the supervisor. It keeps the sandbox it started in.
  - A supervisor that is itself killed with SIGKILL cannot clean up. Recovery then ends the group.
- has stdout and stderr merged, in order, into one capture. The model needs one ordered stream more than it needs two separate streams.
- has a timeout. The default is 300 seconds. The model can override it per call, for shorter or longer commands.

The `timeout_seconds` argument and the command list overlap with the `timeout`, `xargs` and `parallel` programs, but they do not replace them. The system prompt does not name these programs, so the model reaches for the tool parameters first. The two ways differ in these points:
- The supervisor enforces `timeout_seconds` on the whole process group. It records the outcome durably and counts it against the run deadline. The `timeout` program inside a command only signals its own child. It leaves a hung descendant to the supervisor.
- Separate entries in `commands` get separate results, labels, minification and early delivery. `xargs -P` or `parallel` inside one command produce a single merged output.

The programs remain useful within one command. For example, they can bound a single step of a pipeline or fan out over a file list.

The supervisor is an internal mode of the same binary, not a persistent service. `app.Main` recognises the hidden `__supervise` argument before it parses user commands, so `cmd/uio` only calls `app.Main`. A build with the `uio_test` tag also recognises `__fake_tool`. This is the child of the scripted test tool that is used with `fake/echo`. It prints its working directory under the same handshake and process-group rules as Bash, without running a user command ([verification](development.md#verification)).

A startup handshake blocks execution until the identities of both the supervisor and the tool group (boot, PID, start time, group ID) are recorded. If the parent dies before it authorises the start, the launch aborts.

When the supervisor cannot start the shell or set up delegation, it writes the cause to the output. It still sends the start signal and an exit status: 127 for a missing program and 126 otherwise, as a shell does. So the result names the cause. When a signal kills the shell, Go reports exit code -1. `procinfo.ExitStatus` turns it into 128 plus the signal number. The supervisor sends the name of the signal after the code on the same report line. `Launch` puts the name in `core.Result.Signal`, and the label shows it.

A command can reach its own timeout or the total output limit. Then `Launch` stops the process group, drains what the command printed and returns a result with the status `timed_out` or `output_limit` and exit code 124. It does not return an error, so the run continues. The run deadline also gives a result, with the status `deadline`, so the command keeps its output and the time it ran. The loop records that result with a context that the deadline did not cancel, and the next request ends the run. An interruption still returns an error, and finalization records the outcome as unknown. Project checks use the same statuses to report a check that was stopped.

A command that runs a subagent is not stopped at the command timeout while the subagent works. A subagent is bounded by its own limits and those of the run, and its answer is what the parent waits for. When the timeout passes, `Launch` asks the store for unfinished subagent runs of the run whose owner process is in the command's process group. While there is one, it checks again every second. When a check finds that the last one has ended, the command gets its full timeout again, because the time of the subagent used it up. So `uio "fix it"; make test` has the whole timeout for `make test`. This happens after each subagent that outlived a timeout. A subagent that ends before the timeout still counts against it. A run deadline, if one is set, bounds the whole command.

A stopped subagent gets SIGTERM from up to three places: its process group, its supervisor, and the server of its caller. `interruptible` treats a repeated SIGTERM or SIGHUP within one second as the same stop, so the subagent finishes its run as `cancelled` and frees its place in the pool. A second SIGINT still ends uio at once.

A command can signal its own process group, as `kill 0` does. Without the sandbox, that reaches the supervisor too. So a supervisor that receives a stop signal waits up to 500 ms for the shell to exit, and reports its status before it cleans up the group.

If the supervisor also dies, recovery cleans up the recorded group only when it can verify the identity. Survivors that it cannot verify block the continuation with an explicit diagnostic. uio never signals a reused PID. The Bash tool and the scripted test tool share one stop routine, `procinfo.StopGroup`. It takes five steps: it checks the boot ID, the supervisor's start time and its group; it sends SIGTERM; it waits up to the grace period (`procinfo.StopGrace`, 2 s) and returns early when the group is empty; it checks the supervisor's start time again and sends SIGKILL; and it waits until no live member remains. A group whose supervisor has exited or is a zombie while members survive is reported and never signaled. Its group number can no longer be tied to the recorded identity. The permanent supervisor probes exercise the handshake and the hard-kill failure paths.

Capture uses bounded head and tail buffers. A note such as `[truncated 6.3 MiB]` stands between them, and the marker in the excerpt for the model counts those bytes too. It continues to drain the output after the storage cap. Its whole copy of the output, which `mediafile.Find` searches for images and PDFs, is bounded too: `keepRaw` drops that copy after 256 KiB without a NUL byte or `%PDF-`, and after 20 MiB in any case, so a text flood costs only the two buffers. The total-output cap terminates the command. Provider response bytes, input bytes, wall-clock time and step count also have limits.

**Token limits.** Every request resends the conversation. If limits counted the full input of each request, ordinary runs would stop after a few steps. So limits count **billed tokens**. These are uncached input, cache writes and output, as the provider reports them. Cache reads are excluded.

Which runs have a limit:
- Primary runs have no token limit unless `--max-tokens` or `limits.max_tokens` sets one.
- Subagents always run under a cap from the root run's `subagents.max_tokens` (see [subagents](#subagents)).

How the check works:
- Before each request of a run with a limit, `core.Loop` adds three numbers: what the run has billed so far, the estimated new input since the previous request and the maximum output. The sum must fit the limit.
- The reported usage is added afterwards.
- A run sends one request at a time, so it counts in memory and stores no reservation.
- Once a request of a limited run billed an unknown amount, the run cannot tell what is left. It refuses its next request with exit 4.
- A request whose response stream breaks after the headers counts as such a request. The provider may have billed it in full without reporting usage.

Actual usage can exceed the estimate, for example after a prompt cache miss. So this limit is an operational ceiling, not exact billing.

**Size estimates.** A model's capability record supplies its context window, its maximum output and, when available, a better estimator. Without a better estimator, `uio` estimates 1 token per 4 bytes plus a 20% margin. It uses a configured window, or one assumed for the service. So local and OpenRouter models work without extra configuration.

Each command's result records the exit code, the merged output, byte counts, truncation, duration and whether the command was killed. The model sees at most `tools.output_tokens` tokens of each command's output (default 8192). A label line comes first. It holds the command's position, the first line of the command cut to about 60 characters, the exit status and the duration. The labelled excerpts of a delivery are stored as its `model_output`. The full capture stays in memory for the run and is not stored. Longer output keeps a quarter of the token budget from the start and three quarters from the end. The two parts are joined by `[SIZE omitted, about T tokens]`, which also names the file with the [whole output](#whole-output).

Tokens are counted by `internal/tokens` with the family named in the model record's `tokenizer`. There are three families:
- `o200k` encodes with OpenAI's published `o200k_base` vocabulary, so its count is exact. The vocabulary is built on first use. Output that is no longer in bytes than the limit is never encoded, because every token holds at least one byte.
- `claude` adds up weights for these features: words, capitalised words, letters beyond the fifth of a word, groups of three digits, runs of spaces and punctuation, line breaks and characters outside ASCII. The weights are fitted on the Claude counts of the `tools/tokencount` corpus. The estimate matches those counts within 18%. A fixture that was left out of the fit is matched within 31%.
- `generic` reuses the `claude` weights. Claude's vocabulary is the densest that was measured. So an unknown model is more likely to see less than the limit than to see more.

The [token limit findings](performance/findings.md#tool-output-token-limit) record the choice.

The cut runs the tokenizer over the output once (`tokens.Measure`). It keeps the running count at every token or character boundary. Then it follows these rules:
- The head ends at the last boundary within its share. The tail starts at the first boundary within its share. Both move to UTF-8 boundaries, because an `o200k` token can end inside a character.
- The marker reserves the tokens of a marker that holds the byte and token counts of the whole output. No cut can exceed these counts.
- Counts of parts can miss a token where the parts join. So the joined excerpt is counted again. When it is over the limit, it is cut again, with the excess taken off the budget. Because of this, the excerpt never exceeds the limit, unless the limit is smaller than the marker.
- When a newline lies within half of the head or the tail, the cut moves to it. So neither end starts or stops inside a line. A single line longer than that keeps the cut inside it. So a minified JSON value on one line or a long log line cannot empty a part.
- The tail gets the larger share, because build and test failures usually report their cause last.
- The excerpt is computed once and stored. Later requests resend it byte for byte, so the request prefix stays cacheable.

The split is measured in [tool output limit](performance/findings.md#tool-output-limit) and the token default in [tool output token limit](performance/findings.md#tool-output-token-limit).

Before the capture is filtered, lines that redraw themselves keep only their final frame, as a terminal would show them (`finalFrames` in `internal/tools/bash/capture.go`). Within a line, the text after the last carriage return is kept. Carriage returns at the end of a line are skipped when looking for it, so CRLF endings and bars that end with a carriage return keep their last frame. Progress output from `npm`, `pip`, `curl` or `git clone` therefore reaches the model as its final state, not as every frame joined into one line. Both the capture and the excerpt use this rule.

Between the capture and the cut, `bash.Minify` (`internal/tools/bash/minify.go`) may rewrite the excerpt. It never rewrites the full capture. It runs only when all three conditions hold:
- `tools.minify_output` is on.
- The call's `verbatim` argument is not `true`.
- The output has at least 1 KiB. Below that size, the note on the label costs about as much as a transform saves.

`exactBytes` then reads the command without parsing Bash:
- A quote-aware splitter cuts the command at `|`, `||`, `&&`, `;`, `&` and newlines.
- It keeps the last stage of each pipeline, because only that stage's output leaves the pipeline.
- It drops leading assignments and redirections.

The output stays unchanged in three cases:
- Any last stage starts with a file viewer or diff producer (`cat`, `sed`, `grep`, `git diff` and the others listed in the [Bash tool reference](../reference/bash-tool.md#minified-output)).
- Any last stage starts with a word that hands the command to another program (`sh`, `xargs`, `env`, `time`, `sudo`, `eval`) or with a shell keyword.
- The splitter meets syntax that it does not follow: unbalanced quotes, command or process substitution, parentheses, a group brace and here-documents.

This veto exists because the model often reads a file right before it matches the bytes of that file with `patch` or `sed`. The model may not think to set `verbatim`.

`bash.Minify` runs two lists of pure functions. Each entry has a name and a version.

**`bash.Transforms`** keep all information and always run. There are three:
- `json` (`JSONTransform` in `minify.go`, with the layout in `minifyjson.go`) compacts output that is one JSON object or array, or JSON lines. It uses `json.Compact`, which keeps keys, their order, numbers and strings byte for byte. Then `layoutJSON` puts each element of an array longer than `jsonWidth` (1 KiB) on its own line.
- `markup` (`compactMarkup` in `minifymarkup.go`) removes the whitespace between the tags of one whole XML document. In HTML it leaves one line break there. It uses a scanner (`markupToken`) that only finds tags, comments, CDATA, processing instructions and declarations. The scanner reads `script` and `style` to their end tag. It returns the output unchanged when it loses track.
- `whitespace` (`minifytext.go`) removes trailing blanks and repeated blank lines.

The layout works on compact text with a small scanner (`valueEnd`, `members`) instead of decoding, so no value is re-encoded. It breaks arrays only and indents nothing. On the corpus, indentation that showed nesting cost 3 to 5% of the tokens, while breaking arrays cost at most 1%. The live check found no better answers with indentation ([Bash output transforms](performance/findings.md#bash-output-transforms)).

**`bash.FitTransforms`** lose information. They run in order, and only while the excerpt is longer than the model limit, which `Launch` passes in. There are three:
- `strings` shortens long string values in steps of 1024, 256 and 64 bytes (`shortenStrings`). It cuts between whole escapes and UTF-8 characters and keeps the note inside the quotes. For `go test -json` lines, `failingLines` finds the lines of failed tests and packages. `fitStrings` first runs the steps on the other lines only, so the output of a failure stays whole when that is enough.
- `urls` handles object members whose value is an `http` or `https` URL (`dropURLs`). Members named `url` or `*_url` are link fields and are dropped. Other members keep their key with the `urlMarker` value, so a setting such as `redirect_uri` stays visible.
- `repeats` folds runs of identical lines, or of lines that differ only in numbers (`foldRepeats`), in output that is not JSON.

The JSON fit steps share `rewriteJSON`. It compacts the laid-out text again, rewrites it and lays it out anew. For JSON lines it does this line by line.

Lossy steps wait for the limit. Under the limit, the model would have to rerun the command with `verbatim` to recover what they removed, and that costs a whole request. Over the limit, the cut drops data anyway.

A transform that changes nothing is not recorded. The applied ones are stored in the command's result as `minified`, with their versions and the sizes before and after. They are copied into the delivery's `commands[]`. The call-level result that the model reads never carries them. `core.Delivery.Event` writes them into the model's label only, as `minified: json, urls; 49.3 KB to 15.9 KB; verbatim: true for the exact output`. When `Result.SavedOutput` names a file, the label names that file instead of the advice about `verbatim`. The minified excerpt is stored like any other. So replay resends it byte for byte, and a changed transform never alters an earlier request.

The declared tool schema is version 3, because of the `verbatim` argument. `prompt.CheckTools` accepts only the tools and parameters of the current declaration, with or without `bash_session`. It ignores the descriptions, so new wording does not end older conversations. So a conversation that was frozen with version 2 is refused, with the request to start a new one.

### Whole output

`bash.OutputFiles` (`outputfiles.go`) keeps the whole output of commands whose excerpt leaves something out. The files belong to one run, and its parallel commands share them.

**The folder.** `usecase.outputFiles` makes `<data>/output/<run ID>` with mode 0700 and removes it when the run ends. It is not below `sandbox/<hash>`, because it also works with the sandbox off. Commands get the path as `UIO_OUTPUT`. The default data folder has a space in its path, so the variable then holds a link in `~/Library/Caches/uio/o` (`sandbox.linkWithoutSpace`). Without such a link, the run keeps no files. `sandbox.Leftovers` finds the folders and links that a crashed run left behind.

**Why commands cannot write there.** uio writes the files outside the sandbox. In a folder that commands can change, such as `$TMPDIR`, a command could place a link and make uio write somewhere else. So the folder is only a read root of the sandbox policy. With the sandbox off, `os.Root` and `O_EXCL` still keep uio from following a link. A subagent cannot read the folder of its parent.

**Writing.** `Capture.keepRaw` holds text in memory up to 256 KiB. When more text arrives, it moves the text to a file, and every later byte goes to the file too. So the memory use has the same bound with and without a file. A NUL byte after that point discards the file, because the model then gets a summary of binary output.

**Keeping.** `Tool.finish` keeps the file when the capture dropped bytes, the excerpt does not fit the token limit, or one of the `FitTransforms` ran. For shorter output, `Capture.save` writes the file at that moment. `Launch` discards every other file, also when it returns an error. It first waits until `drain` has ended.

**Naming.** `Truncate` counts the name in the marker, so the excerpt stays within the token limit. Below `markerReferenceTokens` (256), the label names the file instead. The text is stored with the event, so a replay sends the same bytes although the file is gone. That is why the text says how long the file exists.

**Failures.** A file that cannot be written, or that does not fit the limit of the run (`Limits.OutputFiles`, 256 MiB), is removed whole. The result then names no file. A failure never changes the outcome of the command.

### bash_session

`bash_session` runs scripts that share their variables, functions and working directory. The model calls it as a tool. The work is done by a command of the same name (`internal/bashsession`): the uio binary answers to it, as it does to `apply_patch`. No process stays alive between two scripts, so timeouts, output limits, cleanup and the sandbox work as for every command.

**From call to command.** `bashcall.Arguments` rewrites a call to the tool into the shape of a `bash` call, with its scripts as the commands. So the timeout, output limits, recovery and storage work as for any command, and labels, displays, search and history show the script itself. Only `Tool.supervisor` adds the call to the session: `bashcall.SessionCommand` passes the script through a quoted heredoc, as `PatchCommand` does for a patch. A script whose first line already calls the command runs as it is, because a script inside a script would find the session taken. A script that starts with an option such as `--reset`, with or without the name of the command, becomes a call with that option. The lines after it get a heredoc of their own, because outside the session their variables would be lost. `Tool.sessionProblem` refuses a call when the setting is off or the link to the command could not be made.

**Order.** `core.Tool.InOrder` says which commands must run one after another, so `internal/core` does not know the name. The Bash tool reports every call to the tool, and every command that contains the name. A mention that is no call costs some waiting. A missed call would bring a random order. `Loop.enter` gives each such command a place in the queue of the run (`runState.queue`), because a call can return while its commands still run. The command waits before `Tool.Launch`, so its timeout has not started:
- `ToolStarted` follows when the command really starts. The goroutine only sends a mark over the batch, because an observer gets its events from the loop alone. A start after the call returned shows with the next request.
- At an interruption, a command that waits or is about to start sends one error and never starts.
- At the run deadline, it sends a `not_run` result instead. An error would drop the results of the commands that ran until the deadline.

**One script.** `session.run` starts the `bash` on `PATH` with the script of `wrapper` and stays its parent:
1. It takes a file lock, which refuses a second script at the same time. The queue does not cover a script that starts another one in the background. The system frees the lock when the process ends.
2. The wrapper writes the variables of the fresh shell to a pipe. Then it sources the saved state and the script of the model at top level. The script sees no arguments. When Bash cannot read the state to its end, the script does not run, so a part of the state never replaces the whole.
3. When the shell exits, an `EXIT` trap writes the variables, functions and directory to the pipe.
4. `readDump` leaves out every variable that the fresh shell had with the same value. So a secret from the environment does not reach the disk. It also leaves out `UIO_` variables, which name things of one command.
5. `store` replaces the state in one step. An incomplete dump, or a state over 1 MiB, leaves the earlier state in place.

**The pipe.** It has a number from 100, because scripts use low numbers themselves and a `uio` in a script reaches its parent through descriptor 3. The exec package would close the descriptors below it, so `inheritablePipe` duplicates the writing end without close-on-exec.

**Bash 3.2.** The Bash of macOS shapes how values are written:
- `declare -p` doubles the control characters `\x01` and `\x7f`, so a state with one of them would double with every call. `printf %q` writes them correctly. `declare -p` gives only the attributes.
- An array that is assigned as a whole has the same fault, so every element is assigned on its own. When a script makes such an array itself, Bash damages the value before uio sees it.
- A subshell for each variable would make a call about six times slower, so the wrapper uses only builtins.
- With the `posix` option on, Bash refuses the process substitution that lists the variables. The wrapper turns the option off before it lists them.

**Extended patterns.** Bash reads a function with a pattern such as `+([0-9])` only with `extglob` on. The wrapper turns the option on for the restore and off before the script. A script that calls such a function turns it on again.

One fault remains: with newer versions of Bash, `exit` in a function also saves the local variables of that function.

**The folder.** `usecase.forModel` puts it in the private temporary folder of the run, or in `<data>/session/<run ID>` with the sandbox off. Commands get it as `UIO_SESSION`.

**Why only the model gets it.** The state is a script that a sandboxed command can change. A user's `after_edit` hook runs outside the sandbox, so with the session it would run that code with all permissions of the user. So checks, hooks and subagents do not get the variable, and `Tool.environment` drops an inherited one. uio itself never runs the state.

**After a compaction.** A compaction during the run takes the scripts out of the history, but the state stays. So `usecase.describeSession` gives the compactor `bashsession.Note`: one line with the directory and the names of the variables and functions, without values. It is in [every form of the compacted start](compaction.md), because a summary can leave the names out and nobody can read an encrypted checkpoint. uio reads the state file outside the sandbox, so `Note` does not trust it:
- It follows no link out of the folder above the session, does not wait for a FIFO, and reads at most 4 MiB.
- It repeats only names without spaces, of at most 64 bytes, and at most 40 variables and 40 functions. It counts the others. It leaves out a directory with control characters.
- Secrets are removed as from the output of a command.

A state that cannot be read gives no line.

**The declaration.** `prompt.ToolSchema` adds the tool behind `bash` when `tools.bash_session` is `true`. The bytes of `bash` are the same in both cases, and `prompt.CheckTools` accepts both. So a conversation with either declaration runs tools. No other text names the tool or the command.

A call with a small state takes about 12 ms more than `bash -c` ([measurements](performance/findings.md#bash_session)).

### Command lists

`core.Loop.runTools` runs the calls of a turn in order. `runCall` runs the commands of one call at the same time, except [those that share a session](#bash_session) and, with `tools.check_order = "wait"`, those after an edit. The tool validates the whole call first (`core.Tool.Commands`), so an invalid entry never leaves the others running.

**Invalid calls.** A problem with the call itself comes back as `core.ArgumentError`. These problems count: arguments that do not decode into the schema's types, an unknown field, an empty list or command, an invalid timeout, or an unknown tool name. `runCall` answers the error through `notRun`, with a `not_run` result that carries the error's message. This is the same path as a refused list. So the stored call gets its `tool_result`, replay pairs it with the provider call ID on every protocol, and the loop sends the next request.

**Edits.** `core.Tool.Edits` says which commands hold back the rest of their list. The Bash tool answers with `bashcall.Edits`, which reads the programs of the command from its text, and only when `tools.check_order` is `wait`. `Loop.launch` gives every later command of the list the channels of the edits before it. The wait works as in the queue of `bash_session`: the command starts after it, so its timeout does too, and an interruption or the run deadline ends it in the same way. It lasts at most `core.EditWait`, because a command that looks like an edit can be a server that the next command needs. When a command stops waiting, the grace window of the call starts again, so that the result of a quick check is not late. The wait covers one list only. A later call is held back only when it uses the session and a script before it waits for an edit. `Delivery.Waiting` keeps the commands that wait apart from those that run. With `advice`, `prompt.CheckAdvice` takes the place of the warning about parallel edits in the edit guidance, and `ContextSettings.CheckAdvice` records that.

**Patch calls.** The names `apply_patch` and `applypatch` (`bashcall.IsPatchTool`) are the exception when `tools.apply_patch` is `true`. `bashcall.Patch` reads a JSON string, or an object with one string field and no `commands`, as a patch. `bashcall.PatchCommand` turns it into `apply_patch` with a quoted heredoc whose delimiter no line of the patch equals. The heredoc keeps the patch byte for byte, without the size limit of one argument. `bashcall.Commands` returns the same command, so displays and recovery agree with execution. Other arguments under those names decode as a Bash call.

**Reading `commands`.** The field decodes through `bashcall.List`. It accepts these forms:
- a plain string, which is one command;
- a string that encodes an array of strings, which is read as that array;
- an array of strings.

A string that starts with `["` but does not decode is refused, because models that send it have usually pulled the other arguments inside the string. `List` then rejoins heredocs that a model split into one entry per line:
- `scanHeredocs` follows the opening `<<WORD` (or `<<-WORD`, which allows leading tabs before the closing word) through the lines.
- `joinHeredocs` joins the entries from the opening one to the one that closes the last open heredoc.
- A `<<<` here-string is not an opening.
- A heredoc that no later entry closes leaves the list unchanged, so an ordinary list is never merged.

`bashcall.Commands` is the lenient reading that displays, search and recovery use. The tool offers it as `core.Tool.Read`. It decodes the same type, so a string call is labelled and recovered like an array. `internal/tools/bash/bashcall` depends only on `core`. So the store, reports and the terminal output read a call the way the tool runs it, without importing the tool. A custom decoder's type error does not get the field name from the enclosing object. So `List` names the field itself, and the refusal of a number or an object still says what `commands` expects.

Any other error from `Commands`, such as a tool built with execution disabled, still ends the run. Arguments that are not valid JSON are refused earlier by the protocol adapter, as a malformed response. A list longer than the run's `tools.max_parallel_commands` gets a `not_run` result without starting anything.

Each command then runs in its own goroutine (a lightweight thread of Go) under a batch context, with its own supervisor and process group. Cancelling the batch stops every command, because each `Launch` stops its group when its context ends. These events cancel the batch: an interruption, the run deadline, a failed request, or a command that could not run. A non-zero exit is an ordinary result and stops nothing.

Durability is per command. Before its supervisor may start Bash, each command commits its own `tool_started` event and `tool_processes` row (keyed by call and `command_index`). After the command exits, it commits its result (`FinishCommands`). So recovery stops and judges each command independently.

A result waits in its row (`result_json`, ordered by `result_seq`) until a delivery moves it into an event. The event then holds the only copy of the output, and the row records the delivering event in `delivered_event_id`. A result that is delivered in the transaction that records it is never copied into the row.

The store's single SQLite connection (`SetMaxOpenConns(1)`) serialises the concurrent start and result transactions of a list. Each transaction waits for the connection instead of failing as busy. A 16-command concurrency test confirms this without extra locking.

The first delivery of a call is its `tool_result` event. It happens once the first command has finished for the last call of a turn, and once every command has finished for an earlier call.

In early mode, the batch is then followed in the background:
- Each later result is committed as its command exits.
- Before every request, the loop appends the results that finished since the last request as one `late_results` notice.
- A notice that directly follows the turn's tool results is stored as a `tool_note` segment. The adapters fold it into the last tool result ([requests and replay](requests-and-replay.md)).
- A model answer while commands still run is not final. The loop waits for them (a `tool_wait` span), appends their note and requests again.
- Before a run finalises, the followed commands are cancelled and awaited, so none outlives its run.

`Finish` gives every declared call a result from durable state:
- A call without a `tool_result` gets one that is composed from its commands: the recorded results in exit order, then `unknown` for commands with a process row and `not_run` for the rest.
- Commands that a delivered call listed as running, but that no note delivered, go into one final `late_results` notice.
- Arguments without a decodable command list keep the single interrupted result of earlier tool calls.

Delivery events are rendered once. So a rebuilt epoch replays them in the same requests with the same bytes.

## Editing with apply_patch

When `tools.apply_patch` is `true`, the model edits files with [`apply_patch`](../reference/apply-patch.md). This is a shell command, so uio keeps its single Bash tool. The setting is `false` by default. The rest of this section describes a run with the setting on, unless it says otherwise.

`usecase.makeLinks` makes `uio`, `apply_patch` and `applypatch` symlinks to the running executable, and `bash_session` unless [its setting](#bash_session) is off. Without `tools.apply_patch`, it leaves out the patch names. It does this at the start of every run with tools. The links live in `<data directory>/bin/<digest>`, where the digest is a hash of the executable's path.
- A directory per executable means that an installed uio and a development build never repoint each other's links. No per-session directories or cleanup are needed.
- Each link is created under a temporary name and renamed into place. So a concurrent run sees the old or the new link.
- Each choice of settings has a directory of its own, which keeps the links of runs with other settings in place. The name ends in `-uio` without `apply_patch`, and then in `-session` with `bash_session`. So the default is `bin/<digest>-uio-session`.
- The directory goes first on the commands' `PATH`, once, even when a subagent inherits it.
- The `uio` link means that the model can always run uio, also when the user's `PATH` has none. A subagent always runs the same build as its parent.
- A failure only prints a warning, because a `uio` on the user's `PATH` still works.

`cmd/uio/main.go` selects the command by program name before anything else. `app.internalHelper` runs `uio apply_patch` before the command line is parsed. So the command needs no settings, no database and no agent check, and a subagent may run it too.

`applypatch.Parse` turns all three formats into one list of file changes and hunks. `applypatch.Plan` places every hunk in memory. `Result.Write` writes the files with temporary files and renames. It restores the written files when a later write fails. The matching works on lines with their own endings, so placing is tested without disk.

The tolerance ladder (`locate`) compares old and file lines one to one. Its last step, `looseBlankLines`, does not. It runs only when the other steps find nothing. It returns the hunk rewritten to the file's runs of blank lines, which `applyLines` then places like any other match. For a search_replace block, it runs after the part-of-line search, on the block that `diffLines` turned into hunk lines. `closest` pairs non-blank lines for the same reason, so one extra blank line in a patch does not make every later pair look wrong.

**Edit formats.** The two formats that `apply_patch --help` can explain first differ in what the model writes. So they also differ in the mistakes that the model makes:

| | `apply_patch` | `search_replace` |
|---|---|---|
| Unchanged lines | written once, with a space prefix | written twice, in the old and the new part |
| Typical mistake | a missing space prefix, often on blank lines | a context line changed by accident in the new part |
| Placing repeated code | an `@@` line scopes the search, and hunks are placed in order | only more context, which is written twice |
| File operations | add, delete, update and move in one patch | create and edit; delete and rename need `rm` and `mv` |
| End of file | `*** End of File` anchors a hunk | no marker |
| Match unit | whole lines | whole lines, or a unique part of a line |
| Collision with content | `*** ` lines, rare in real files | the `=======` separator |
| Training | OpenAI models are trained on it | the written form of the exact replacement that Claude is trained on as JSON fields |

The model record's `edit_format` decides which format `apply_patch --help` explains first. The run passes it to commands as `UIO_EDIT_FORMAT`. `usecase.editFormat` fills in an empty value. It chooses `search_replace` when the model ID contains `claude` or the tokenizer is `claude`, and `apply_patch` otherwise. The name check finds Claude behind any provider, such as OpenRouter, where the record may be missing.

The system prompt names `apply_patch` in its list of available commands (`config.ProvidedHints`). After the list, `prompt.EditGuidance` adds one line in the record's format. The turn settings keep `edit_format`, so a later message whose model has another format announces the change. Claude used the command for multi-line edits only with that line ([findings](performance/findings.md#editing-with-apply_patch-live-runs)). The command never needs the model, because it detects the format from the first line.

`usecase.runEditFormat` records the format `none` when `tools.apply_patch` is `false`. The system prompt then holds `prompt.ShellEditGuidance`, `config.Loaded.Hints` leaves out the name, and `bash.Tool.Commands` refuses the tool name. A change to or from `none` is announced like a change of format. An empty format means that an older conversation recorded none, so it still selects `apply_patch`.

`applypatch.Main` holds an exclusive `flock` (a file lock from the operating system) on the project root around its working directory (`sandbox.ProjectRoot`). It holds the lock from planning to writing. The reason is that commands started in different folders of one project can edit the same file through relative paths. The model can send several `apply_patch` commands in one step, and the Bash tool runs them in parallel. Without the lock, each command would plan against the same original, and the last write would undo the others while all report success.

The lock is on a folder, not on the file. A write replaces the file by renaming a new one into place, so a lock on the old file would not stop a waiting command from reading stale content. A file system without `flock` support runs the command unlocked.

**How other agents edit.** The rules come from comparing four agents:
- Codex gives OpenAI models an `apply_patch` tool with the envelope above. It takes the first match without an ambiguity check. It ignores indentation on its most tolerant step. It writes files one after another, so a failure in a later file leaves earlier files changed. Its binary also answers to `apply_patch` through per-session symlinks on `PATH`.
- Claude Code gives Claude `Edit`, an exact replacement that refuses missing and repeated old text, and `Write`.
- pi's `edit` takes old and new text pairs. It requires each to occur once. It normalises only for matching.
- Aider has no tools and parses edits from the reply. It uses SEARCH/REPLACE blocks for almost every model. It applies the blocks that matched.

uio takes Codex's envelope and leniency, the uniqueness rule of Claude Code and pi, and Aider's blocks and uniform indentation step. It adds all-or-nothing writes, the already-applied rule and the closest-lines message. It does not adopt a native edit tool, because the tool list is frozen per conversation. A switch to a model of another family would leave a tool that the new model does not know.

## Shell sandbox

`internal/sandbox` describes what commands may reach as one `sandbox.Policy`. Seatbelt, the sandbox built into macOS, enforces it through `sandbox-exec`. The package has two functions for this:
- `Check` reports whether the sandbox can run.
- `Wrap` turns a policy and a script into the command line that runs the script in the sandbox.

`usecase.shellSandbox` builds the policy once per run, when `sandbox.enabled` is on. `bash.Tool` uses the policy in two places:
- The command's environment starts from `Policy.Environment()` instead of uio's own environment. The user's Git name and email in it come from the `git config` process that `readGitFacts` starts at the first command, not before the first request.
- The supervisor starts the command line that `sandbox.Wrap` returns, instead of `bash -c`.

The supervisor itself stays outside the sandbox. It is the hidden `__supervise` helper, which receives the whole command line. So process groups, stopping and recovery work as before.

When `Check` reports a problem, or the policy cannot be built, `bash.Tool.Commands` refuses every call with an `ArgumentError` that names the problem. The model gets a `not_run` result, and the user gets a warning. No command runs without the sandbox. The run removes its temporary folder when it ends.

**Roots and symlinks.** `sandbox.Build` takes the project root from the nearest `.git` above the working directory. So a command that runs from a subfolder can still change the whole work tree. `ProjectRoot` ignores a `.git` in the home folder, or above it, for a folder further down. The working directory is then the root, and the first run says so on stderr. `checkRoot` refuses a root that is the home folder, a folder above it, `/`, or a folder inside uio's own data or settings folder. `uio status` and `uio doctor` report the same reason, because `Describe` runs the same check. Every path is resolved through its symlinks, because the operating system checks the real path. A protected path that does not exist yet is resolved through its nearest existing parent, so it cannot be created. A symlink at a protected path protects its target too.

**Protected paths.** `Policy.Protections` lists what stays read-only inside the writable roots, because it runs code or changes settings later, outside the sandbox:
- `fixedPaths`: the `.git` of a folder without Git or of a linked work tree, a top-level `HEAD`, `.agents/uio.toml` and shell startup files. No setting opens these.
- `programFiles`: files of editors, coding agents and Husky that start programs. `sandbox.editable_paths` can open these.
- `hooks`, `config`, `commondir` and `config.worktree` of each Git directory.
- What the Git configuration names outside `.git`: the `core.hooksPath` folder and every included file, also one whose condition does not hold now. `readGitFacts` reads this with one `git config --list --show-origin -z` for each root that is a repository.
- The patterns of `sandbox.protected_paths`, as regular expressions like those of the hidden files.

The list is built lazily at the first command, because it needs that Git process and the walk for hidden files. `discover` collects both the hidden files and the protected paths in nested folders, so the project is walked once.

The profile also denies writes to each Git directory. Then it allows the parts that a normal workflow writes: `gitWorkflowFolders`, `gitWorkflowFiles` with their `.lock` files, and the temporary `index.stash.PID` and `next-index-PID` files, which it matches by regular expression. So names that this list does not know stay read-only too. A read-only policy, as `after_run` hooks get, allows none of these.

The Git folder of a linked work tree or a submodule lies outside the project. `Policy.GitReadable` opens it for reading, and the workflow parts for writing. A `.git` file can name any folder, also in a project that came from elsewhere. So `belongsTo` first checks that the folder names the project in return: a linked work tree in its `gitdir` file, below `worktrees` of the shared folder, and a submodule in the `core.worktree` of its configuration. A folder that does not, such as one from `git init --separate-git-dir`, stays closed for reading and writing.

The protected paths of a linked work tree include two more items. One is the main repository's hooks and configuration, which uio finds through the work tree's `gitdir:` line and `commondir` file. The other is the work tree's `.git` file itself. Without this, a command could point Git at a directory with hooks of its own.

**Pinned and missing folders.** The existing folders between a writable root and a protected path, such as `.git` and `.agents`, are pinned. A command can change what is inside them, but it cannot rename or remove them. Otherwise, it could move a protected path aside, change it and move it back. A link on the way is pinned too, so it cannot be replaced.

A folder above a protected path that does not exist cannot be created. Seatbelt checks only the path of a folder that is moved, not the files inside it. So a command could otherwise prepare a folder with a `tasks.json` and rename it to `.vscode`.

**Nested projects.** Below the root, the walk protects what exists at the start of the run: nested repositories, `.git` files of submodules, startup files and the folders of editors and agents. A new repository in a subfolder stays writable as a whole, or `git init` would fail there. The walk does not enter `DependencyFolders`.

macOS compiles the profile again for every command, and the cost grows fast with the number of rules. With one rule for each path, 500 nested repositories took 3.5 seconds for each command. So `nestedRegexes` groups the paths into regular expressions of about 4 KiB, which adds 1 to 2 ms for the same project. When the groups together pass 256 KiB, expressions that match the names anywhere below the root replace them. These are stricter, because they also stop commands from creating new files with these names.

**Unfinished Git operations.** A command must be able to write the state of a rebase, or it cannot rebase. But a planted `exec` step runs outside the sandbox when the user continues. `Policy.GitOperations` finds open rebases, cherry-picks, reverts and bisects before the first command and after the run. The run warns on stderr about each one that is new or has other steps.

**uio's own Git commands.** Snapshots and `readGitFacts` run Git outside the sandbox in a folder that commands can change. They pass `core.fsmonitor=false` and `core.hooksPath=/dev/null`, because Git starts a file system monitor even for `git ls-files`.

**Read-only policy.** `Policy.ReadOnly` derives the policy of the [after_run hooks](requests-and-replay.md#hooks) from the run's policy. Every write root except the private home and the temporary folder becomes a read root.

**Private home and temporary folder.**
- The private home is `<data>/sandbox/<hash of the root>/home`, so caches persist per project.
- The temporary folder is `<data>/sandbox/<hash>/tmp/<run ID>`.
- A command cannot move, remove or replace a writable root itself: the project, the private home, the temporary folder and each of `sandbox.write_paths` (`rootsInPlace`). The same holds for the folders between a root and another root that contains it. Otherwise a command could put a link there, and the next run would open what the link leads to. `Build` also refuses a private home or temporary folder that is a link.
- Commands get a short link to that folder as `TMPDIR` (`Policy.TemporaryLink`). macOS allows at most 103 bytes for the path of a Unix socket, and the folder itself takes about 100 with the default data folder. `shortTemporary` makes the link in `~/Library/Caches/uio/t`, where commands cannot write. Seatbelt checks the real path, so the link opens nothing. A program that resolves the link first still gets the long path. The link goes with the folder at the end of the run, and cleanup removes one that a crashed run left behind.
- The rest of the data directory and the settings folder (`Policy.Private`) stays out of reach, even when `sandbox.read_paths` or `sandbox.write_paths` names a folder that contains them. The deny rule follows the rules for all roots. Only the uio links, the global skills, the private home and the temporary folder are opened again after it. `delegate.Limits` carries the same lists, so a delegated `uio --file` cannot attach the database either.
- The parent reads the Git identity with `git config` when the first command runs, because the user's Git configuration is not readable inside.

**Go and other toolchains.**
- `GOPROXY` lists the real module download cache as a `file://` proxy before the network proxy, or before the `GOPROXY` that `sandbox.pass_env` forwards. So Go builds work offline from modules that the user already has, while writes go to the private cache.
- That download folder is readable even when `GOMODCACHE` or `GOPATH` puts it outside the toolchain folders.
- Without network, `GOSUMDB=off` keeps Go from asking the checksum database for modules from that cache.
- `GOCACHEPROG` starts uio with the hidden `__gocache` argument and the folder of the user's cache (`internal/gocache`), the build cache helper of Go 1.24 and later. It looks up each build result in the private cache and then in the user's build cache, and it stores new results only in the private cache. So a project does not build and keep its own copy of the standard library, and a command cannot change what another project runs. The helper runs inside the sandbox, with the rights of the command.
  - Both folders have the layout of Go's own disk cache. So an earlier Go, which ignores the variable, works with the same private cache.
  - The user's own go command removes results that it did not use for five days. The helper cannot record a use there. So it first copies a result that is more than four days old with `clonefile`, which shares the blocks of the original.
  - A test can pass outside the sandbox and fail inside it. So the helper never returns a test log from the user's cache (`isTestLog`), the list of files and variables that Go checks before it prints `(cached)`.
  - Go has no fallback when the helper does not start. When one command removes the running uio binary and then builds, as `make clean && make` can do in a checkout of uio, the build fails. `GOCACHEPROG= make` avoids this.
  - The go command does not clean a cache behind a helper. So the helper removes results from the private cache by the same rule as Go: unused for five days, checked once a day.
  - Go does not keep linked programs when it has a helper, so each `go run` links again.
  - `goBuildCache` sets the variable only when the sandbox lets commands read the user's cache, and when `sandbox.pass_env` forwards neither `GOCACHE` nor `GOCACHEPROG`.
- A `PATH` folder outside the readable folders is dropped from the `PATH` of commands.
- When any `PATH` folder is the `bin` folder of a Go installation (it holds `go`, and the folder above holds `src/runtime`), `goRoot` makes that Go root readable, wherever it is. Starting a program needs no read access on macOS. So without this rule, a Go outside the readable folders starts but cannot read its standard library. The Go that GitHub's runners install below `/Users/runner` is such a case.

**Downloaded packages.** A package manager finds no packages in an empty private home, although the user has them. There are two ways to offer them:
- A tool that can read a second cache gets the user's folder directly, through its own settings. Go, Maven and Gradle work like this.
- For the others, `packageManagers` in `internal/sandbox/packages.go` has one row each, for npm and Cargo. `Policy.Prepare` copies the named parts of the user's folder before the first command of a run, when the walk of the project found one of the files in the row.
  - The hidden `__packagecache` argument of uio makes the copy (`internal/packagecache`). It runs inside the sandbox, because a command can leave a link in the private home. uio itself would follow that link with the rights of the user.
  - `clonefile` copies each file, so a copy shares its blocks with the original. It keeps the time of the original. A file is copied when it is missing, or when the original is newer.
  - The first copy of 2,700 npm files takes about 0.4 s. Checking them again takes about 0.04 s in each run that runs a command.
  - `offlineVariables` sets `npm_config_offline`, `npm_config_audit` and `CARGO_NET_OFFLINE` while the network is off and no local port is open. Without the first one, `npm ci` tries for more than a minute before it fails.
  - Zig and Swift have no row. A copy of the Zig cache did not make a first build faster, and Swift keeps its build results in the project.

`toolchainFolders` lists the readable folders below the home folder.
- A folder that also holds credentials is listed by its parts. So `~/.cargo/credentials.toml`, `~/.m2/settings.xml`, `~/.gradle/gradle.properties`, `~/.composer/auth.json`, `~/.nuget/NuGet`, `~/.local/share/uv/credentials`, the private keys in `~/.dotnet/corefx` and the logs in `~/.npm/_logs` stay out of reach. `~/go/src` can hold private source code, so only `bin` and `pkg` are listed.
- `~/.opam` has a folder for each compiler, named by the user. So `opamFolders` lists every entry except `plugins`, which holds the token of `opam-publish`.
- From the Gradle caches only `modules-2` is readable, because the folder next to it holds the key of stored build configurations.
- `~/.cache` and `~/Library/Caches` are listed by known build caches, because other tools keep tokens there (`~/.cache/huggingface/token`, for example).

`toolchainHomes` sets `RUSTUP_HOME`, `VOLTA_HOME`, `ASDF_DATA_DIR` and `MISE_DATA_DIR` to the default folder below the real home folder when it exists and the user has not set the variable. The starter programs of these version managers look below `HOME` otherwise, and that is the private home. Rustup was tested by hand with `cargo run` without network. The other three were not.

**Java and Node.** `javaBuildVariables` sets the environment for Maven and Gradle. Java takes the home folder from the user's account instead of `HOME`.
- `MAVEN_OPTS` sets `user.home` to the private home. Maven splits this variable at spaces and has no way to quote one, while the default data folder lies below `~/Library/Application Support`. So `linkWithoutSpace` makes a link to the private home in `~/Library/Caches/uio/homes`, where commands cannot write. Cleanup removes a link when its private home is gone. Without the option, Maven finds `~/.m2/settings.xml` and refuses to start because it may not read the file. `maven.repo.local.tail` adds the user's own repository as a read-only source, which needs Maven 3.9 or later. A `MAVEN_OPTS` value from `sandbox.pass_env` comes last, so it wins.
- `GRADLE_USER_HOME` is a folder in the private home, because Gradle must write to it. `GRADLE_RO_DEP_CACHE` adds the user's downloaded modules as a read-only cache.
- Gradle opens a local network socket at every start, also with `--offline`. The sandbox allows that only with the network mode `on`, so Gradle does not start in the modes `off` and `proxy`.
- In the `proxy` mode, `MAVEN_OPTS` also holds the proxy address, because Java ignores `HTTPS_PROXY`. `NODE_USE_ENV_PROXY=1` makes the clients built into Node, such as `fetch`, use the proxy.
- Tested by hand with Maven 3.9.16 (offline and through the proxy), Gradle 8.14.3 (network `on`, with and without `--offline`), .NET (a restore, build and run without packages) and Node 26. Composer, opam and a NuGet restore with packages were not tested.

The proxy (`internal/netproxy`) connects only to ports 80 and 443. After it resolves the name, it refuses loopback, private, shared (`100.64.0.0/10`), link-local and multicast addresses.

**Seatbelt profile.** `Wrap` runs `/usr/bin/sandbox-exec -p PROFILE -D NAME=PATH ... bash -c SCRIPT`. Paths reach the profile only as `-D` parameters that it reads with `(param ...)`. So a path with quotes or backslashes cannot change the profile. The profile starts with `(deny default)`. Then it allows:
- starting processes;
- signalling and inspecting processes in the same sandbox;
- every `sysctl` read except `kern.procargs` and `kern.procargs2`;
- terminals that the command opened itself;
- the system services that look up users and write logs (`opendirectoryd`, `logd` and a few others);
- reads of the read roots;
- reads and writes of the write roots.

Further rules:
- A terminal (`/dev/ttys*`) is open only with the `com.apple.sandbox.pty` extension, which macOS gives a process for each terminal it opens through `/dev/ptmx`. So a command cannot read, write or type into the user's other terminals, while programs such as `script` work.
- The supervisor of a sandboxed command starts in a new session (`Setsid`), so the command has no controlling terminal and cannot open `/dev/tty`. The supervisor still leads a process group of its own, so stopping and recovery work as before. A delegated `uio` finds its run through `UIO_PARENT` and its ancestors, not through the session. Without the sandbox, the supervisor uses `Setpgid` and keeps the terminal, because a program may ask for a password there.
- The environment of another process is readable through the `procargs` settings and through `process-info-pidinfo`. Either one is enough, and `(deny default)` does not cover the second. So the profile denies both, and allows `process-info-pidinfo` again for processes in the same sandbox.
- The certificate service (`trustd`) is open only in the `proxy` and `on` modes. It runs outside the sandbox and can download certificates itself, so it might carry data out while the network is off. As a result, a Go program cannot verify a certificate with the system's own check while the network is off, not even for a port in `sandbox.allow_localhost_ports`. A program that brings its own certificate list still works. In the `proxy` mode, the service might pass the list of allowed hosts. Trials with a new certificate that named a server on the local machine and on the local network, on a high port and on port 80, led to no request, not even outside the sandbox. A public server was not tested.
- The `deny file-write*` rules for the protected paths win, because later Seatbelt rules take precedence. A `deny file-write*` with a `literal` filter pins a folder without stopping writes inside it.
- File metadata is readable everywhere, because path resolution and many programs read the metadata of the folders above the files they open. Contents are not readable.
- Executing a binary needs read access, so a program in a hidden folder cannot run.
- macOS keeps a temporary folder for each user (`/var/folders/.../T`), which some programs use whatever `TMPDIR` says. The developer tool shims in `/usr/bin` (`make`, `clang`, `git`) keep the `xcrun_db` cache there, which names the program to start. A trial showed that a changed entry starts another program, also outside the sandbox. So the user's folder is closed, and commands get a folder of their own in it (`Policy.SystemTemporary`, named after the hash of the project root). `DIRHELPER_USER_DIR_SUFFIX` points macOS to it. This variable is not documented by Apple. Without it, the tools still work, but print an error about the cache each time. A delegated `uio` does not get the variable. The first use of each tool in a project takes 0.3 to 0.6 seconds, because the cache starts empty. Java puts its temporary files in the same folder, and the Python of Apple uses it instead of `TMPDIR`. So commands may open Unix sockets there too. macOS removes old files there itself.
- With `sandbox.network` on, the profile allows IP connections, binding local IP ports, the name resolver's socket and the network configuration services. Other Unix sockets stay closed either way.

`Check` refuses the sandbox when `/usr/bin/sandbox-exec` is missing. `Status.Gaps` names what stays open: a `core.hooksPath` that covers the whole project cannot be protected, or nothing in the project could change.

**Proxy network mode.** With `sandbox.network = "proxy"`, `usecase.shellSandbox` starts `netproxy.Proxy` in the run's own process. The proxy listens on a free port of `127.0.0.1`. It closes when the run ends.

How the proxy works:
- One port speaks HTTP (plain requests, one per connection, and `CONNECT` tunnels) and SOCKS5 `CONNECT`. The first byte tells them apart.
- The proxy lets a connection through only when the host name matches `sandbox.allowed_domains` or `netproxy.BuiltinDomains`. A match is an exact name, or every name below the domain of a `*.` pattern.
- The proxy resolves the name itself. It refuses the name when any address is loopback, private, link-local (which covers cloud metadata services), unspecified or multicast. Then it dials the checked address. So a name cannot resolve one way for the check and another way for the connection.
- A client has 10 seconds to send its request, and 10 seconds to receive the answer. The time in which the proxy resolves the name and connects does not count. That takes at most 30 seconds, shared equally by the addresses that are left to try.
- A refusal is answered with `403`. A network fault is answered with `502`, or `504` when it took too long. SOCKS5 clients get the codes 2 and 4.
- Concurrency is bounded to 128 active connections, and `Proxy.Close` closes every active client and upstream connection so hung tunnels cannot outlive the run.
- The proxy never decrypts TLS.
- Commands get `HTTP_PROXY`, `HTTPS_PROXY` and `ALL_PROXY` in both upper and lower case, and Go keeps its checksum database. `NO_PROXY` holds `localhost`, `127.0.0.1` and `::1`, because the proxy refuses local addresses and the sandbox decides which local ports are open.
- Each refusal is recorded once with its reason (a host that is not allowed, a closed port or a local address) and the number of its latest occurrence. So the list does not grow while a command retries one host. `bash.Sandbox.denialNote` names what was refused while a command ran, and mentions `sandbox.allowed_domains` only for a host that is not allowed. All commands of a run share the proxy, so the note says that another command can have caused the refusal.

To force commands through the proxy, the profile allows `network-outbound` only to `localhost` at the proxy's port. The port is passed as the `PROXY_PORT` parameter.

**Hidden files.** `sandbox.Hidden` holds `BuiltinHidden` (`.env` and `.env.*`) plus the patterns of `sandbox.hidden_files`.

Pattern rules:
- Matching lower-cases both sides.
- A pattern without `/` matches any part of a path relative to a root. A pattern with `/` matches from the root. So a hidden folder hides everything below it.
- The templates in `hiddenTemplates` are excluded from the built-in patterns only.
- The roots are the project root and the write paths.

Each pattern becomes a Seatbelt `regex` that is passed as a `-D` parameter. The regex has these parts: `^ROOT/`, then `(.*/)?` for a name pattern, then the glob with every letter as `[xX]`, then `(/.*)?$`. The disk usually ignores case. Seatbelt on macOS 27 ignores case in a regex too, but Apple does not document that, so the `[xX]` form makes the rule certain. Four rules apply the patterns, in this order:
1. A `deny file-read* file-write*` rule after the write rule hides the built-in patterns.
2. An `allow` rule for the templates follows it.
3. A `deny` rule covers the user's patterns, so a template that the user hides stays hidden.
4. A `deny` `subpath` rule covers the resolved targets of existing hidden symbolic links (`hiddenSymlinkTargets`), skipping any target that equals or contains a sandbox root or system path. Seatbelt matches resolved paths, so without this rule a link such as `.env.local -> real.secret` would leave its target readable.

Because the regex rules match names, they also cover files that a command creates while the run goes on.

`FindHidden` walks the roots lazily at the first command of a run (see [findings](performance/findings.md#lazy-run-work-and-large-git-repository-snapshots)). It skips hidden folders and dependency or cache folders (`sandbox.DependencyFolders`, such as `node_modules`, `.next`, `.pytest_cache` and `Pods`) while `Hidden.Match` and Seatbelt rules still hide secret files inside them.

**Credential files.** A name such as `server.key` does not tell a secret from a test fixture, so `CredentialFiles` are hidden only when Git does not track them.
- The walk of `discover` collects the files by name. Then `UntrackedCredentials` asks Git about those files only, with `git ls-files -s` in the nearest repository. A project without such files starts no Git process. When Git gives no answer, the file stays hidden.
- A file counts as tracked only when its contents have the hash that the index names. A command can write the index, so it could otherwise mark a key as tracked and read it in the next run.
- For a link, the file at its end counts. A link to a file outside the roots is skipped, because the rules for that place apply.
- A `.pem` file with a certificate or public key and no private key is skipped. Python environments bring such files, and TLS fails without them.
- The found paths become grouped regular expressions like those for nested projects, and the folders above them are pinned. Above 256 KiB, the name patterns replace the paths. These also hide tracked files, files in dependency folders and new files.
- Git's answer is kept while the index file stays the same, because the sandbox and both snapshots of a run ask the same question. In a repository of 30,000 files, one untracked key adds about 20 ms to a run of 375 ms. Without such a file, the difference between before and after the hardening was within a few milliseconds.
- `Policy.Credentials` is computed once for each run. So a key that a command creates works until the run ends.
- An entry of `sandbox.read_paths` that lies inside a root (and is not the root itself) keeps the files below it readable.
- Snapshots use the same function and leave these files out, also from the comparison behind `uio agent diff`. So undo cannot restore a tracked key that a run changed.
- `delegate.Limits.HiddenFiles` carries the paths, so a delegated `uio --file` is refused. Redaction does not read values from these files.

The redaction in `bash.Tool` is a second layer, with or without the sandbox. `usecase.runSecrets` collects three kinds of values once per run, and `resolvedKeys` adds the keys and ChatGPT tokens that the providers of the run resolve:
- the values of the provider key variables;
- the values of environment variables whose names `textutil.CredentialName` accepts;
- the values of the `KEY=value` lines in the hidden files (at most 64 KiB each, read by uio outside the sandbox).

`textutil.RedactSecrets` replaces them, longest first, with `[redacted NAME]`, along with their URL-encoded and base64-encoded forms, PEM private key blocks and well-known API token prefixes. It does so after binary output is handled and before the result is stored or sent. Values shorter than 8 characters, numbers and `true` or `false` stay.

When a command's output holds a file refusal and names a hidden path, `denialNote` tells the model that the sandbox hides secret files and that it should ask the user rather than look for a copy. The system prompt does not mention hidden files, because this note explains them when it matters. `delegate.Limits` carries the hidden patterns and roots, so a delegated `uio --file` of a hidden path is refused. `app.warnHidden` only warns a person who attaches one, because the person chose it.

**Delegation.** A `uio` inside the sandbox cannot open the database, read credentials or reach the provider. So `internal/delegate` lets it run outside the sandbox. Commands outside the sandbox lack the provider keys, so they delegate too.

**Delegation setup.**
- `bash.Tool.Launch` gives the supervisor uio's own environment. It sends the command's environment as JSON over the private `proceed` pipe, before the byte that releases the command. So the environment does not appear in the list of processes. For a sandboxed call, this is the policy's short environment with the policy's limits (readable and writable roots, network). Otherwise, it is uio's environment without the keys, with `Unlimited`. `Unlimited` skips the check below, because such a command could do anything that the started uio does.
- The supervisor makes a Unix socket pair. It keeps one end and passes the other to the command as descriptor 3, named by `UIO_DELEGATE_FD`.

**Delegation request.** A `uio` that starts with `UIO_DELEGATE_FD` set does these things:
- It makes a socket pair of its own. It sends one end over descriptor 3 with `SCM_RIGHTS`, so parallel requests each get their own stream.
- It keeps its own copy of that end until the supervisor confirms the request with a first frame, or for at most 30 seconds. The reason is that macOS can drop a socket that is still in transit once the sender closes its copy.
- On that stream, it sends its arguments, its working directory, whether standard input carries data and its environment without `UIO_DELEGATE_FD`. Then it sends standard input as frames.

**Delegation environment.**
- The supervisor of a sandboxed call keeps only the variables that set a setting. `config.EnvironmentVariables` lists them from the settings registry. The reason is that a variable such as `UIO_DATA_DIR` would choose what the started uio opens outside the sandbox.
- Outside the sandbox, the supervisor keeps the whole environment. So a subagent sees what it would see if the command had started it directly. The provider keys come from the supervisor's own environment underneath.

**Delegation check.** The supervisor checks the request with `app.delegationCheck`. Any program in the sandbox can write a request, not only uio. So the check works in this order:
1. It refuses arguments that `app.internalHelper` would select (`__supervise`, `__gocache`, `__packagecache` and `apply_patch`, for example, and `__fake_tool` in a test build), because the started binary would run them outside the sandbox.
2. It refuses arguments that do not parse, with the usage code 2.
3. The working directory must be inside a writable root.
4. Every `--file` and `--schema` file must be inside a readable or writable root.
5. `--trust` is refused, because only the user can trust a folder. `--output` is refused, because uio would write the file outside the sandbox. `--network` needs the network. `--set` accepts only the keys in `delegatedSettingKeys`, because other keys can widen the sandbox, run a command outside it or name another server.

**Project of the started uio.** The supervisor passes the writable roots of the call in `UIO_DELEGATE_REACH`. The project of the prompt must lie in one of them. `checkReach` checks the folder, also for a subagent that is continued in the folder it was started in, because a command can put a link in the place of that folder in the meantime. `checkLocated` checks the resolved project that discovery found, and instructions and project skills outside it are refused. `Build` checks the resolved root that the policy uses (`Options.Reach`). So a link that appears between the checks does not widen what the subagent's commands can reach. A folder in a repository that is larger than the writable root is refused too, because the subagent would get the whole repository.

**Delegation run.** The supervisor then starts uio with the arguments in that directory, as its own child and in its own process group. It streams standard output, standard error and the exit status back. The exit frame holds the code, followed by the signal's name. The code is 128 plus the signal number for a uio that a signal killed (`procinfo.ExitStatus`). The caller prints the name as `uio: killed by SIGNAL`.

The started uio finds the supervisor among its ancestors. The supervisor is the tool process that the run recorded for the call. So `recovery.AgentContext` admits the started uio as a subagent of the run under the usual rules, and stopping the call's process group stops it too. When the caller's stream closes first, for example at the call's timeout, the supervisor sends the started uio SIGTERM and, after 2 seconds (`procinfo.StopGrace`), SIGKILL.

A refused request exits 5, or 2 for arguments that do not parse, with an `error:` message. The profile allows `socketpair` and passing descriptors.

**Surface.** The settings and flags reach the sandbox like this:
- `sandbox.read_paths` and `sandbox.write_paths` reach `Build` with `~/` expanded. A path that does not exist is skipped, because a rule would let commands create it. `extraPaths` refuses a path that passes through a link inside a writable root or inside a folder that commands of any earlier run could change (`Options.OtherProjects`, [sandbox folders](storage.md#sandbox-folders)), because a command can make such a link lead anywhere. A built-in readable folder with such a link, such as one in a writable `~/.cache`, is left out instead. The global skills are left out in the same case. Links inside uio's own settings folder do not count, because commands cannot change them. A conversation does not continue in a folder that is reached through such a link (`checkPinned`), and it stores its folder without links.
- `--network` sets `sandbox.network` in `config.Overrides`. A settings file may write `true` and `false`, which loading turns into `on` and `off`.
- `prompt.SandboxSummary` describes the sandbox in one paragraph. The turn stores it as `ContextSettings.Sandbox`. It holds only what shapes a plan: where commands can write, the user's extra paths and the network. `denialNote` explains the rest when a command is refused. The system prompt carries it. `contextNotice` announces a change.
- `bash.Sandbox.denialNote` adds one line to a result whose output contains a common refusal message ("Operation not permitted", "Permission denied", "Read-only file system", or a resolver failure without network), whatever its case. The line names the setting that the user can change. A refused `bind` or `listen` comes before the messages about files, because only `sandbox.network = "on"` allows a local server.
- `config.Loaded.LoosenedSandbox` reads the project layer, and the trust question lists what it loosens.
- Trust in a project settings file is stored per resolved path with the SHA-256 of the bytes that uio loaded (`config.Loaded.ProjectHash`, the `trusted_settings` table). So a changed file, or a new file in a subfolder of a trusted directory, asks again. `usecase.confirm` asks one question for the directory and the file together when both need it.
- `sandbox.Describe` gives `uio status` and `uio doctor` the state, the problem and the gaps.
- `sandbox.IdleCaches` gives `uio cleanup` the private caches of projects without a turn for `sandbox.IdleCacheAge` and without a lease. Five days is the time after which Go removes unused build results. Commands can write in the private home, so the removal goes through `os.Root`, which follows no link out of it.
- `sandbox.Leftovers` gives `uio cleanup` two kinds of folders: project folders whose hash matches no stored conversation's project root, and the temporary, output and session folders of runs that `Store.ActiveRuns` does not list, when they are older than `runFolderAge` (30 minutes). A run can last without a limit, so the age of its folder does not show that it ended.
- The run's own temporary folder is removed with `sandbox.Remove` when the run ends. `sandbox.Remove` makes read-only folders writable when a plain removal fails. `GOFLAGS=-modcacherw` keeps Go's module cache in a private home removable.

Tests of the sandbox:
- `internal/sandbox/backend_test.go` runs real commands through `sandbox.Wrap`. It checks the file, signal, environment and network rules.
- `adversarial_test.go` tries the ways around these rules:
  - symbolic and hard links out of the project and onto protected files;
  - `..` paths;
  - replacing, moving and deleting protected paths (also with other capitals, because the disk usually ignores case);
  - the `.git` file of a linked work tree;
  - Git metadata such as `commondir` and submodule configuration, together with a Git workflow that must keep working;
  - uio's data and other projects' homes;
  - background and double-forked processes;
  - UDP and IPv6.
- `seatbelt_test.go` adds launchd jobs, cron, `at`, other processes' environment through `ps` and Apple Events.
- `internal/delegate` tests the stream protocol, refusals and stopping a started command whose caller went away.
- `e2e/sandbox_delegation_test.go` runs subagents from a sandboxed command, with piped input, and checks the refusals. It also checks that a command without the sandbox cannot read the provider key, while the subagent it starts still can.

## Safety boundary

Bash is enabled by default. Without the [shell sandbox](#shell-sandbox), it runs with the user's own OS permissions. So it can read, write and execute anything that the user can, including the network and files outside the current directory. `--help` and the README say so. A one-time notice on stderr also says so, at the first run with tools enabled and the sandbox off. A run with `--tools=off`, with the sandbox on or with quiet output neither prints the notice nor marks it as shown. With the sandbox on there is no notice, because keeping commands inside the project is the expected behaviour. Apart from the trust confirmation below, nothing asks for confirmation during a run.

- `--tools=off`, or `tools.enabled = false` in the config, revokes execution without changing the projection epoch. The tools stay declared. Every call gets a `not_run` refusal result without starting a supervisor ([requests and replay](requests-and-replay.md)). `--tools` wins over the config, but a subagent cannot re-enable tools that its root run disabled. uio reads the root's access from its admitted message.
- Prompts identify piped input and file contents as untrusted data. Each attachment sits in a frame such as `<attachment-7f3a9c name="notes.txt">`, where the 6 hexadecimal characters are random per message and never occur in the content. So a file cannot close its own frame and write a fake request. The frames come before the request label, so the real request always ends the message. This is guidance, not protection against prompt injection.
- The [shell sandbox](#shell-sandbox) is the boundary that the operating system enforces. It is on by default (`sandbox.enabled`). uio does not present any command-string filter as a security boundary.
- Data directory permissions are `0700`. Database and capture files use `0600`. uio checks the same for the WAL and SHM files of the database (the write-ahead log and shared-memory files of SQLite). uio validates existing paths and permissions. It rejects an unsafe symlink placement instead of following a data path that an attacker controls.
- Retention limits the sensitive content that uio stores. Tool commands and output may still contain secrets. So the guarantees about credential logging inside uio do not extend to arbitrary tool output.
- Process supervision and shared budgets improve reliability. They do not contain descendants that detach on purpose, or programs that bypass the supported nested CLI path.

[Technical index](README.md) | [User documentation](../README.md)
