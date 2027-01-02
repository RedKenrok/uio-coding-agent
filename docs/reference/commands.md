# Commands

Examples use the installed `uio`. In a source checkout, use `./bin/uio`. `uio help` prints the command overview, and `uio help COMMAND` explains one command. `uio help prompt` lists every prompt option. `-h` and `--help` are aliases, so `uio settings --help` equals `uio help settings`. A one-word prompt "help" needs `uio -- help`.

`uio help TOPIC` explains a subject that is not a command. The overview lists the topics after the commands:

- `environment`: every environment variable and its precedence.
- `exit-codes`: each code, its cause and what a script should do.
- `files`: the locations of settings, data, credentials and skills.
- `providers`: the built-in providers, their credentials and how to add a custom endpoint.
- `project`: `AGENTS.md`, skills and `/skill:NAME`.
- `permissions`: Bash, trust and `--tools=off`.
- `json`: which commands accept `--json` and their top-level fields.

`uio help json COMMAND` lists the fields of one command's result. A word that is neither a command nor a topic exits 2. The error names the nearest command or topic, such as `did you mean status?`. Several unquoted words get the same error when the first word is close to a command word. For example, a misspelled `status` followed by more words suggests `uio status`. A single word is still sent as a prompt.

## Command list

Generated from the command table; `uio help COMMAND` prints the same forms with details.

| Command | Purpose |
| --- | --- |
| `uio "PROMPT"`<br>`uio -- PROMPT WORDS`<br>`uio --edit ["PROMPT"]`<br>`uio --edit-file PATH` | Send a turn to the conversation attached to this shell. |
| `uio status [-c REF] [--files] [--instructions] [--json]`<br>`uio status [-c REF] --requests [--json]`<br>`uio status [-c REF] --refresh [--json]` | Show the attached conversation, context use and cost. |
| `uio name NAME [-c REF] [--json]` | Name the attached conversation, or rename it. |
| `uio clear [--json]` | Attach this shell to a new, empty conversation. |
| `uio continue REF \| - [--json]`<br>`uio continue --last [--json]` | Attach this shell to a conversation. |
| `uio list [--project] [--json]`<br>`uio list --active [--name NAME] [--project] [--json]` | List conversations or active runs. |
| `uio history [-c REF] [--reasoning] [--after EVENT_ID] [--limit N] [--json]`<br>`uio history --events [-c REF] [--settings] [--run RUN_ID] [--after EVENT_ID] [--limit N] [--json]`<br>`uio history --runs [REF...] [--json]`<br>`uio history --runs --run RUN_ID [REF] [--json]` | Print a conversation's turns, events or runs. |
| `uio last [-c REF] [--run RUN_ID] [--json]` | Print the last successful answer. |
| `uio usage [--by day\|week\|month\|model\|project] [--since AGE\|DATE] [--json]`<br>`uio usage cache [--json]` | Total tokens and cost across conversations. |
| `uio search [-c REF] QUERY [--project] [--commands] [--after CURSOR] [--limit N] [--json]` | Find the conversations where something was discussed. |
| `uio fork [NAME] [-c REF] [--at EVENT_ID] [--here] [--json]` | Branch at a completed run and attach to the branch. |
| `uio retry [-c REF] [--repeat] [--expect RUN_ID] [--wait \| --wait=SECONDS] [--output FILE] [--trust] [--tools \| --tools=off] [--set KEY=VALUE] [--network] [--max-steps N] [--max-tokens N] [--timeout SECONDS] [--json \| --json-stream]` | Send the latest prompt again as a new run. |
| `uio compact [-c REF] [--json] ["FOCUS"]` | Compact the attached conversation now. |
| `uio undo [-c REF] [--run RUN_ID] [--dry-run] [--force] [--json] [-- PATH...]` | Restore the files as they were before the latest run. |
| `uio diff [-c REF] [--run RUN_ID] [--stat \| --name-only [-z]] [--json] [-- PATH...]`<br>`uio diff [-c REF] --all [--stat \| --name-only [-z]] [--json] [-- PATH...]`<br>`uio diff [-c REF] --since RUN_ID [--until RUN_ID] [--stat \| --name-only [-z]] [--json] [-- PATH...]` | Show the file changes of runs as a patch. |
| `uio redo [-c REF] [--run RUN_ID] [--dry-run] [--force] [--json] [-- PATH...]` | Take back the latest undo. |
| `uio rewind [-c REF] [--run RUN_ID] [--dry-run] [--force] [--json]` | Undo a run and fork the conversation before it. |
| `uio delete REF [--purge] [--json]` | Delete a conversation until cleanup purges it. |
| `uio restore ID [NAME] [--json]` | Restore a deleted conversation. |
| `uio cleanup [--older-than AGE\|DATE] [--dry-run] [--json]`<br>`uio cleanup --forget-folder DIR [--json]` | Remove old conversations and stale usage records. |
| `uio trust [list] [--json]`<br>`uio trust remove DIR [--json]` | List trusted directories or stop trusting one. |
| `uio models [PROVIDER] [--json]`<br>`uio models refresh [PROVIDER] [--json]` | List models and effort levels, or refresh model lists. |
| `uio settings describe [--all] [--json]`<br>`uio settings [-c REF] [--all] [get KEY] [--json]`<br>`uio settings set [--scope user\|project] KEY VALUE [KEY VALUE...] [--json]`<br>`uio settings add [--scope user\|project] KEY VALUE [--json]`<br>`uio settings remove [--scope user\|project] KEY VALUE [--json]`<br>`uio settings unset [--scope user\|project] KEY [--json]` | Inspect settings and their origins, or change one. |
| `uio doctor [--json]` | Check shell continuity, project, paths, credentials and Bash commands. |
| `uio login PROVIDER [--port N] [--no-browser] [--json]` | Sign in to a subscription provider. |
| `uio logout PROVIDER [--json]` | Remove a stored provider sign-in. |
| `uio init zsh\|bash\|fish` | Print shell integration script for zsh, bash or fish. |
| `uio apply_patch [--check] [--allow-outside] [PATCH]`<br>`apply_patch [--check] [--allow-outside] [PATCH]` | Edit files with a patch; Bash runs also find it when tools.apply_patch is true. |
| `uio help [COMMAND \| TOPIC]`<br>`uio help json COMMAND` | Show the overview or explain one command or topic. |
| `uio --version [--verbose] [--json]` | Print the version. |

## Prompt options

Generated from the command table (`uio help prompt`).

```text
uio "PROMPT"
uio -- PROMPT WORDS
uio --edit ["PROMPT"]
uio --edit-file PATH

Send a turn to the conversation attached to this shell. A one-word prompt that
is also a command word needs --, for example: uio -- status

Which conversation:
  --new                 start a new conversation for this prompt only
  --name NAME           continue or create the conversation named NAME
  -c, --conversation REF
                        use another conversation for this prompt only

Kept until another prompt changes them:
  --model MODEL         provider/model of this conversation
  --effort LEVEL        reasoning effort of this conversation
  --subagent-model MODEL, --subagent-effort LEVEL
                        starting choice for the subagents of this conversation

Kept for the whole conversation when they are on its first prompt, and for one
prompt only on a later one:
  --tools               turn Bash on, whatever the settings or the first prompt
                        chose (use --tools=off to turn it off)
  --network             let sandboxed commands use the proxy network (use
                        --network=on for full access)
  --max-steps N, --max-tokens N, --timeout SECONDS
                        bound each prompt; 0 means no limit, which is the
                        default
  -q, --quiet           show only the final answer
  -v, --verbose         show full commands, their output and timings
  --set KEY=VALUE       override one setting (repeatable), for example
                        --set checks.commands=; model and effort settings are
                        kept like their flags, retention settings never

For this prompt only:
  -e, --edit            write the prompt in VISUAL, EDITOR or the first
                        available of nano, pico, vim and vi, starting with
                        PROMPT when given; an empty file sends nothing and
                        exits 2
  --edit-file PATH      edit and send a prompt that uio saved because it could
                        not send it
  -f, --file PATH       attach PATH, PATH:N or PATH:N-M (repeatable)
  --references          attach @path or @{path with spaces}:N-M, escape with @@
  --no-stdin            leave standard input unread, for example in a
                        while read loop
  --schema FILE         end the run with one JSON value that matches the JSON
                        Schema in FILE, or inline when it starts with {; it
                        alone is printed on stdout, and a mismatch exits 7
  --output FILE         write the final answer atomically to FILE on exit 0;
                        with --json, a failed run prints its result to stdout
  --json                print the result envelope as JSON
  --json-stream         print one JSON event per line while the run works,
                        ending with the same result (uio help json)
  --wait, --wait=SECONDS
                        wait up to SECONDS (default 60) for a busy conversation
  --dry-run             preview conversation, model, sources, attachments,
                        sandbox, hooks, limits and trust without sending anything

Remembered for the folder:
  --trust               trust the directory and its settings file without asking

The output of uio status names what a conversation started with. Start the prompt
with /skill:NAME to use a discovered skill. A busy conversation exits 3; run
parallel work in separate named conversations:
  uio --name lexer '...' & uio --name parser '...' & wait
```

## References and options

[How long a flag counts](../configuration.md#how-long-a-flag-counts) explains which prompt flags stick to the conversation. `--tools` means `--tools=on`, as `--network` means `--network=proxy`. The value needs the `=`.

`REF` is an exact name, an exact ID or an unambiguous ID prefix. IDs take precedence over names. uio refuses a name that equals a full ID or collides with a live ID prefix. `restore` resolves only the IDs and prefixes of deleted conversations (tombstones), so a released name cannot select the wrong conversation.

Flags accept `--name=value`, attached short values (`-cREF`, `-fPATH`) and grouped short booleans (`-qv`). The `=` form also accepts values that start with `-`.

The global options are `help`, `--help` and `--version`. Every command except `help` and `apply_patch` accepts `--json`; see [JSON](json.md). `-c`, `--new` and `--name` are mutually exclusive. A subagent may select stricter limits. It cannot raise its root's limits or re-enable tools its root disabled.

`--version --verbose` prints the linked SQLite version, Go runtime, target architecture, source revision, database schema, renderer and tool schema versions. It does not open the database. The current database schema is version 36, the tool schema is version 3 and the renderer is version 2.

### Attachment selection

See [file references and line ranges](../input-output.md#file-references-and-line-ranges) for quoting, escapes and examples. These rules apply to a range:

- A range selects complete UTF-8 lines. Lines are numbered from 1, and the last requested line is included.
- LF and CRLF end lines. A final line needs no newline. An empty file has no lines. A trailing newline does not start another line.
- Missing lines, invalid ranges, unsupported files and inaccessible references exit 2 before a turn starts.

Attachments are ordered as follows: explicit files first, then inline references in prompt order, then piped input. Identical selections of the same resolved path share one attachment at the first position. Its name includes the source spelling and range.

These limits apply:

- The prompt, the selected text and the piped text share a 1 MiB input limit.
- All ranges together may scan up to 64 MiB per invocation, including skipped lines.
- Whole images and PDFs keep their separate limits.

### Distinguishing commands from prompts

A prompt is either exactly one positional argument (normally a quoted string) or everything after `--`. Several unquoted words before any `--` are a usage error. uio never guesses:

```text
$ uio fix the tests
error: quote the prompt or put it after --: uio "fix the tests"   uio -- fix the tests
```

uio recognises a subcommand only when the first argument is exactly a command word. Each subcommand enforces its exact arity (the number of arguments it accepts). So `uio clear the cache` is an error rather than a `clear`, and `uio "clear the cache"` is a prompt. The shell removes quotes before `uio` sees them. So a one-word prompt that equals a command word must use `--`: `uio -- status`. A command word after options, such as `uio -c X diff`, is refused with exit 2 rather than sent as a prompt.

With no prompt and stdin attached to a terminal, `uio` prints `status` plus a one-line usage hint.

### Running prompts in parallel

A conversation runs one prompt at a time. A second prompt for a busy conversation fails with exit 3 unless `--wait` or `--wait=SECONDS` is passed. For sequential work, use the shell: `uio "first" && uio "second"`. For parallel work, use separate conversations. The `--name` option makes this convenient:

```bash
uio --name lexer "investigate the lexer" & uio --name parser "investigate the parser" & wait
uio --name lexer "now propose a fix"      # follow-up in the same named conversation
```

### Shell composition

- No `--temporary`: unnamed, unattached conversations are pruned by the retention policy, which gives the same result without a second conversation type.
- No interactive picker: `uio list` prints conversations; you pick by running `uio continue REF`.
- No `export`, no `spawn`, no parallel-run command: `> file`, `&` and `wait` already do these.


## Command reference

Generated from the command table (`uio help COMMAND`).

### `status`

```text
uio status [-c REF] [--files] [--instructions] [--json]
uio status [-c REF] --requests [--json]
uio status [-c REF] --refresh [--json]
```

```
Show the conversation attached to this shell, or the one -c names, including
the flags it started with, its estimated context use, instruction file state, token totals and cost. The
report reads stored data only; it sends nothing to the provider.

  -c, --conversation REF  inspect this conversation instead of the attached one
  --files                 list retained attachments with type and estimated tokens
  --instructions          list the instructions files and the listed and requested skills
  --requests              list each model request of the conversation and its subagents
  --refresh               append the current AGENTS.md files as a notice on the next
                          prompt without rewriting the cached prompt prefix
  --json                  print the report as JSON
```

### `name`

```text
uio name NAME [-c REF] [--json]
```

```
Name the attached conversation, or the one -c names, or rename it.
```

### `clear`

```text
uio clear [--json]
```

```
Attach this shell to a new, empty conversation. The previous one is kept.
```

### `continue`

```text
uio continue REF | - [--json]
uio continue --last [--json]
```

```
Attach this shell to conversation REF. "-" returns to the previously attached
conversation. "--last" attaches the most recently active conversation of the
current project. Use uio list to see recent conversations.
```

### `list`

```text
uio list [--project] [--json]
uio list --active [--name NAME] [--project] [--json]
```

```
List conversations, most recently active first. --project keeps only those
started in this Git worktree or, outside Git, in or below this directory.

  --active        show a read-only snapshot of active runs instead
  --name NAME     with --active, filter by exact conversation name
```

### `history`

```text
uio history [-c REF] [--reasoning] [--after EVENT_ID] [--limit N] [--json]
uio history --events [-c REF] [--settings] [--run RUN_ID] [--after EVENT_ID] [--limit N] [--json]
uio history --runs [REF...] [--json]
uio history --runs --run RUN_ID [REF] [--json]
```

```
Print the user and assistant turns of the attached conversation, or of the one
-c names. --reasoning shows the stored reasoning before each answer. Use
--after EVENT_ID and --limit N to page through turns or events.

  --events      print operational events and the event IDs that fork --at
                accepts, with each message's settings digest; --settings
                expands the full settings snapshot; --run limits to one run
  --runs        print one row per run, with its model, effort, tokens, cost,
                time, check results and answer; several references compare
                conversations, such as forks answered by different models.
                Add --run RUN_ID to inspect one run read-only without recovery
```

### `last`

```text
uio last [-c REF] [--run RUN_ID] [--json]
```

```
Print only the last successful prompt's answer, as for redirected output.
A newer unfinished or unsuccessful prompt causes a warning on stderr.
Use --run with an ID or unique prefix from uio history --runs to select an
exact answer. With --schema the answer is the accepted compact JSON value.

  uio last > design.md
```

### `usage`

```text
uio usage [--by day|week|month|model|project] [--since AGE|DATE] [--json]
uio usage cache [--json]
```

```
Total the tokens and estimated cost of every model request, failed ones
included, in all conversations of the data directory: today, this week (from
Monday), this month and everything stored. --by lists one row per day, week,
month, model or project, newest period first. --since counts from a date such
as 2026-12-01 or an age such as 12h, 7d or 2w. Purged conversations leave their
request records behind until cleanup removes them.

cache totals the input tokens instead by why each request missed the prompt
cache. Use uio status --requests [-c REF] for one conversation's requests.
```

### `search`

```text
uio search [-c REF] QUERY [--project] [--commands] [--after CURSOR] [--limit N] [--json]
```

```
Find conversations whose user messages, answers or names mention every word of
QUERY, without regard to case. A phrase in double quotes must appear as written:
  uio search '"rate limit" retry'
With -c REF, list every match in that one conversation with event IDs ready for
  uio fork --at EVENT_ID
--commands searches the Bash commands that runs sent instead. Command output
and apply_patch edits are never searched.

  -c, --conversation REF  list every match inside one conversation
  --project               only conversations started in the current project
  --commands              search Bash commands instead of messages and names
  --after CURSOR          page strictly after CURSOR (conversation or event ID)
  --limit N               return at most N matches (default 20)
```

### `fork`

```text
uio fork [NAME] [-c REF] [--at EVENT_ID] [--here] [--json]
```

```
Branch the attached conversation, or the one -c names, at its latest completed run and attach this
shell to the branch. With --at, the branch keeps the history through the last
completed run at or before EVENT_ID: a run_finished ID keeps that run, and the
ID of any other event, such as one from uio search, branches right before its run.
With --here, the branch moves to the invoking folder and its project; its first
prompt adds a notice with the new project's instructions, skills and sandbox rules
after the inherited history, and requires trust for the new folder.
```

### `retry`

```text
uio retry [-c REF] [--repeat] [--expect RUN_ID] [--wait | --wait=SECONDS] [--output FILE] [--trust] [--tools | --tools=off] [--set KEY=VALUE] [--network] [--max-steps N] [--max-tokens N] [--timeout SECONDS] [--json | --json-stream]
```

```
Send the latest prompt of the attached conversation, or the one -c names, again
as a new run. It reuses the stored text, piped input, attached files and
--schema exactly; it reads no files and no standard input. The earlier attempt
stays in the history, so the model sees what it already did.

  --repeat         also send it when the earlier attempt completed, ran
                   commands, started subagents, ran checks or hooks, or was
                   finished by recovery
  --expect RUN_ID  retry only when the latest run matches RUN_ID under the lease
  --wait, --wait=SECONDS
                   wait up to SECONDS (default 60) for a busy conversation
  --output FILE    write the final answer atomically to FILE on exit 0
  --trust          trust the conversation's folder, as for a prompt
  --json-stream    print one JSON event per line while the run works

Without --repeat, retry only sends a prompt whose run failed, stopped or was
interrupted before it ran anything. It keeps stricter limits of the earlier
run: no tools, fewer steps, fewer tokens, a shorter timeout and less network.
--tools, --network and the limit flags lift these for this run. Extra access
that a flag gave to the earlier run alone is not renewed. The values that the
conversation started with apply as for a prompt, and flags of a retry never
change them. It never undoes files or reruns old tool calls. To change the
model or the input, send a new prompt instead.
```

### `compact`

```text
uio compact [-c REF] [--json] ["FOCUS"]
```

```
Compact the attached conversation, or the one -c names, now: summarize its
history and continue from the summary, the latest user message and the latest
steps, as a run does by itself when its context window fills. Pass an optional
FOCUS note to tell the model what details to keep, such as
"keep the migration findings". Use it before a long pause while the provider
still caches the history so the summary reads it from the cache.
```

### `undo`

```text
uio undo [-c REF] [--run RUN_ID] [--dry-run] [--force] [--json] [-- PATH...]
```

```
Put the project's files back as they were before the latest run of the attached
conversation with changes still in place. Without paths, undo all remaining files.
After --, give literal project-relative files or directories from that run.
A conflict keeps all files and exits 11. Review the diff before forcing.
Recovered or overlapping snapshots need both --run and --force.

  --run RUN_ID   undo this run, from uio history --runs; refused while a later
                 run that is not undone changed the same files
  --dry-run      list what would change and change nothing
  --force        also restore files that changed after the run, which loses
                 those later changes

Undo needs Git. It does not restore ignored files, changes outside the project,
or effects outside the machine, and it never moves a branch: when the run made
commits, it lists them and prints the git reset command. The conversation keeps
the run; the next prompt tells the model which files changed back.
```

### `diff`

```text
uio diff [-c REF] [--run RUN_ID] [--stat | --name-only [-z]] [--json] [-- PATH...]
uio diff [-c REF] --all [--stat | --name-only [-z]] [--json] [-- PATH...]
uio diff [-c REF] --since RUN_ID [--until RUN_ID] [--stat | --name-only [-z]] [--json] [-- PATH...]
```

```
Print the file changes of the run that uio undo would restore next as a unified
diff, with paths relative to the project root. Notes go to stderr, so stdout
holds only the patch: uio diff | less, or uio diff > run.patch.

  --run RUN_ID     show the full original patch, even after a partial undo.
                   Without --run, show only changes still in place.
  --all            combine every completed run of the conversation
  --since RUN_ID   combine from this run to the latest, or to --until RUN_ID
  --stat           show changed lines per file instead of the patch
  --name-only      show only the changed file names
  -z               with --name-only, end each raw path with a NUL byte

A combined view shows each file from before the first run that changed it to
after the last one. It leaves out undone files and edits to other files between
prompts. When something else changed a file between two of the runs, it shows
no patch and exits 11; view each run with --run instead.

After --, give literal project-relative files or folders to limit the view.
It covers the same files as undo: no ignored files and no files larger than
10 MiB. Snapshots show what changed during a run, not who changed it. Commits
the run made are in git log.
```

### `redo`

```text
uio redo [-c REF] [--run RUN_ID] [--dry-run] [--force] [--json] [-- PATH...]
```

```
Put back the latest outstanding undo group. After --, select literal files or
directories relative to the project root in that run. Use the same
rule: a conflict keeps all files and exits 11. Recovered or overlapping
snapshots need both --run and --force.

  --run RUN_ID   select this run instead of the latest undo group
  --dry-run      list what would change and change nothing
  --force        also change files that changed after the undo
```

### `rewind`

```text
uio rewind [-c REF] [--run RUN_ID] [--dry-run] [--force] [--json]
```

```
Restore the project's files to their state before the latest run (or RUN_ID),
using the same conflict checks as uio undo, then fork the conversation at the
boundary before that run and attach this shell to the fork. The parent
conversation keeps the old branch so nothing is lost. A conflict leaves both
files and conversation unchanged and exits 11.

  --run RUN_ID   rewind this run, from uio history --runs
  --dry-run      show the files that would change and the fork point without
                 changing files or creating a fork
  --force        also restore files that changed after the run
```

### `delete`

```text
uio delete REF [--purge] [--json]
```

```
Delete a conversation. It can be restored until cleanup purges it.
--purge removes it and its subagents from storage now, without undo, and
overwrites what it frees. REF may also be the ID of a deleted conversation.
History a fork inherited stays in its parent; a conversation with forks is
refused until they are purged.
```

### `restore`

```text
uio restore ID [NAME] [--json]
```

```
Restore a deleted conversation before cleanup purges it. NAME renames it; an
empty NAME ('') restores it without a name.
```

### `cleanup`

```text
uio cleanup [--older-than AGE|DATE] [--dry-run] [--json]
uio cleanup --forget-folder DIR [--json]
```

```
Remove conversations without a new turn for retention.inactive_days (30), named
or not, deleted conversations after retention.deleted_days (7), and the request
records that purged conversations left behind for uio usage. The conversation
pass also runs by itself after prompts. Reading, renaming or forking a
conversation does not extend its life; only a new turn does.

Also remove the private Go, npm and Cargo caches of projects without a new turn
for 5 days, or for the AGE of --older-than when that is shorter. Commands fill
them again.

  --older-than AGE   use AGE instead of both settings, such as 12h, 7d or 2w,
                     or a date such as 2026-12-01; 0 removes every
                     conversation that nothing protects, and limits removed
                     usage records to those older than AGE
  --forget-folder DIR
                     clean up nothing; only follow the links in DIR again.
                     uio does not follow links in a folder that sandboxed
                     commands could change in an earlier run. Check first
                     that the links in DIR are yours
  --dry-run          report what would be removed and change nothing

Running prompts, the conversation of a live shell, linked subagent runs and
conversations a surviving fork reads from are kept, and counted by reason.
```

### `trust`

```text
uio trust [list] [--json]
uio trust remove DIR [--json]
```

```
List trusted directories, or stop trusting DIR and the settings files below
it. The first prompt with tools in a new directory asks whether to trust it;
--trust answers yes up front.
```

### `models`

```text
uio models [PROVIDER] [--json]
uio models refresh [PROVIDER] [--json]
```

```
List available models with their effort levels, context window and where
those come from. Listing first refreshes each provider's saved model list when
it can. refresh only updates the saved lists, of every provider or of
PROVIDER, and says why a provider failed. A context shown as unknown is set
with: uio settings set 'models."PROVIDER/MODEL".context_window' TOKENS
```

### `settings`

```text
uio settings describe [--all] [--json]
uio settings [-c REF] [--all] [get KEY] [--json]
uio settings set [--scope user|project] KEY VALUE [KEY VALUE...] [--json]
uio settings add [--scope user|project] KEY VALUE [--json]
uio settings remove [--scope user|project] KEY VALUE [--json]
uio settings unset [--scope user|project] KEY [--json]
```

```
describe lists every setting grouped by area, with what it does and its
current value, to find a key by its purpose; --all adds the provider and
model record fields. Plain "uio settings" shows each value and where it comes
from. get KEY explains one setting: its default, the choices or range it
accepts and an example. It also explains a provider or model field before the
record exists, such as providers.local.base_url.

set saves values to your user settings, or to the project with --scope
project; add appends one item to a list setting without splitting on commas;
remove deletes one item from a list setting; unset removes a setting so the
inherited value applies again. Several pairs are saved together and checked
once, which creates a provider:
  uio settings set providers.local.protocol openai-chat \
    providers.local.base_url http://localhost:11434/v1

Values are typed plainly: text as is, true or false, numbers, lists as
comma-separated items and maps as name=value pairs, for example:
  uio settings set effort high
  uio settings set tools.executable_hints git,gh
  uio settings add sandbox.allowed_domains api.example.com

The prompt flags --model, --effort, --subagent-model, --subagent-effort,
--max-steps, --max-tokens, --timeout, --tools, --set and --network show
the settings a prompt with those flags would use. With -c REF, "conversation
start" marks a value that a flag of its first prompt chose.
```

### `doctor`

```text
uio doctor [--json]
```

```
Check shell continuity, the project, configuration and data folders, which
provider credentials are available, and which commands the model is told about
are on PATH. Doctor never runs those commands or changes anything.
```

### `login`

```text
uio login PROVIDER [--port N] [--no-browser] [--json]
```

```
Sign in to a subscription provider. Supported provider: chatgpt.

  --port N       listen for the OAuth callback on 127.0.0.1:N (for ssh -L)
  --no-browser   do not launch a browser; accept a pasted callback URL instead
```

### `logout`

```text
uio logout PROVIDER [--json]
```

```
Remove the stored sign-in for PROVIDER. Supported provider: chatgpt.
```

### `init`

```text
uio init zsh|bash|fish
```

```
Print a shell profile snippet that loads per-subcommand completions and defines
a fast uio_prompt function showing the attached conversation's name or short ID.

  eval "$(uio init zsh)"
  eval "$(uio init bash)"
  uio init fish | source
```

### `apply_patch`

```text
uio apply_patch [--check] [--allow-outside] [PATCH]
apply_patch [--check] [--allow-outside] [PATCH]
```

```
Edit files with a patch given as the argument or on stdin. Every edit must fit
its file at exactly one place, or nothing is written. --check reports without
writing. Paths must stay inside the project (the folder with .git above the
working directory); --allow-outside lifts that. Exit 0: applied; 1: does not
fit the files; 2: unreadable patch or a path outside the project.

Format apply_patch (several files, add, delete, move):
  apply_patch <<'EOF'
  *** Begin Patch
  *** Update File: src/calc.py
  @@ def multiply(a, b):
  -    return a + b
  +    return a * b
  *** Add File: docs/notes.md
  +first line
  *** Delete File: old.txt
  *** End Patch
  EOF
  Lines start with a space (unchanged), - (removed) or + (added). An @@ line
  may name the function or class to search in. Hunks of a file go in file
  order. *** Move to: NEW after *** Update File: renames the file.

Format search_replace (exact replacements):
  apply_patch <<'EOF'
  src/calc.py
  <<<<<<< SEARCH
      return a + b
  =======
      return a * b
  >>>>>>> REPLACE
  EOF
  The SEARCH part must match the file exactly once: whole lines, or part of
  one line. An empty SEARCH part creates a new file. Repeat path and block
  for more edits.

A unified diff, as git diff prints it, works too; line numbers are ignored.

Trailing whitespace, Unicode quotes and dashes, and one uniform indentation
change are tolerated and reported. Do not read a file back after a patch that
applied: a patch that does not fit fails and names the closest lines.
```

### `help`

```text
uio help [COMMAND | TOPIC]
uio help json COMMAND
```

```
Show the command overview, details for one command, or a topic such as
environment, exit-codes, files, providers, project, permissions or json.
"json COMMAND" lists the fields of that command's --json result. -h and
--help work too.
```

### `version`

```text
uio --version [--verbose] [--json]
```

```
Print the version. --verbose adds build, runtime and schema details.
```

## Additional command forms

These forms report and behave as follows:

- `clear`, `continue REF`, `name`, `fork`, `delete` and `restore` report what changed in one sentence, such as `Deleted demo (01a10b2cd102). Undo with: uio restore 01a10b2cd102`. With `--json` they print `{"conversation":{"id","name"}}` instead.
- `delete --purge` resolves a live reference first, then a deleted ID or prefix. It reports `Purged demo (01a10b2cd102). This cannot be undone.` The report also:
  - adds the parent that keeps a purged fork's inherited history;
  - says when the write-ahead log still holds removed content;
  - names the upgrade copy of the database that still holds the conversation, and the date until which it does.
- `trust` lists directories under a heading and says when there are none. `trust remove DIR` confirms.
- `cleanup` prints these lines, in order:
  - The purged conversations, up to 20, with a summary of the rest.
  - One line per reason that kept conversations old enough to go, such as `3 kept: attached to a running shell.`
  - The database size before and after, such as `Freed 412 MB (1.3 GB to 0.9 GB).` When another process kept the file from shrinking yet, a second line follows: `Space returns once no other uio is reading.` A dry run prints `Database size: 1.3 GB.` instead.
  - `Removed 2 unused shell sandbox folders.` when it removes shell sandbox folders (`Would remove` on a dry run).
  - `Removed 3 request records of purged conversations.` when purged conversations left usage records behind (`Would remove` on a dry run).
  - The size of the undo snapshots, such as `File snapshots for undo: 12 MB.`, when snapshots exist.
- `--version --verbose` prints one `name: value` line per build detail.
- A reference that matches nothing reports the reference and suggests `uio list`.
- A command that needs a conversation, such as `history`, exits 2 when the shell has none. The error is `no conversation is attached to this shell; start one with uio "PROMPT", or pick one from "uio list"`. When `-c REF` matches nothing, the error names the reference.
- `status`, `name`, `history`, `last`, `search`, `fork`, `retry`, `compact`, `undo`, `diff`, `redo`, `rewind` and `settings` accept `-c REF`. It makes them act on another conversation than the attached one.

These forms print and accept the following:

- `history --events` prints operational events and completed fork boundaries, one per line. Each line starts with its short event ID.
- `history --reasoning` prints the transcript with each request's stored reasoning. The reasoning comes before the answer and tool calls, in the metadata colour. When only the count is known, it prints `(reasoning not available, N tokens)`, or `(no reasoning)` for zero. `output.reasoning_summary` makes OpenAI models return a summary. `--reasoning` applies only to the transcript.
- `history --runs [REF...]` prints one row per run of each named conversation, including recorded project check results. Without REF it uses the attached conversation. The rows include runs inherited through a fork, labelled `(inherited)`. A row has these columns: model, effort, status, time, steps, tool calls, failed tool calls, uncached input, output, reasoning tokens, cache read with its share, cost and the first 80 columns of the final answer. Several references print one block each, with the columns of all blocks aligned. `history --runs` takes its conversations as arguments. The other views take `-c REF`.
- `status --requests [-c REF]` prints one row per settled model request of conversation REF, failed and interrupted ones included, and a total row. The columns are turn, step, input, cache read, cache write, read share, output, reasoning tokens, time, output tokens per second, estimated cost and cache miss reason.
- `usage cache` totals every stored request of the data directory by cache miss reason. The [conversations guide](../conversations.md#prompt-cache) explains the reasons. See [JSON](json.md) for both usage forms.
- `restore ID [NAME]` resolves the IDs of deleted conversations only. An explicit empty NAME clears the name.
- `trust` with no argument lists trusted directories, as does `trust list`. `trust remove DIR` revokes trust.
- `cleanup --dry-run` reports without purging.
- `cleanup --older-than AGE|DATE` replaces both `retention.inactive_days` and `retention.deleted_days` for one pass, limits removed usage records to those older than `AGE|DATE`, and vacuums the whole free list. An age is a whole number with the unit `h`, `d` or `w` (`12h`, `7d`, `2w`), or `0`. A date looks like `2026-12-01`. `0` removes every conversation that nothing protects. An age below five days also applies to the private caches of Go, npm and Cargo, so `0` removes those of every project without an unfinished run.
- `cleanup --json` prints the report described in [JSON](json.md#conversation-commands).
- `gc`, `ps`, `ls` and `context` are not command words. Given alone, they exit 2 and name the replacement command. `uio -- gc` sends the word as a prompt.
- `login PROVIDER` and `logout PROVIDER` currently accept `chatgpt`.

`settings` and its subcommands print the following:

- `settings` prints `User settings: PATH` and `Project settings: PATH`, a blank line, then one `key = value` line per setting. The project path reads `none` when no project file is selected, and `(not created)` when the file is missing.
- A source follows a value only when the value is not the built-in default. The source is `(user)`, `(project)`, `(environment UIO_X)`, `(flag --x)`, `(conversation start --x)`, `(this conversation)` or `(parent run)`. A value from the start of the conversation also names what it hides in the settings files, such as `(conversation start --max-steps, hides 7 in the user settings)`.
- Provider and model records (`providers.*`, `models.*`) are hidden in text and JSON unless `--all` is given. When they are hidden, plain text ends with a line that points to `settings describe` and `--all`.
- `settings describe` lists every everyday key, grouped by its first part (top level, `checks`, `hooks`, `input`, `limits`, `output`, `retention`, `sandbox`, `subagents`, `tools`). Each key has one line with its current value and summary. With `--all`, it also lists every provider and model record field, written as `providers.NAME.FIELD` and `models."PROVIDER/MODEL".FIELD`. `settings describe` changes only the text form. Its JSON equals that of `settings`.
- `settings get KEY` prints the line and the summary. When available, it also prints `default:`, `choices:` or the range, `unit:` and details. It ends with an `example:` line: a `uio settings set` command for that key with a valid value of its type, quoted for the shell where needed.
- `settings get KEY` also explains a field of a provider or model record that does not exist yet, such as `providers.local.base_url`. It then says that setting the record's fields creates the record.
- An unknown key exits 2 and names the nearest key, for example `unknown setting "limits.max_step"; did you mean limits.max_steps?`. For a record field, the message keeps the record name that the user typed.
- After `set` or `unset`, stderr reports `uio: KEY is still overridden by SOURCE` when another layer still masks the key.

Settings inspection and writes work as follows:

- `settings [get KEY]` inspects defaults and origins.
- `set KEY VALUE [KEY VALUE...]` and `unset KEY` write user scope, or project scope with `--scope project`. `--scope user` is explicit user scope.
- Several pairs are written together, and uio validates the file once after all of them. So one command can create a provider record with all its required fields. A provider record without `protocol` or `base_url` is refused. The error names the missing fields and shows the command.
- Scoped inspection can select `-c REF`. Model, effort, child selection, limits, tools and output overrides are prospective: they show what a later run would use, and uio does not write them.
- Settings writes cannot mix with prospective run overrides.
- With `--json`, a write prints the same object as `settings`.

See [settings](settings.md) and [settings JSON](settings-json.md).

`models` and `doctor` behave as follows:

- `models [PROVIDER]` refreshes the enabled selected providers before it lists them. It can fall back successfully. When a named provider, or any custom provider, has no saved list after a failed refresh, stderr names the reason and says to run `uio models refresh PROVIDER`. Without a named provider, a server whose socket has no listener only gets `PROVIDER is offline`, and a provider without a key or sign-in gets no message. Other failures share one line that names the providers.
- The `SOURCE` column reads `built-in`, `provider list`, `configured` or `listed by provider` (an ID without limits). It adds `context configured` or `context provider list` when the window came from somewhere else than the rest of the record.
- Models of the `gemini` and `chatgpt` providers add `preview`. The listing then ends with a note: those providers work, but their behaviour may still change between releases, so it is not part of the stability promise yet.
- When a listed model has an unknown context, the listing ends with the `uio settings set` command that sets it.
- `models refresh [PROVIDER] [--json]` refreshes the globally configured enabled providers, or only `PROVIDER`, without conversation storage. It accepts no other options. It exits 1 on any provider failure. An unknown provider exits 2 and names the nearest one.
- uio refuses a model cache folder that other users can write to. The error names its path and `chmod 700 PATH`.
- `doctor [--json]` accepts no positional arguments or other run options.

## History pages and checks

Use `history --after EVENT_ID --limit N` for transcript turns, or `history --events --after EVENT_ID --limit N` for individual events. The two options are independent. `history --events --run RUN_ID` filters to one visible run. These rules apply to pages:

- Pages follow stored event order, oldest first, and start strictly after the cursor.
- A transcript turn groups messages by run.
- The default page size is 50.
- `--reasoning` cannot be combined with paging.
- Unknown or ambiguous references and non-positive limits exit 2.

`history --runs` includes the last outcome, the number of attempts and the exit status of each automatic check on runs that ran checks. It never runs a check or prints its output. Older runs without recorded results cannot establish a pass.

## Project listings

`list --project` shows conversations started in the current project, most recently active first. The filter uses the invoking directory's nearest Git worktree. Outside Git it uses the invoking directory and its descendants. Nested repositories and linked worktrees count separately. Paths follow symbolic links. A missing working directory matches by its stored path. A conversation without a working directory never matches.

`list` never changes the attachment. An empty result exits 0. Use `continue REF` to attach after listing.

## Active runs

`uio list --active [--name NAME] [--project] [--json]` takes one read-only snapshot and exits. `--name NAME` matches the exact conversation name. No active match does not imply success. `--project` applies the [project filter](#project-listings) to each conversation. Inside a primary agent run, the result contains only that run's active subagents, not the primary itself or children of another run.

Text rows show these values, in order: the conversation name, the short conversation and run IDs, the model, the time since lease acquisition, the owner status, the recorded phase and the number of settled requests. Children follow their root when it is present. Dead owners and maintenance work are absent. An owner that uio cannot verify appears as `unknown`. The report excludes prompts, tool arguments and output.

With no matches or no database, it prints `No active runs.` and exits 0. See [JSON](json.md#active-runs) for the machine-readable form.

## Last answer

```text
uio last [-c REF] [--run RUN_ID] [--json]
```

`last` prints the last successful prompt's final answer from the attached conversation or `-c REF`. The answer can come from inherited history up to a fork boundary. `last` ignores compaction, tool commentary and rejected answers. A newer unsuccessful or unfinished prompt causes a warning on stderr. Plain output matches the original redirected answer, including the compact value for `--schema`. See [last answer JSON](json.md#last-answer).

`--run` selects a prompt by full ID, or by a unique prefix of at least six characters, from `uio history --runs`. It never falls back to another answer. These cases leave stdout empty and exit 2: a missing conversation, a missing answer, an ambiguous prefix and an unsuccessful selected run. Reading does not change the shell attachment or require the original directory. It also works while a prompt is running.

## Search details

```text
uio search [-c REF] QUERY [--project] [--commands] [--after CURSOR] [--limit N] [--json]
```

`search` reads the instruction of every `user_message` event and the text of every `assistant_turn` event of the live conversations. With `--commands` it reads, instead, the Bash commands of each `assistant_turn` event, one command at a time. It never reads tool output, `apply_patch` edits, reasoning or attachments. When no message in a conversation matches a plain text query, `search` also matches live conversation names.

These rules apply to QUERY:

- QUERY may be one argument or several words.
- White space separates the words, and double quotes keep a phrase together. Inside a phrase, runs of white space count as one space, both in QUERY and in the message. So a phrase also matches across a line break.
- Every word and phrase must appear in the same message (or conversation name). Case does not matter, and a word may be part of a longer word.
- A query without words, or with an unclosed quote, exits 2.

Without `-c REF`, rows are ordered by last activity, newest first. Each row has these values:

- The short ID, as in `list`.
- The name: `(unnamed)` when there is none, and `subagent NAME` for a subagent.
- The working directory, with the home folder written as `~`.
- The last activity.
- The `event ID` of the event that holds the match (omitted when only the conversation name matched).

The next line starts with `user:`, `assistant:`, `command:` or `name:`. It shows 64 columns of the earliest matching message (or name) of that conversation. Line breaks show as spaces, and `…` marks where text was cut. The earliest match is in bold on a colour terminal, or in `[` `]` otherwise. `also in forks: NAME, ...` follows when live forks inherit that message. Those forks get no row of their own for it. `--limit N` controls the page size (default 20), and `--after CURSOR` continues from the previous page's cursor. When more matches remain, a footer prints the `--after` cursor to continue. No match prints `No conversation matches.` and exits 0.

With `-c REF`, `search` lists every matching event in conversation `REF`, including inherited fork history, in chronological order rather than stopping at the first match. Each row shows the event ID and snippet, paged by `--limit` and `--after`. `-c REF` cannot be combined with `--project`.

To branch where a match was found, run `uio continue` for the conversation the row names. Then run `uio fork --at ID` with the event of the match. The fork starts right before the run that holds the event. Text output shows the shortest prefix of an event ID, at least 6 characters, that no other event shares. `--at` accepts the whole ID, or a prefix of at least 6 characters that selects one event of the conversation. A shorter or ambiguous prefix exits 2.

`--project` uses the same [project filter](#project-listings) as `uio list --project`. Search reads the database in one read transaction and changes nothing, so it does not extend retention. See [JSON](json.md#search) for `--json`.

## Status and context

```text
uio status [-c REF] [--files] [--instructions] [--json]
uio status [-c REF] --requests [--json]
```

`status` shows the attached conversation, or the one `-c REF` names, together with its token totals, cost and estimated context use. It reads stored data in one read transaction and does not do any of these:

- Send a request, refresh a model list or run discovery.
- Compact anything, create a database, or change any history or shell attachment.
- Need the original directory.

Without a conversation attached (and without `-c REF`), it prints `No conversation attached. Use uio "PROMPT".` and exits 0.

The context estimate in `status` is the one the run loop uses for the next request: the input the provider reported for the last completed request of the epoch, plus the bytes added since, at the density of the model's tokenizer. Without a report, it counts every byte and adds the request overhead. The window, the reserved output and the tokenizer come from the settings of the latest prompt. The reserved output is the part of the window kept free for the next step. So `available_tokens` in the JSON output, and `available` in the full breakdown, is the window minus the estimated input and the reserved output. A changed setting or model applies at the next prompt, and a note says so when the model choice changed.

Adding `--files` or `--instructions` expands the full context breakdown by source (harness and tools, project context, conversation text, command results, attachments, summaries, notices, request overhead, and rounding and provider report) and adds the requested detail list:

- `--files` lists the attachments that the retained history still holds, with their type (`text`, `image` or `pdf`), retention state (`whole` or `summarized`) and estimated tokens. It does not list files that commands read.
- `--instructions` lists the instructions file, then each skill listed in the skill catalogue (`listed`), then each skill that a retained prompt requested with `/skill:NAME` (`requested`; its body is part of that message). It prints no instruction text. A conversation that did not record where its instructions came from gets a note. uio does not guess from today's files.
- `--requests` prints the per-request table of conversation REF and its subagents instead, and cannot be combined with `--files` or `--instructions`.

The figures are estimates from bytes. They are not billed tokens or provider cache measurements. Provider formatting and media costs can change the total. See [JSON](json.md#context) for `--json`. Inside an agent run, `status` reports the run's own live projection, as described under [invocation constraints](#invocation-constraints).

## Retry details

```text
uio retry [-c REF] [--repeat] [--expect RUN_ID] [--wait | --wait=SECONDS] [--output FILE] [--trust] [--tools | --tools=off] [--set KEY=VALUE] [--network] [--max-steps N] [--max-tokens N] [--timeout SECONDS] [--json | --json-stream]
```

`retry` sends the latest prompt of the attached conversation, or the one `-c REF` names, again as a new billed run. It is not a transport retry and not a rollback. It chooses the newest user prompt that the conversation can see, under the conversation's lease, so it never skips a newer prompt. `--expect RUN_ID` compares `RUN_ID` (exact ID or prefix of at least 4 characters) against that run under the lease before loading media or asking for trust; a mismatch exits 11 with cause `retry.unexpected_run` and sends nothing. `--wait` (default 60 seconds) or `--wait=SECONDS` waits for a busy conversation lease to become free, and `--output FILE` writes the final answer atomically to `FILE` on exit 0. A fork without prompts of its own retries the latest prompt before its fork point. Compactions and summaries are never chosen. Before the request is sent, stderr names the run and the start of the prompt. A prompt that failed before uio stored it, such as one refused by trust, is not in history. So check that line.

The new run appends the stored prompt as a new user message after the earlier attempt. The earlier attempt, its results and its file changes stay. The model reads a note that the request was sent again. The retry reuses the stored text, piped input, attached text files, images, PDFs and `--schema` exactly. It reads no files, no standard input and no editor. It does not expand `@path` references again. It never resets history, undoes files or reruns stored tool calls. uio never retries on its own.

Without `--repeat`, retry only sends a prompt whose run failed, stopped or was cancelled before it did any of these: ran a command, started a subagent, ran a project check or ran a [hook](../tools-and-subagents.md#hooks). A later invocation must also not have finished the run through recovery after its process stopped. After a completed run, a run that did any of these, or a recovered run, it exits 2 and names the reason. A clean file diff cannot prove that a command had no effects. `--repeat` sends the prompt anyway.

The new run uses the conversation's model, the current settings, the values that the conversation [started with](../configuration.md#how-long-a-flag-counts) and the flags of the retry. A retry never sets or changes start values. It keeps each restriction of the earlier run that is stricter:

- No tools.
- Fewer steps, or a step limit where the settings have none.
- A lower `limits.max_tokens`.
- A shorter `limits.timeout_seconds`.
- A stricter `sandbox.network`.

A limit that was only the built-in default of the earlier run does not count as a restriction. Only a flag of the retry lifts a restriction: `--tools` for tools, `--network` or `--set sandbox.network=MODE` for the network, and `--max-steps`, `--max-tokens` or `--timeout` for that limit, with 0 for no limit. Extra access that a flag gave to the earlier run alone is not renewed. `uio settings` labels these values with the source `retry`. `--model`, `--effort`, the subagent choices, `--set` for these four settings, `--schema`, `--file`, `--edit`, `--references` and a prompt argument exit 2, because they would change the model or the input. Send a new prompt for that.

Some cases fail before any request:

- Exit 2: no prompt, a stored run without its settings snapshot, an attachment whose bytes are no longer stored, or a model on another provider than the one that received the attachments. Exit 2 also refuses a retry with attachments when the provider's `base_url` now names another host than the run recorded.
- Exit 3: a busy conversation.
- Exit 11: an unfinished undo or redo, as for a prompt.
- Exit 5: an agent.

Otherwise the output, the `--json` result and the exit code are those of a prompt, with `retry_of` naming the earlier run.

## Compact details

```text
uio compact [-c REF] [--json] ["FOCUS"]
```

`compact` compacts the attached conversation, or the one `-c REF` names, once. It uses the same mechanism as a run does when its context window fills (see [compaction](../compaction.md)). An optional `FOCUS` note tells the summariser what to keep in more detail. When `FOCUS` is given, `uio` always writes a text summary rather than requesting an opaque provider checkpoint, so the focus note reaches the model. Anything else is a usage error and exits 2, as does a conversation without history. It admits a run without a user message, so a busy conversation exits 3. An invalid summary, or a summary request that does not fit, ends with exit 4. Interrupting it exits 130 and leaves the history unchanged. The notice, completion line and `--json` result match a prompt's, with one entry in `compactions`.

## Diff details

```text
uio diff [-c REF] [--run RUN_ID] [--stat | --name-only [-z]] [--json] [-- PATH...]
uio diff [-c REF] --all [--stat | --name-only [-z]] [--json] [-- PATH...]
uio diff [-c REF] --since RUN_ID [--until RUN_ID] [--stat | --name-only [-z]] [--json] [-- PATH...]
```

`diff` prints the file changes of a run of the attached conversation as a unified diff, with paths relative to the project root.

- By default it shows the run that `uio undo` would restore next. `--run RUN_ID` names another run by its ID, or by a unique start of it, from `history --runs`.
- The default patch includes only changes that are still in place. A named run always shows its original patch. Stderr notes a partial or complete undo.
- `--name-only -z` prints each changed path as raw unquoted bytes followed by a NUL byte, suitable for `xargs -0`. `-z` requires `--name-only` and cannot be combined with `--json`.
- Renames appear as a deleted and an added file. Binary files appear as `Binary files ... differ`.
- The patch covers the files that undo covers. Files over 10 MiB are left out, and stderr names them.
- The patch alone goes to stdout, in colour on a terminal. `git apply -R` can apply it in reverse.
- A run with no changes in place, or a `--run` that matches no run or several, exits 2. A subagent conversation exits 5. A missing `git` command exits 1.
- `diff` only reads the snapshots, so it also works while the conversation is busy.

See [JSON](json.md#conversation-commands) for `--json`.

**Combined runs.** These options combine several runs into one net patch:

- `--all` combines every completed run of the named conversation.
- `--since RUN_ID` starts the range at that run, and `--until RUN_ID` ends it. Both ends are included. Without `--until`, the range ends at the newest completed run.
- IDs resolve as for undo. History that a fork inherited and runs of other conversations are never included.

For each file, the patch goes from its content before the first selected run that changed it to its content after the last one. Edits to other files between prompts stay out. Undone files are left out. A file that the runs together left unchanged does not appear. If the selected runs change nothing in total, the patch is empty, stderr says so and the command exits 0.

uio checks each file between two runs that changed it. The second run must start from the exact content and file mode that the first one left, including a missing file. If something else changed the file in between, uio prints no patch. It names the file and the two runs on stderr and exits 11. View each run with `--run` instead. Stderr also warns about partially undone runs, snapshots taken during recovery, runs that overlapped another conversation in the same project, and an interrupted undo or redo. A snapshot shows what changed during a run, not who changed it.

These cases exit 2:

- `--until` without `--since`.
- `--all` with `--since`.
- `--run` with a range.
- `--until` that names a run older than `--since`.
- Runs of different project folders.

**Views.** `--stat` prints the changed lines per file and a total instead of the patch. `--name-only` prints only the changed file names. The two cannot be combined, and neither works with `--json`, which already lists the files and totals. After `--`, give literal project-relative files or folders to limit the view. They match the stored names, as for undo, so a deleted file can be selected. A path that matches no change of the selected runs exits 2. The same paths and views work with `uio agent diff` inside a primary agent run.

## Undo and redo

```text
uio undo [-c REF] [--run RUN_ID] [--dry-run] [--force] [--json] [-- PATH...]
uio redo [-c REF] [--run RUN_ID] [--dry-run] [--force] [--json] [-- PATH...]
```

`undo` selects the latest run with changes still in place. `redo` selects the run with the newest outstanding undo group. `--run RUN_ID` selects a run by ID or unique prefix from `history --runs`. Without paths, undo restores all remaining applied paths of that run. Redo puts back the remaining paths of its latest outstanding group.

After `--`, give one or more literal paths relative to the project root. uio matches stored names, not the live filesystem. A directory selects its descendants by path component. Overlapping selections count once. An explicit selection can span undo groups of the chosen run. These cases exit 2: no eligible run, an empty argument, an absolute path, a `..` component, or an argument with no eligible match. uio never looks for a different run to satisfy a path.

Undo refuses paths that a later applied change depends on. Redo refuses paths that depend on an earlier undone change. These checks cover files replaced by directories and the reverse. Select the whole replacement. These cases exit 11, even with `--force`: an incomplete replacement, an unselected descendant in the way, and a symbolic link that blocks a parent directory. `--dry-run` previews the selected run and files without advancing the restore state.

Each file gets one line:

- `restored PATH`.
- `removed PATH`: the run created the file.
- `recreated PATH`: the run deleted the file.
- `kept PATH: REASON`.

A dry run prefixes the first three with `would be`. If one file conflicts, the command keeps all files and does not advance to another run. A conflict exits 11 after the report, or 0 for a preview. `--force` discards later changes. A snapshot taken during recovery, or one that overlaps another conversation, requires both `--run RUN_ID` and `--force`.

An interrupted restore stays pending. Only the same action, run and expanded selection can resume it. Keep the quoted paths in the suggested retry. Other attempts to continue the conversation exit 11 with the preview command. After a successful restore, the report lists any omitted large files, overlapping runs and commits. Undo can suggest `git reset --soft COMMIT` and `uio fork --at EVENT_ID`, but it never moves a branch itself. A missing `git` command exits 1. A busy conversation exits 3, and a subagent conversation exits 5.

The next prompt of the conversation tells the model about each undo and redo since the previous prompt, once. See [data and recovery](../data-and-recovery.md#undo-the-file-changes-of-a-run) for what the snapshots cover, and [JSON](json.md#conversation-commands) for `--json`.

## Invocation constraints

These rules apply to prompt options:

- `--max-steps`, `--max-tokens` and `--timeout` take a whole number from 0 to 2147483647. 0 means no limit. In a subagent, the limits of its root run still apply.
- Files are repeatable.
- `-c`, `--new` and `--name` are mutually exclusive.
- Explicit contradictory verbosity selections fail.
- Appearance is the `output.theme` setting, not a prompt option. It applies to the diagnostics of every command that loads settings.
- Administrative commands enforce arity and reject prompt-only flags.

A primary agent sees its own conversation and its non-deleted subagent conversations. This applies to `list`, `status`, `history`, `last` and `search`.

- A name, full ID or prefix resolves only inside that set. `--project` can narrow it.
- A fork inherits events up to the fork point. It does not inherit access to the source conversation.
- Agent listings omit shell markers and first prompts.
- Agent transcripts and event reports use pages without raw payloads.
- `last` ignores the inspecting prompt when it decides whether to warn about a newer unsuccessful attempt.

Agent search returns matching events, newest first. `--limit N` defaults to 20 and accepts 1 through 100. Pass the next cursor to `--after EVENT_ID`. These search paging flags require an agent run. `--commands` matches only recognised labels such as `go test` or `git status`. It does not match arguments, patch bodies or tool output. Unrecognised commands are skipped.

These commands work inside a primary agent run:

- Agent `usage` and `usage cache` cover requests that belong to the primary conversation only. `status --requests -c NAME` lists a child's requests. Global breakdowns with `--by` or `--since` exit 5.
- `status [--files] [--instructions]` estimates the context space at the run's last committed model turn. Names that the run's hidden-file rules cover are left out.
- The hidden `uio agent` group (`uio agent usage`, `uio agent checks [--dry-run]`, `uio agent diff [--stat | --name-only] [-- PATH...]`, `uio agent compact`) requires a verified agent run and accepts `--json`. It is omitted from human help and exits 2 outside an agent run.

- `uio agent compact` reads the agent's own summary from stdin and asks the run to start its next model request from it. The new history holds the project context, the summary, the user's latest message and everything from the step that ran the command. A missing or non-UTF-8 summary, or one over 64 KiB, exits 2. The last request of a step wins. When the model's window is unknown, or the new history would not fit half of the window or would not be smaller, the history stays and the model gets a notice with the reason. The system prompt does not mention this command; `uio help agent` explains it.

File reports are restricted to the primary conversation and project.

- `uio agent diff` compares visible files with the starting snapshot. It includes concurrent writers and refuses a missing baseline.
- For completed runs, `diff` and the two restore previews accept `--run` and `--json`. Previews also accept literal paths after `--`.
- A selection that includes a sandbox-hidden file is refused.
- Agents cannot use `-c` or `--force` on these commands. They cannot restore files without `--dry-run` either. These attempts exit 5.
- A preview does not take a second lease or run recovery.

Inside a primary agent's Bash, prompts are nested child invocations. The reports above, `models`, `doctor`, scoped settings inspection, `help` and `--version` are allowed. These commands are refused with `error: uio COMMAND is not available to agents. Run "uio help" for what is.`: `name`, `clear`, `continue`, `fork`, `compact`, `delete`, `restore`, `cleanup`, `trust`, `models refresh`, `login` and `logout`. So an agent cannot change the human's shell attachment, delete conversations, or grant itself trust. Other rules for agents:

- `uio help` shows the agent an overview of the commands it may run. `uio help COMMAND` exits 5 for a refused command.
- Of the topics, an agent reads only `exit-codes` and `json`. The other topics name commands it may not run, and they exit 5. So does `uio help json COMMAND` for a refused command.
- These cases exit 5: settings writes, inspection outside the agent's scope, other prohibited agent operations, and any command whose parent run cannot be verified.
- Children may tighten the root limits but cannot raise them. They cannot re-enable tools.
- Errors and notices that an agent reads advise it to start a new subagent or ask the user. They never advise it to run a refused command.

Inside a subagent's Bash, only commands about the subagent's own conversation work:

- `uio agent usage` shows the steps, tokens and time that remain for its own run, without the child fields.
- `uio agent compact` replaces its own history with its own summary, as for a primary agent.
- `uio status [--files] [--instructions] [--requests]`, `uio history` and `uio search QUERY [--commands]` cover its own conversation. A reference to its primary agent or to another subagent exits 2, as if it did not exist.
- `uio help [COMMAND]` explains only these commands. It has no topics for a subagent.

Every other command exits 5 with `error: uio COMMAND is not available to subagents. Run "uio help" for what is. Otherwise do the work directly, or report back to the primary agent`. A prompt gives the same error for `delegating`. uio checks this rule before the command's own rules, so a subagent's settings write is exit 5, not 6. Help without `UIO_PARENT` opens no storage and shows the human overview.

## Exit codes

| Code | Meaning |
|---|---|
| 0 | Run completed. |
| 1 | Local failure: database, files or editor, or a request the provider refused as invalid (cause `provider.rejected`). |
| 2 | Usage error, including an empty prompt from `--edit` and a prompt whose attached conversation belongs to another project (cause `conversation.project_mismatch`). |
| 3 | Conversation busy (another run holds the lease). |
| 4 | Run stopped early: step, context, token, time, concurrency, or output limit reached, or the model repeated itself (status `stopped`, cause `limit.*`). A context limit means compaction could not make the history fit: the summary failed validation twice, the latest message alone is too large, a compaction freed too little, or the run compacted four times. |
| 5 | Refused by agent policy: a refused agent operation, a settings write or inspection outside the agent's scope, any command from a subagent, or unverifiable agent ancestry. |
| 6 | Trust required or declined. |
| 7 | The run ended with an unaccepted result: either the final answer did not match `--schema` (status `failed`, cause `schema.mismatch`; stdout stays empty), or a project check (`checks.commands`, status `stopped`, cause `check.failed`) or `after_edit` hook (`hooks.after_edit`, status `stopped`, cause `hook.failed`) still failed after the model's last attempt. |
| 9 | A provider failure that a retry can fix: rate limit (`provider.rate_limit`), service unavailable or network failure (`provider.unavailable`). Wait, then send the same prompt again with [`uio retry`](#retry). |
| 10 | The provider refused access: missing or rejected credentials (`provider.auth`) or an exhausted quota or plan limit (`provider.quota`). |
| 11 | File conflict: changes conflict, a snapshot may include other work, or an interrupted restore needs an explicit retry. |
| 130 | Interrupted (Ctrl+C): cancel, finalise, exit. `--edit` exits 130 when it was interrupted, and exits 1 when the editor failed. |
| 143 | Interrupted by SIGTERM. uio handles it as it handles Ctrl+C. The code is 128 plus the signal number, as shells report it. |
| 129 | Interrupted by SIGHUP (the terminal was closed). uio handles it as it handles Ctrl+C. |

[Reference index](README.md)
