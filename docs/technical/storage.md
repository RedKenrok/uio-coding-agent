# Storage

SQLite keeps conversation data separate from operational coordination. Short transactions and durable authorisation boundaries let independent processes share the database. No process holds a lock while it waits for the network or runs a command.

## Retrieving a stored answer

`uio last` opens SQLite read-only. `Store.LastAnswer` follows only fork parents. It applies each fork's event boundary to its immediate parent. One query selects prompt runs in `run_started` order and reads the last `assistant_turn` of the selected run. Only a completed prompt can supply an answer, because earlier turns may contain tool calls, failed checks or rejected schema candidates. The query skips compaction runs. It does not load attachments, replay the conversation or acquire a lease. A `schema` field in `run_started` tells the report to remove a JSON fence and compact the accepted value. The report does not apply newer validation rules.

## Conversations, forks and subagents

A conversation has an ID, an optional unique name, a creation time, a last-activity time, an origin and an optional parent. The table shows the four origins.

| Origin | Created by | Parent link | Inherits history |
|---|---|---|---|
| `shell` | first prompt in a shell, or `clear` | none | no |
| `new` | `--new`, or the no-shell fallback | none | no |
| `fork` | `uio fork` | parent conversation plus fork event | yes, up to the fork event |
| `subagent` | `uio` run by the primary agent's Bash tool | parent conversation, run and tool call | no |

**IDs** of conversations, runs, calls and events (the event `key`) are 26 random characters of lowercase Crockford base32. This alphabet uses digits and letters without i, l, o and u. The code makes the IDs without the database. Random IDs from two machines never collide, so rows can be copied between databases. Order comes from the time columns and the row order, never from the ID. Users see names or short IDs. A short ID is the shortest prefix, at least 6 characters, that no other ID shares (`store.ShortPrefix`). A typed prefix must have at least 6 characters too, so a short name is never read as an ID.

**Forks** share structure instead of copying it. The branch records an immutable `parent_id` and an immutable `fork_event_id`. Its history has three parts in order: the parent's already fixed ancestor history, the parent's own events up to and including that boundary, and its own events. A NULL boundary means zero parent-local events. This supports empty conversations and a fork whose parent has only inherited history.

`fork --at EVENT_ID` takes any event that belongs to the immediate parent. The event is given by its key, or by a prefix of at least `store.ShortIDLength` characters that matches one event (`eventByReference`). The fork selects the last `run_finished` event at or before that event, or NULL when the event belongs to the parent's first run. `history events` and `uio search` show these IDs. Text output shortens them to the shortest unique prefix (`Store.ShortEventKey`, or among the listed events for `history`). Without `--at`, the fork selects the latest completed run boundary, or NULL when the parent has no local events. A boundary cannot split an assistant/tool exchange.

Fork acquires the parent's lease before it reads or recovers history. A live owner makes the fork fail with exit 3. Tracked survivors require cleanup. Unverifiable survivors block the fork. Stale-run cleanup happens outside a SQLite transaction while the fork holds the lease. Creating the branch and its attachment is then one short transaction. The fork releases the lease before it returns. The branch is immediately listable and continuable.

The branch inherits the parent's frozen prompt and rendering contract. Its first epoch stores no segments of its own. Instead, the epoch names the parent's epoch at the boundary in `inherit_epoch_id` and the last shared segment in `inherit_through`. It copies that epoch's replay contract, including its renderer version. Because of this, the branch replays the parent's bytes, sends the same cache key, and can explain the cache read of its first request from the parent's request at the boundary.

A change of model, endpoint or renderer version on the branch starts a new epoch. A parent rendered by an older version is still inherited as it is, and the first admission of the branch rebuilds it. A boundary can lie in an epoch that a later epoch superseded. That epoch has no segments left to inherit, so the branch gets no epoch, and its first admission renders its history into a new one.

Structural links cannot be changed later. The selected event must belong to the specified parent.

## Concurrency, and why there is no lock file

Several shells and parallel subagents may run `uio` against one database at the same time. Three mechanisms cover this. None of them is a lock file:

1. **SQLite's own locking.** The database runs in WAL (write-ahead log) mode. Readers normally do not block writers, and SQLite serialises the writers. Opening, recovery and checkpoints can still meet `SQLITE_BUSY`, and the code handles it explicitly. Every connection sets `busy_timeout`, so a process waits briefly for the short transaction of another process instead of failing. The OS holds the locks on behalf of the process, so a crash releases them automatically. A separate lock file would add the stale-lock problem that SQLite already solves.
2. **Run leases.** Two shells may be attached to one conversation, but only one run may write to it at a time. A lease row holds the conversation, the owner PID, the owner start time and a token. A run claims it atomically in a `BEGIN IMMEDIATE` transaction before it writes the user's message. A lease is a recovery candidate when its owner is no longer alive. This means the PID is missing, or the PID is alive with a different start time. A recovery candidate is not proof that its tools stopped. The new owner must quiesce (stop) tracked tools before recovery or a model request. When the process identity cannot be verified, the run fails closed (it refuses to continue) with an actionable diagnostic. No lease heartbeat is needed, because tool supervision uses a separate parent-liveness channel ([tool supervision](tools-and-supervision.md)). A second run against a busy conversation exits with code 3 and names the holder.
3. **Initialisation serialisation.** Schema creation for an empty database and upgrades use `BEGIN IMMEDIATE`. They reread `user_version` after they acquire the write lock, so concurrent starters cannot initialise or upgrade twice. The code applies and verifies the pragmas of a fresh database outside the transaction.

No SQLite transaction is ever held open while the process waits for the model, a tool or orphan cleanup. Every event append validates the current lease token in its transaction. Release deletes only the row of that token.

Prompt, fork, delete and restore serialise through the same lease protocol. Delete refuses an active or recovering conversation. It replaces live attachments atomically. Cleanup skips leased conversations and active budget trees. Inside each purge transaction, it rechecks eligibility, attachment protection and transitive fork dependencies. Continue refuses tombstones (deleted conversations that cleanup has not purged yet). Attachment changes serialise against deletion through SQLite.

The database must be on a local filesystem, because WAL does not work on network filesystems.

### Active run snapshots

`uio list --active` opens SQLite read-only. One query uses `runs_open` to join unfinished runs to their conversation and lease. The run ID and the owner identity must both match. This excludes maintenance leases. It also excludes the interval when a recovering process holds a crashed run under a new lease. The query checks request and tool records without reading event payloads.

The reader closes the rows before it checks processes or resolves project paths. `procinfo.Alive` checks the boot ID, process ID, start time and zombie state. A dead owner disappears from the report without triggering recovery. An inspection error leaves the owner unknown. The snapshot needs no heartbeat and no background service.

## Data retention and cleanup

Nothing cleans up on its own, because uio has no daemon. Without cleanup the database grows forever. Every terminal ever opened leaves attachment rows. Every `clear`, every script run with `--new` and every subagent leaves a conversation. Tool output takes most of the space. Because of this, retention is part of the design and not an afterthought.

### What gets removed

| Data | Removed when |
|---|---|
| Shell attachment rows | The verifiable shell owner is gone (the boot, PID or start identity differs). For live owners, all rows except the two newest. Rows of a `UIO_SHELL_KEY` key have no owner, because the key is the identity: like a live owner, all rows except the two newest. Rows whose owner cannot be inspected are kept. |
| Empty conversations | The conversation has no user message in local or inherited history, no name and no lease. It is outside active budget trees, no surviving fork depends on it and no attachment protects it. This usually happens after `clear`. It expires one minute after its last activity (`emptyGrace`), because `--new` creates a conversation just before it takes the lease that protects it. An empty named conversation waits for `retention.inactive_days` instead, because a name is a deliberate choice. |
| Stale leases | Cleanup never deletes them. The next run, fork, delete or explicit `cleanup` recovers a lease whose owner is gone, through the finaliser ([interrupted runs](#interrupted-runs)). Recovery first stops any tracked tools. |
| Inactive conversations | The conversation has had no new turn for `retention.inactive_days` (default 30), whether it has a name or not. It is not leased and not in an active budget tree. It is not the current attachment of a live shell, of a `UIO_SHELL_KEY` key or of an owner that cannot be inspected. No surviving fork depends on it. This includes `new` conversations. |
| Subagent conversations | Only together with their parent. Purging a conversation purges the subagent conversations it started, in the same transaction. They never expire on their own. |
| Deleted conversations | `retention.deleted_days` (default 7) after `uio delete`, with the same lease and fork protection. |
| Sandbox folders | `uio cleanup` finds that the folder no longer exists. A folder below `/Volumes` stays, because its disk can be disconnected. |

The age comes from `conversations.last_active_at_ms`. Only creating a conversation and starting a run set it (`internal/store/run.go`). Reading a conversation with `history` or `continue` without a prompt leaves the age unchanged. Renaming or forking it also leaves the age unchanged. So only a new turn extends the life of a conversation. A fork starts with its own age. Its parent is kept while the fork survives, even when the parent itself has expired. A name makes a conversation easy to find, but it does not make the conversation permanent. A user who wants to keep work longer raises `retention.inactive_days`. There is no value for "never", because zero already means "no delay" for every retention setting.

`uio delete` refuses busy conversations. Otherwise it writes a tombstone (a mark that hides the conversation but keeps its rows). The conversation disappears from `list`, and its name is released. Live shells attached to it are attached to a new, empty conversation. `cleanup` later purges the conversation physically. A surviving fork can inherit events from the deleted conversation. In that case the conversation is kept (and hidden if deleted) until no fork depends on it, because purging it would break the history of the fork.

`uio restore ID [--name NAME]` removes the tombstone before the purge. The old name comes back only if it is free. Otherwise the user must give a new name, or restore the conversation unnamed with an explicit empty name. Restoring does not change shell attachments.

A purge keeps the rows of the request journal (`provider_requests` and their `provider_attempts`). It clears their links to the conversation, run, epoch and event. It keeps the time, provider, model, project folder and every counter and price.

Then the purge removes the following in one transaction, in dependency order: projection segments, tool declarations, events, runs, attachment rows, image references and the conversation row. After that it removes every image that no remaining conversation refers to.

`uio usage` reads every journal row (`Store.AllRequests`). Because of this, its totals and `--by project` do not change when a conversation is purged.

`uio cleanup` also removes old journal rows. It sets `retention.Policy.UsageAgeHours`. The pass then deletes the journal rows of purged conversations (`conversation_id` is NULL) whose request started that many hours ago (`Maintenance.RemoveUsage`). Without `--older-than` it deletes all of them. With `--older-than` it deletes only those older than that age. This step runs after the conversations are purged, because purging leaves these rows. It runs before the vacuum, so the vacuum returns their pages with the rest.

Other rules for a purge:

- Cleanup may clear the root-budget links of completed child runs. The original IDs stay in historical event metadata. The child run keeps its `subagent` role, because the schema only requires a primary run to have no root.
- Cleanup may not clear active budget links.
- Cleanup never purges an active lease.
- Cleanup purges the subagent conversations that the purged conversation started. It purges them in the same transaction, before the conversation itself.
- Cleanup cannot remove a fork parent while any surviving fork depends on it. This check also covers forks of its subagent conversations.
- Immutable prompts are deduplicated. Cleanup may delete only unreferenced rows.

### Sandbox folders

`sandbox_folders` lists each folder that sandboxed commands could change in some run: the project and the paths of `sandbox.write_paths`. A run stores its folders before its first command starts (`Store.RecordSandboxFolders`), and no command runs when that fails. It writes nothing when all of them are known. `uio cleanup --forget-folder DIR` (`usecase.ForgetFolder`) removes a folder that still exists, for a user who once made a wide folder writable and has links of their own in it. A toolchain or skills folder that is left out because of a link is named once per project by a run, and always by `uio doctor`.

A command can leave a link in such a folder. The sandbox of a later run does not follow it ([surface](tools-and-supervision.md)). So the list has no reference to a conversation, and a purge keeps it. `usecase.OtherProjects` adds the projects of all stored conversations, which covers runs from before the table existed.

### Immediate purge

`uio delete --purge` (`Store.Purge` in `internal/store/purge.go`) purges one conversation outside the retention policy. The conversation can be live or tombstoned. The purge runs under the maintenance lease that `delete` already takes. One transaction does these steps:

1. It checks the lease and checks that the conversation and its subagents are idle.
2. It refuses a group that forks inherit from, with `ForkedError` (exit 5, listing the forks).
3. It reattaches live shells, as `delete` does.
4. It releases its own lease and rereads protection through the same `Candidate` recheck that cleanup uses. The lease goes first because that check counts every lease in the group.

Other protection refuses with `ErrReferenced` (exit 5). An example is an unfinished run outside the group that depends on it, such as a child or root whose cap still counts against a pool. Any refusal rolls back the transaction, including the lease release. After the checks, the purge removes the group with the row deletion that cleanup uses (`deleteGroup` in `internal/store/retention.go`). So both paths leave the same rows behind. Finally it sweeps unreferenced prompts and settings snapshots.

SQLite checks a foreign key on every delete of a referenced row. It looks up the rows that point at the deleted row. Because of this, every column that a foreign key points from has an index that starts with it. That index may leave out the rows with NULL, which refer to nothing. Without such an index, each deleted event scans the referencing table, and the purge time grows with the square of the history. `TestForeignKeysAreIndexed` reads `pragma_foreign_key_list` for every table. It fails when such an index is missing. A lookup by only the first column of a longer key has the same effect, so the test also checks the query plan for each key. `BenchmarkPurgeLargeHistory` measures the purge of a conversation with 10,000 events (about 35 ms on an M6), and `BenchmarkPurgeManyCommands` one with 5,000 commands (about 63 ms).

Removed content must not survive on disk, so every store connection runs with `PRAGMA secure_delete = ON`. SQLite then zeroes content whenever it frees it. This covers deleted rows, freed b-tree and index pages, free space inside pages that keep other rows, and the stale copy that a page split leaves behind. Enabling it only for the purge would miss copies that earlier writes left in pages the purge does not touch. Ordinary operation appends rows, so the zeroing costs little outside deletion.

After the purge, a bounded `incremental_vacuum` runs. It uses `retention.ExplicitVacuumPages` pages, as in a manual `cleanup`. Then a `TRUNCATE` checkpoint copies the zeroed pages over the old ones in the database file. It also empties the WAL file, which holds the frames that still contained the rows. A checkpoint waits for the reads of other connections. So the busy timeout is lowered to 200 ms for it, which stops another uio process from stalling the purge. An incomplete checkpoint is reported as `wal_pending` instead. The [mark of the removal](#write-ahead-log-between-invocations) then makes a later uio empty the WAL.

Compiled-binary tests search the database file and the WAL for markers from a purged prompt, attachment and answers. The test fails with `secure_delete` off.

### When it runs

- `uio cleanup` (`usecase.Cleanup` in `internal/usecase/maintenance.go`) runs the policy by hand.
  - It first takes every stale lease. Runs that died holding a lease are finalised, and their conversations become eligible. Then it runs the full policy.
  - It prints what it removed, how many eligible conversations protection kept and why, and the database size before and after. `--json` prints the same as one object ([JSON](../reference/json.md#conversation-commands)).
  - `--dry-run` only reports.
  - `--older-than AGE` replaces both `retention.inactive_days` and `retention.deleted_days` for one pass, because a user who needs space wants deleted conversations gone first. Protection does not change.
  - The word `gc` alone is refused with a usage error that names `cleanup` (`removedCommands` in `internal/app/table.go`). So it never reaches the model as a prompt.
- Policy lives in `internal/retention`. It covers:
  - Eligibility by age (`Policy.eligible` in `retention.go`). The unit is hours, because `--older-than` accepts hours. Settings in days are multiplied by 24.
  - What a shell attachment protects (`classifyAttachment`).
  - The order and grouping of removals (`makePlan` in `plan.go`).
  - Batch sizes, the automatic limits and time budget, and how many pages each pass vacuums.
  - `makePlan` records the first reason that protects each conversation (`KeptRunning`, `KeptAttached`, `KeptSubagent`, `KeptFork`). It counts each eligible conversation whose group it keeps in `Report.Kept`. These counts come from the planning snapshot. A conversation that becomes protected only after planning, and is kept by the recheck, is not counted. A group is kept by its first protected member, or by a surviving fork or summary child.
  - `Collect` (`collect.go`) plans from one read transaction on a dedicated maintenance connection. It then removes in batches of 32 roots or attachments per write transaction. It rechecks each one under the write lock first, so a plan is never authority to delete.
  - An explicit pass measures the database size before planning and after reclaiming space. The automatic pass does not, because nobody reads it.
- The store side (`internal/store/retention.go`) knows nothing of that policy. It offers these parts:
  - The maintenance connection (`Store.Maintenance`), a separate pool with a 10 ms busy timeout.
  - A snapshot reader (`RetentionReader`). It returns conversations with inherited user messages, resolved by `inheritUserMessages`. The `Candidate` recheck also calls that function for one fork and its ancestors, so both follow one rule. The reader also returns ranked attachments, run links, prompt uses and group sizes.
  - A writer with small primitives:
    - `Candidate` rereads a root, its subagent group, its attachments and whether anything protects it.
    - `DeleteGroup` removes a group and reports the attachments that went with it.
    - `Attachment` and `DeleteAttachment` recheck and remove one attachment row.
    - `Sweep` removes unreferenced prompts and settings snapshots.
    - `ReclaimSpace` vacuums a given number of pages, empties the WAL and reports whether frames had to stay in it.
    - `Size` reports `page_count` times `page_size`. This is the database size with free pages included and the WAL excluded.
  - The automatic pass claim (`ClaimAutomaticCleanup` and `FinishAutomaticCleanup`) lives in `internal/store/automatic_claim.go`.
- Automatically, after a prompt run has finished and stdout is closed. It runs at most once every 24 hours (tracked in a `meta` table), with `retention.inactive_days` and `retention.deleted_days`.
  - Like `uio cleanup`, it first takes every stale lease (`recoverStaleLeases`). Without this, a conversation whose process was killed would count as running and never expire.
  - It uses bounded batches, a best-effort time budget (about 100 ms), a short maintenance busy timeout and bounded vacuum work. It stops between operations.
  - One large conversation may require an explicit `cleanup`, because atomic deletion cannot guarantee a hard wall-clock bound. The pass defers a group of more than 4,096 rows, 8 MiB of events and segments, or 32 members (`defers` in `retention.go`). Purging 10,000 events took about 60 ms, and a test removes a conversation of 2 MiB within the budget. `Report.DeferredBytes` sums what was deferred.
  - `uio status` plans an automatic pass as a dry run (`usecase.CleanupStatus`) with `Policy.Focus` set to its conversation. `Report.Focus` then holds the date the age rules allow the removal (`Policy.eligibleAt`) and the reason that keeps the conversation now. Status shows these, the deferred groups and their size, and the crowded snapshot stores. `uio doctor` runs the same automatic dry-run plan read-only (`Store.ReadOnlyMaintenance`) when `uio.db` exists outside a nested agent run, warning when deferred groups or crowded snapshot stores wait for `uio cleanup`. `uio cleanup --dry-run` populates `Report.Outlooks` for every surviving non-subagent conversation and prints the eligibility schedule and protections.
  - A transactional claim prevents multiple automatic passes from running together. Deferred candidates remain eligible on the next pass.
  - Most invocations find the previous claim inside the interval. They read it on the connection they already have and stop. They do not open the maintenance connection or take the write lock. Only a claim that may be due is decided again under the write lock, because another process can claim it in between.
  - It never runs before the model request, so it cannot affect startup latency.
  - No detached process does this work. uio processes are short-lived by design, and a detached cleaner would compete with the next invocation for the write lock.

### Reclaiming space

The database is created with `auto_vacuum = INCREMENTAL`. This must be set before the first table exists. Each cleanup pass ends with `PRAGMA incremental_vacuum(N)` and a WAL checkpoint. So deleted data returns disk space without a full `VACUUM`.

| Pass | `N` (pages) | Checkpoint |
|---|---|---|
| Automatic | 64 | `TRUNCATE`, which waits at most 10 ms for readers |
| `uio cleanup` | `retention.ExplicitVacuumPages` (1,024) | `TRUNCATE`, with the busy timeout lowered to 200 ms, as a purge does |
| `uio cleanup --older-than` | 0, set by `Policy.ReclaimAll` | `TRUNCATE`, as for `uio cleanup` |

A user runs `--older-than` when space is short. `Policy.ReclaimAll` makes `N` 0, and the store reads 0 as the whole free list. So the size in the report holds no free pages. The store vacuums that list in chunks of 16,384 pages, one write transaction per chunk, until `PRAGMA freelist_count` is 0. Because of this, a prompt that waits for the write lock gets it between chunks, well within its busy timeout.

The `TRUNCATE` checkpoint also empties the WAL file when no other connection reads. Otherwise the checkpoint is incomplete. A later uio that opened the database for writing and ends without other readers then empties it. `Size` reads `page_count`, which already counts the vacuumed pages while the file waits for that checkpoint. In that case the report sets `wal_pending`, and the text says that the space returns once no other uio is reading.

### Size bounds at write time

- The aggregate instruction, piped stdin and `--file` attachments are limited to a fixed 1 MiB. Project instructions and skills have their own limits ([captured context](requests-and-replay.md)). Oversized `--file` attachments are refused before the model is contacted; FIFO and device paths passed to `--file` are refused. Piped stdin waits until EOF or cancellation and keeps its start and end in bounded head/tail buffers around a marker such as `[3.9 MiB omitted]` when it exceeds the remaining text budget.
- Tool output capture retains at most a fixed 256 KiB per command in memory. It uses bounded head/tail buffers while it drains the stream. It counts the bytes that it leaves out. Text above 256 KiB also goes to a file outside the store until the run ends ([whole output](tools-and-supervision.md#whole-output)). A command stops after a fixed 16 MiB of total output. The model sees a smaller, deterministic truncation ([tool supervision](tools-and-supervision.md)). The store keeps only the text that the model read, as `model_output` (`core.Result.Stored`). Readers fall back to `output` (`core.Result.Excerpt`), because events of older releases can hold the text only there.

## Event model

### Storage split

`events` is the append-only record of the conversation. Each event has two identifiers:

- `id` is its local number. It orders events and joins the other tables. The columns `fork_event_id`, `reset_event_id`, `source_event_id`, `provider_requests.event_id` and the other event columns stay local numbers.
- `key` is 26 random Crockford base32 characters. `event()` writes it when the event is appended.

A copy of the conversation in another database gets other local numbers but keeps the keys. So a payload that points at another event stores its key. This applies to `through`, `tail_from`, `checkpoint_event` and summary references. Every event ID that uio shows is the key. `TestCopiedConversationReplaysUnchanged` copies a conversation into a second database with other event numbers. It checks that the copy replays the same history.

`runs` copies what readers need about a run into columns, so readers never parse event payloads for it:

- `max_steps`, `tools` and `intent` (`turn` or `compaction`) are set at admission. The trigger `runs_admission_immutable` keeps them for the limits.
- `endpoint_host` is where the run's requests went: the host and port of the provider's `base_url`, or `unix:` and the socket path (`baseurl.Host`). `uio retry` compares it with the current address before it sends stored attachments. It is NULL for a run that did not record it.
- `status` and `cause` are set together with `finished_at_ms` when the run ends. A CHECK keeps the three together.

`conversations`, `leases`, `meta`, `compaction_requests`, `file_changes` and `file_restores` are operational state and may be updated. `shell_attachments` is append-only routing data. Naming, attaching and leasing are not conversation events.

### Event kinds

| Kind | Written | Payload highlights |
|---|---|---|
| `run_started` | Before anything else in a run | run ID, the user's cwd at invocation (for history only), provider, model, `uio` version, role (primary or subagent), and the canonical `--schema` when the run has one |
| `user_message` | After the lease is held, before the first model call | instruction, attachments, and either the session context (first message) or a location note (see below) |
| `assistant_turn` | When a model turn completes | ordered content blocks exactly as the provider returned them, provider, model, effort, response ID and stop reason; its usage, prices and cache miss reason are in the request journal |
| `tool_started` | Before authorising each command of a call to execute | call ID, command index, supervisor/group identities |
| `tool_result` | When a call is delivered: after every command ended, or after the first command ended, with early results | call ID, combined status, the labelled excerpts that the model read, per-command statuses, commands still running |
| `notice` | Whenever uio gives the model text that is not a user message, tool result or answer (see the reasons below) | `reason`, `role` (`user` or `system`), `text` and `media`, exactly what the model reads, and details for `uio history` that no codec reads |
| `run_finished` | Last event of a run | `status`, `cause` and `message`, as `core.Ended` decided them (the same values as the `runs` columns). `check`: the result of the project checks after a limit, when they ran. `check_results`: the last outcome of each check in a run with checks. `hook_results`: each hook that ran |
| `projection_reset` | Before a request with a changed replay contract, or before retrying a rejected reasoning or compaction replay | reason, cause (`rejected_reasoning`, `rejected_checkpoint`, `provider`, `model`, `endpoint` or `renderer`), and for a rejected replay the dropped content. Also `checkpoint_event`: the key of the compaction marker whose checkpoint a `rejected_checkpoint` reset dropped for good. The `reset_event_id` of the new epoch names the event |
| `context_compacted` | When a run compacts its history, before the request that did not fit | start text and shared context length, summary document, covered boundary, first kept step, kept steps, omitted user messages, cause (`threshold`, `overflow`, `manual`, `switch`, `requested`), estimates before and after, window, and the summary request ID. The event starts the next epoch ([compaction](compaction.md)) |

A `notice` has one of the reasons below. The list can grow, because the codecs render a notice from its `role`, `text` and `media` alone (`Renderer.Event`). Each role renders as follows:

- A `user` notice is a user message with its files.
- A `system` notice is a system message on Chat Completions, a developer message on Responses and a user message on Anthropic Messages. Anthropic Messages has no system role inside the message list.

Text that holds command output or other untrusted data is never a `system` notice, so it never gains instruction authority. Late command results are stored as a `user` notice. With tools declared, the renderer sends them as the result of a `bash` call that uio adds, so they do not read as the user's words either ([requests and replay](requests-and-replay.md)).

| Reason | Role | Written | Details |
|---|---|---|---|
| `late_results` | user, or the end of the last tool result when it directly follows the turn's tool results or another note after them (a `tool_note` segment) | Before the request after commands of a delivered call ended, and at finalisation | `calls`: per call, the labelled results in the `tool_result` form that ended since the call was delivered |
| `schema_correction` | user | When the final answer of a run with `--schema` does not match, before the one extra request | none. The text holds the validation error and the instruction to answer again with only matching JSON |
| `response_loop` | user, or the end of the last tool result when it directly follows tool results or another `tool_note` segment | When the server stopped a response because it repeated itself, before the request is sent again or the run ends | none. The text says that the response was discarded. The repeated text is not stored |
| `check_failed` | user | When a [project check](../tools-and-subagents.md#check-commands-after-the-model-finishes) or an `after_edit` [hook](../tools-and-subagents.md#hooks) fails after a final answer and the model has an attempt left | `command` and `outcome`, which `uio history` shows, and `hook` for a hook |
| `compaction_skipped` | user | Before the next request, when a compaction that the agent asked for with `uio agent compact` cannot be applied | none. The text gives the reason |
| `assistant_partial` | system | On interrupted streaming when text is available | none. The text is the filtered partial text after a line that says no calls ran |
| `run_recovered` | system | During idempotent stale-run finalisation | none. The text tells the model to check unknown tool outcomes against the files |

Payloads only gain fields. A change that would break the shape of a payload becomes a new kind or reason. `EventKind.Known` in `internal/core/notice.go` lists the kinds this build can read. `EventKind.Replayed` lists the kinds the model reads. A rebuilt epoch and the coverage of a summary both use these lists. Suppose a rebuild or a summary meets a kind that a newer uio wrote. Then it fails with `core.UnknownEventError`, which asks for a newer uio, instead of skipping text the model read. The store also refuses to write a kind it does not know.

Every stored event row carries the conversation ID and the run ID. A run started by `uio compact` has a `run_started` event but no `user_message`. Tool identity is `(conversation_id, run_id, call_id)`. The `call_id` is a local identifier allocated per declared call. The original provider ID is kept separately, and signed or raw blocks are not rewritten. Adapters map each local result back to its wire ID in the correct assistant turn. Repeated wire IDs in different turns do not collide. Duplicate wire IDs within one turn are rejected as malformed. Tool declarations are inserted atomically with their completed assistant turn. Lifecycle events reference declarations, and a second result for the same identity is rejected.

**Why one `assistant_turn` event instead of separate message and tool-call events:** the provider expects the assistant turn to be replayed exactly as it was produced. That means thinking blocks, text and tool-use blocks in their original order, with their signatures intact. Splitting the turn into several events loses that order and invites reconstruction drift. The adapter stores the turn in the provider's own block format, alongside a neutral summary (text and tool calls) that other code and other providers can read.

### Search

`uio search` (`Store.Search`) scans the `user_message` and `assistant_turn` events of the live conversations in one read transaction. It extracts only `$.instruction` or `$.text` in SQL, so matching in Go never sees replay or tool output. With `--commands`, it extracts `$.calls` of the `assistant_turn` events instead. It then matches each command of `bashcall.Commands` and leaves `apply_patch` calls out.

The search keeps the earliest match per conversation. It attributes a match to the conversation that stores the event. It lists the live forks whose boundary is at or after that event, with every fork below them.

There is no full-text index. The scan takes about 50 ms over 500 conversations ([findings](performance/findings.md#conversation-search)). Without an index, no second copy of the text exists for purging to remove.

### Session context and location notes

The first user message of a conversation carries the session context: the working directory, the project instructions and the skills list ([captured context](requests-and-replay.md)). No date is included. The model can run `date` if it needs one.

A later user message carries a `Context changes` section when the invocation directory, the tool access or an agent-relevant effective setting differs from the preceding admitted message. A tool access change is its first line: "Tool access has been revoked." or "Tool access has been granted." Location notes distinguish the user's directory from the pinned Bash directory.

The system prompt of a primary agent with tools explains how to start subagents with `uio`, without the limit or the default model. It does not include an operational settings dump. The first message opens with the project context, which is byte-identical for every conversation that starts in the same directory with the same settings and files. The event records its length as `shared_context_bytes`, and the conversation records its hash as `context_hash` ([caching across invocations](requests-and-replay.md#caching-across-invocations)). Requests are labelled `User request` for primary agents and `Agent request` for subagents.

`internal/prompt` renders the context sections once, inside the admitting transaction, after the token limit of the run is fixed (`Message.Render`). The text is stored inside the event and replayed from storage. It is never regenerated. A credential-free `turn_context` snapshot stays in the local event for comparisons. Providers receive only rendered text and separately attributed attachments.

The snapshot does not hold the starting model and effort for new subagents. They are stored once, as `runs.subagent_model` and `subagent_effort`. Loading the previous message fills them from the row of its run (`lastMessage` in `internal/store/context.go`), as part of its settings.

### Write ordering

1. `run_started` and `user_message` are durable before the provider is contacted.
2. `assistant_turn` is durable before any of its tools run.
3. Each command's `tool_started` event and process identity are durable before that command is authorised to execute. The blocked supervisor/group startup handshake may precede this event. The result of the command is durable in its process row as soon as it exits.
4. Every call of a turn has its `tool_result` before the next model call, and results that ended since an earlier delivery are appended as a `late_results` notice before it.
5. `run_finished` is written last.

After the response of a final step arrives, an invocation commits three separate transactions:

1. The accepted physical attempt (`awaiting_usage`).
2. The assistant turn with its settled request.
3. `run_finished` with the lease release.

Each one is a crash boundary that recovery depends on:

- A crash before the attempt commit leaves a pending attempt that may never have reached the provider.
- A crash after the attempt commit but before the turn leaves an accepted response whose usage is unknown.
- A crash before `run_finished` keeps the answer the user already saw and finalises the run as interrupted.

Because of this, the transactions stay separate, as does the commit before a tool process launches.

### Write-ahead log between invocations

When the last connection closes, SQLite copies the WAL into the database and deletes it. uio is a short process, so that would happen after every prompt, although the next prompt changes most of the same pages again. So a process that exits calls `Store.Leave` (`internal/store/log.go`), which does not close the connection. The WAL stays, and the next invocation continues it. SQLite copies it into the database at 1,000 pages (about 1 MiB), as part of a commit. The [findings](performance/findings.md#bytes-written-per-invocation) give the bytes that this saves.

- **Durability is the same.** Every commit syncs the WAL. The next open reads the WAL, as it does after a crash.
- **Removed text does not stay.** The WAL can hold old versions of pages with text that was removed from the database. So each transaction that purges a conversation, sweeps prompts and settings, removes request records, forgets a sandbox folder or ends the trust in a folder also writes the `meta` row `log_holds_removed_text`. `emptyLog` runs a `TRUNCATE` checkpoint and then removes the row. The purge and every cleanup pass call it. When another connection reads at that moment, or the process crashes, the row stays. `Leave` then empties the WAL in the next invocation that opened the database for writing, such as a prompt. A read-only connection cannot empty it.
- **The size is limited.** `Leave` closes the connection when the WAL is larger than 2,000 pages, which only one large change causes.
- **A copy of `uio.db` alone can miss recent conversations.** A backup needs SQLite's `.backup` command, or the WAL as well.

### Interrupted runs

Every exit path uses one finaliser. The paths are completion, handled failure, cancellation, step, context and budget limits, and stale-run recovery. Under the conversation lease, the finaliser works in this order:

1. It quiesces any tracked tool.
2. It supplies exactly one result for every declared call that lacks one. It builds the result per command. A command that exited keeps its recorded result, in exit order. The other commands get one of these results:
   - The command has no durable `tool_started`: `not_run`.
   - The command has a durable start but no durable result: `unknown`, even if spawning may not have happened. Re-check the filesystem. Never replay automatically.

A delivered call can list commands as still running. If no note delivered their results, they follow in one final `late_results` notice, by the same rules. The result for each unfinished command comes from `interrupted` in `internal/usecase/recovery.go`. The store writes it inside the finishing transaction without choosing it.

Only then does the finaliser append `run_finished`, update the operational run state and release the lease, all in one transaction. A failed cleanup cannot produce a terminal event or release protection as if cleanup had succeeded. A second interrupt may abort cleanup. The next run resumes the same idempotent procedure (repeating it gives the same result). Previously recorded results are retained.

For a stale run, recovery appends a `run_recovered` notice and `run_finished(failed)` with reason `interrupted` once. It recovers before it records the new run and user message. Startup records `run_started` and `user_message` atomically, so no half-admitted turn exists.

Partially streamed text is recorded as an `assistant_partial` notice, except when the response repeated itself (`response_loop`). Incomplete provider blocks, unsigned reasoning and incomplete tool arguments are never treated as completed executable turns. If replaying partial text requires a different message layout, uio starts a new projection epoch. A hard kill loses the text written since the last durable write, and this is documented. uio does not promise to preserve every displayed delta exactly.

## Storage integrity and schema

### Initialisation and compatibility

Some columns hold a value from a list that can grow. Examples are event kinds, process states, segment roles and request statuses. `schema.sql` has no CHECK of such a list. SQLite can only change a CHECK by copying the whole table, so a new value would need a table rebuild in an upgrade step. Instead, the Go types that write the columns define the values. CHECKs that never grow stay in the schema. Examples are non-negative counts and which columns belong together.

On a database with no tables, the store takes these steps:

1. Set `page_size=1024` and `auto_vacuum=INCREMENTAL`. Both only take effect before the first table exists. Small pages save most of the bytes that uio writes ([findings](performance/findings.md#bytes-written-per-invocation)).
2. Set `journal_mode=WAL`, outside any transaction, and require the returned mode to be `wal`.
3. Read both settings back.

Concurrent first opens use bounded retry and re-read the actual state. A database with no tables is always safe to initialise again. The store never falls back silently to another journal mode.

Every pooled connection gets `foreign_keys=ON`, `busy_timeout=5000` and the chosen `synchronous` setting. They are set through the connection hook of the driver (DSN parameters), not by a one-time `Exec` on whichever connection the pool hands out. Cleanup uses a separate connection with a short busy timeout. The data directory has mode `0700`. The database, WAL and SHM files have mode `0600`. The store checks both on every open. It refuses a symlinked data directory or database.

The store uses `synchronous=FULL`, which syncs the WAL on every commit. A power loss then keeps every commit that returned. `synchronous=NORMAL` would also keep the database consistent after a process kill. After a power loss, it would lose only the last commits. But it saved no measurable time. Over the multi-tool task workload (10 requests, 11 commands), the median process time was 419 to 420 ms with NORMAL against 422 to 423 ms with FULL on macOS. NORMAL was not faster in the Debian VM, where the spread between rounds was larger than any difference ([findings](performance/findings.md#superseded-epochs-and-synchronous-commits)). So FULL stays.

`PRAGMA user_version` holds the schema version (`buildinfo.Schema`). The `min_reader` row of `meta` holds the oldest schema whose uio may still use the database. `store.Open` reads both and decides:

| Stored database | Result |
| --- | --- |
| Empty and unversioned | Created from `schema.sql` in one transaction, with `min_reader`. |
| Same version | Opens. |
| Older, at or above `store.FloorSchema` (32, the first schema of the released line) | Upgraded, then opens. |
| Older, below the floor | Refused, because no step leads from an alpha build. The message gives the `rm -f` command for `uio.db` and its `-wal`, `-shm` and `-journal` files only. So `credentials.json` and `chatgpt-host.json` beside them stay. |
| Newer, `min_reader` at or below this version | Opens. This uio ignores the tables and columns it does not know and never lowers the version. |
| Newer, `min_reader` above this version | Refused: the database needs a newer uio. |

A database without a `min_reader` row was written at or before the floor, and it reads as the floor. Every store query names its columns. It never uses `SELECT *` or an insert by position. So an older uio keeps working when a later step adds a column. `TestQueriesNameTheirColumns` checks this.

**Upgrade steps.** `internal/store/migrations.go` lists one `migration` per schema version after the floor. A migration is a Go function that receives the open write transaction, so a step can also rewrite data such as event payloads. A step that an older uio would misread sets `RaisesReader`. This raises `min_reader` to the version of the step. An additive step (a new table, a column with a default, an index) leaves `min_reader` alone, so the release before can still open the database. `schema.sql` stays the full current schema. New databases are created from it.

Schema 32 starts the supported line. Schema 33 adds the table `compaction_requests`, which hands a summary from `uio agent compact` to the agent's run ([details](compaction.md#compaction-the-agent-asks-for)). The step is additive. Schema 34 lets a segment refer to the response in its event, and drops an index that repeated the one of `UNIQUE (conversation_id, id)`. An uio that supports only schema 33 would send an empty segment, so this step raises `min_reader`. Existing segments keep their bytes. Schema 35 makes each commit change fewer pages (`reduceIndexPages` in `internal/store/migration_index_pages.go`). It rebuilds `events`, `tool_calls`, `tool_processes`, `request_segments` and `leases`, and keeps the highest event ID, so that no ID is used again. An older uio sorts by a `rowid` that is gone, so this step raises `min_reader` too. Schema 36 adds the table `sandbox_folders` ([below](#sandbox-folders)). The step is additive. The alpha builds before it have schemas without upgrade steps too. Their databases are refused with the removal command.

**Running an upgrade.** `store.migrate` works in this order:

1. It checks that every step exists and that no lease names a running process. That process may be the old binary that a package manager just replaced, and its queries would meet changed tables. If a lease names a running process, the upgrade is refused with "another uio is running" and changes nothing.
2. It tells the user through `Options.Notice`.
3. It checks the free disk space (`upgradeSpace`). The space needed is the database size for the copy. It is four times that when a pending step sets `Rebuild`, because the rebuilt table is copied aside inside the file and both copies pass through the WAL before the commit.
4. It writes a copy with `VACUUM INTO` under a name of its own (mode `0600`).
5. It turns foreign keys off, because steps that rebuild a table need this and SQLite only changes the setting outside a transaction.
6. It runs every missing step in one `BEGIN IMMEDIATE` transaction. The lease check runs again inside this write transaction, because an old uio can take a lease while the copy is written. The `after_upgrade_copy` pause hook lets a test do exactly that.
7. It checks `PRAGMA foreign_key_check`, writes the version and `min_reader`, and commits.
8. It turns foreign keys on again. When that fails, `restoreForeignKeys` discards the driver connection, so the pool opens a new one with foreign keys on.
9. After the commit, `shrink` runs `PRAGMA incremental_vacuum` and a `TRUNCATE` checkpoint. The free pages that a rebuild leaves and the WAL that it filled give their space back at once, not at the next cleanup.
10. `smallPages` (`internal/store/pages.go`) rewrites a database that still has the 4 KiB pages of an older uio. It leaves WAL mode, sets the page size, runs `VACUUM` and turns WAL mode on again.

A failing step rolls everything back, and its error names the step and the copy. The rewrite of the pages comes after the commit, so its failure changes nothing about the upgrade. Processes that only read, such as `uio history`, take no lease, so the lease check does not see them. A reader in WAL mode keeps its snapshot, so it finishes its query against the old schema.

**Page size.** The page size is not part of the schema, and every uio reads both sizes. SQLite changes it only while no other connection is open. `smallPages` skips the rewrite when another uio has the database open, or when the free disk space is less than twice the size of the database. Then `uio cleanup` tries again. `VACUUM` is atomic, so a crash leaves the old pages, and the next open restores them from the rollback journal `uio.db-journal`. A read-only connection cannot do that, so `OpenRead` first calls `restoreInterrupted`, which opens the database for writing. That journal belongs to one state of `uio.db`. So replacing `uio.db` by hand must also remove the journal, or SQLite writes old pages into the new file.

The copy becomes `uio.db.before-vN`, where N is the old version. It gets that name right after the commit, before the slower steps 9 and 10. The upgrade removes older copies, so only the latest stays. `uio cleanup` and the automatic cleanup call `Store.ExpireUpgradeCopies`. It removes the copy once it is older than `store.UpgradeCopyAge` (7 days) by its modification time, which is the time of the upgrade. It also removes, after one day, a copy that an interrupted upgrade was still writing.

Another uio that opens meanwhile waits for the write lock for up to two minutes. After three seconds, it says that it waits for another uio that may be upgrading the database. It then finds the upgrade done. The `before_migration_commit` pause hook marks the point just before the commit.

No transaction is held during network I/O, process waits or tool cleanup.

### Reads before the request

A process starts with an empty SQLite page cache. So every page that a query touches before the request is a read from the file. On slow or cold storage, these reads set most of the wait, not the four syncs. Because of this, queries that run on every invocation must not scan rows that grow with history:

- Agent detection looks up an unfinished run owned by each ancestor process. It does this twice: once while reading the pinned settings and once after the settings are loaded. The partial index `runs_open` covers only unfinished runs, so the lookup does not scan every run.
- The search for supervisors that still run on this boot (`ToolOwners`) uses the partial index `tool_processes_authorized`. It covers only commands that are still authorised.
- The limits of the root run come from the `runs` row. Every subagent request and tool launch checks them inside its write transaction (`rootPolicy`). `max_steps` and `tools` are copied to the row at admission, and the trigger `runs_admission_immutable` keeps them as admitted.
- The history of a conversation is read in order through the automatic index of `UNIQUE (conversation_id, id)` on `events`.
- A lookup of the `run_started`, `user_message` or `run_finished` event of one run uses the partial index `events_one_marker`. SQLite uses it only when the query repeats the condition of the index, `kind IN ('run_started','user_message','run_finished')`. `TestRunLookupsUseTheMarkerIndex` searches the queries and triggers of the store for lookups without it, and for lookups by run that name no conversation.
- Other events of one run are read from its `run_started` event on, so the lookup skips the history before it.

`TestFrequentQueriesUseIndexes` checks the plans of these queries with `EXPLAIN QUERY PLAN` and fails on any `SCAN` or sort.

With this index, an invocation after 1000 turns reads about 160 pages before its request instead of about 1700. After 100 turns, it reads about 110 instead of 260. These counts are upper bounds, because they were measured with one more indexed admission query than admission makes.

A prompt or compaction that continues an existing database opens one read-write connection before its settings. It reads the pinned settings through that connection, instead of through a separate read-only connection first. Every connection parses the whole schema when it opens, so this saves about 20 reads (134 instead of 157 after 1000 turns, 72 instead of 93 after one). The remaining reads are mostly the schema, the latest message of the conversation with its settings snapshot, and the replay segments of the epoch, which the request needs.

`Store.Projection` keeps the segments it has read for each epoch, so later steps of the same run read only the segments appended since. The segments of an epoch are only ever appended while it is the latest, and the lease of the run keeps other processes from appending meanwhile. When a run moves to a new epoch, the cache drops the earlier epochs of that conversation. Measurements are in [performance findings](performance/findings.md#storage-cost-per-invocation).

Opening keeps its `BEGIN IMMEDIATE` schema check, and SQLite keeps its default page cache without memory mapping. The same findings measured both alternatives and rejected them.

### Store invariants

- Every write that belongs to a run validates the lease token of the caller inside its transaction. Releasing a lease deletes only the row with that token.
- A completed `assistant_turn`, its `tool_calls` rows and its request segment are committed together. The segment stays empty when the event holds the same bytes in `$.replay`, so a response is stored once. `segment` compares the bytes when it writes, and a response that differs keeps its own copy. `ownSegments` reads the event of an empty segment and decodes it in Go, because `json_extract` can write JSON in another form. Local call IDs are unique within a run. The payload keeps the call IDs of the provider, and they are mapped back per assistant turn. Duplicate provider IDs within one turn are rejected.
- `run_started` and `user_message` are committed together, so a turn is admitted completely or not at all.
- The terminal event, the `finished_at_ms` of the run and the lease release are committed together.
- `work_dir`, `prompt_hash` and `context_hash` are set in the same transaction as the first `user_message` of the conversation. They never change afterwards, and they are NULL until then. A fork copies the values of its parent. A trigger enforces both rules: structural links never change, and these three values are written once.
- Structural links never change.
- A new epoch deletes the `request_segments` of the epochs it supersedes, in its own transaction (`newEpoch` in `internal/store/epoch.go`). The exception is an epoch that the epoch of a fork inherits from. Requests only send the latest epoch. Without this rule, a conversation would grow by its whole history on every model or endpoint switch. The epoch rows stay, because the request journal refers to them by id and segment count. A rebuild of a 1000-turn history takes about 3.3 ms inside the admission transaction, far below the 5 second busy timeout of other processes. Segments are not history, and the events they were rendered from stay.
- Purging a conversation is the only way history is deleted. One store method does it.
  - It holds a maintenance lease. It refuses if any surviving fork depends on the conversation, directly or through retained ancestors.
  - It purges the subagent conversations that the conversation started. It purges them first, by the same procedure, in the same transaction.
  - The `provider_requests` of the whole group stay, with their links to the purged rows cleared.
  - The delete order per conversation is: `request_segments`, `projection_epochs`, `file_restores` (which link to user messages), `tool_processes`, tool lifecycle events (`tool_started`, `tool_result`), `tool_calls`, remaining events, the lease, `file_changes`, `conversation_media`, `runs` (a request in `compaction_requests` cascades), and finally the conversation (attachments cascade). A queued instruction refresh in `meta` goes too.
  - Active budget trees are never touched. A conversation with an unfinished run in its tree is skipped.
- Direct SQL inspection is supported. Manual SQL writes are outside the guarantees.

### Images

Images and PDF documents that the model reads are stored once per SHA-256 of their bytes in the `media` table. A user attaches them to a prompt, or a command prints them. The row holds the media type, and either the pixel size of an image or the page count of a document. Events and request segments refer to a file by its hash (`core.Media` without its bytes). So a file that every later request resends, or that a fork and its parent share, takes its space once. `Store.Media` reads the bytes when a request is sent.

`conversation_media` records which conversations refer to which file. The files of a user message are saved in the transaction that records the message. The files of a command are saved in the transaction that records its result (`saveMedia` in `internal/store/media.go`). Both happen before any event names the files. Purging a conversation deletes its references and then every file without one. `secure_delete` zeroes the freed pages, so a purged screenshot or document does not stay on disk.

`internal/mediafile/pdf.go` recognises a PDF without a PDF library, because uio never renders or edits a page.

- A PDF ends at the last `%%EOF` before the next `%PDF-`, because a file saved incrementally has one end marker per revision.
- `mediafile.InspectAttachment` accepts white space and NUL bytes after an attached PDF, and any bytes after an attached JPEG. It leaves them out of the stored file. Other formats must end where the file ends.
- Its page count is the largest `/Count` of the `/Type /Pages` dictionaries, which are the root of the page tree. Since PDF 1.5, those dictionaries often sit in compressed object streams. They are inflated with `compress/zlib`, at most 64 MiB per file.
- A file whose count cannot be read, or whose trailer names `/Encrypt`, is refused.

uio shrinks an image before it stores it, so the table holds only the image that the model reads. `mediafile.Fit` works in these steps:

1. It takes the `image_resize` rule of the run model (`mediafile.Rules`).
2. It computes the size to which the provider would scale the image, and the tokens.
3. It decodes the image and scales it with `CatmullRom` into an RGBA image.
4. It encodes the result as PNG at the default compression level. Without transparent pixels, it also encodes the result as JPEG at quality 90.
5. It keeps the smallest of these results and the original. Go's PNG encoder can make a shrunk screenshot larger than the original that a screenshot tool wrote.

`fitMedia` (`internal/usecase/prompt_prepare.go`) fits attachments, once the model of the run is known. `binaryOutput` (`internal/tools/bash/bash.go`) fits the images of a command. The same original with the same rule always gives the same bytes, so storage once per hash keeps working.

The record holds the original size and the tokens. The marker line and the reference carry them. An image stays at its stored size when the conversation moves to a model that reads larger images, because the original is not kept. For a PDF it records only the token estimate. The [measurements](performance/findings.md#image-shrinking) show the sizes and times.

### Schema

The schema lives in [`internal/store/schema.sql`](../../internal/store/schema.sql), which the binary embeds. Its comments explain each table. `buildinfo.Schema` is its version. Event payload shapes, completed-turn declarations and signed replay compatibility additionally require store and provider validation.

Executable hints are the built-in commands and `tools.executable_hints`, in alphabetical order and without duplicates. Names are unique ASCII executable names, at most 64 names of 64 characters. First-message discovery probes PATH without executing candidates. It retains the captured names across continuations and forks. Settings inspection does not probe PATH.

### Shared snapshots, summary content and request accounting

Settings snapshots use immutable content-addressed rows (rows found by a hash of their content). The rows cover the project path, model scope, effective settings, field origins and captured discovery context. Each message retains its own run/root identity and delegation policy. Events reference the shared rows through foreign keys. A snapshot stores each origin once, with the list of settings that came from it (`groupOrigins` in `internal/store/settings_snapshot.go`), because most settings share a few sources. It keeps every effective value, also a built-in one: a later release can change the built-in value, and a subagent takes its sandbox limits from the snapshot of the root run. Snapshots of older releases have one origin per setting and stay readable. Historical CLI inspection expands the references. Cleanup removes a shared row only after its event references are gone.

Compaction reads the summary content of each event from the payloads that the store already loads for the history (`semanticContent` in `internal/compaction/coverage.go`). The content is the text and calls of messages and turns, and the excerpt the model read of each command result. Provider replay and full command output stay out of the summary index.

For real adapters, the coordinator request and its first physical attempt are recorded together, at the first-attempt callback of the transport. Both commit before any network request. Retries and physical results keep their individual durable records. Each attempt stores the usage that its provider reported in its own columns, with NULL for an unreported counter. It also stores its estimated cost and API-equivalent price in whole micro-dollars (`cost_micro_usd`, `equivalent_micro_usd`), so sums never drift as floating point sums do. The scripted `fake/echo` provider records its attempt through the same callback. `core.Repository` requires the combined call, so the loop has no path that records a request without its first attempt. `synchronous=FULL`, lease/admission boundaries and completion-before-dependent-execution remain enforced.

The request journal is the only record of usage and cost. Events carry neither (`core.Turn.Usage`, `CostUSD` and `EquivalentUSD` are not part of the payload). A request row copies its `provider`, `model` and `project` (the working directory of the conversation) from its run and conversation when it is recorded, because the row outlives both.

`store.Ledger` (`internal/store/ledger.go`) reads the settled requests (`completed`, `failed` or `interrupted`) of a conversation or run. Each request comes with the sum of all its settled attempts. A counter or price is known only when every attempt reported it. A request without attempts has unknown usage, because the provider may have billed work that the process never saw. `store.LedgerTotals` adds requests the same way.

These readers all read the journal: `Store.Usage`, `Store.Cost` and `Store.RequestUsages` (the run footer and the prompt `--json` envelope), `usage -c REF`, `history runs`, `uio status`, `uio usage`, the shared subagent pool (`childSpending`) and `Store.LastRequestSize`. So they agree for runs with failed, interrupted and completed requests, before and after a purge. `LastRequestSize` reads only the completed attempt of the last turn request of the run, because a failed attempt of the same request sent the same history.

Each request also records its projection epoch and the number of segments it sent. Recording a completed turn uses them to find the earlier request whose whole input the new one repeats. The earlier request is one of these:

- The latest completed request of the same epoch with the same `output_schema` (the hash of a native `--schema` field, with NULL matching NULL).
- For a fork without requests of its own, the latest request of the inherited epoch that sent no more segments than the fork shares.
- For the first request of a rebuilt epoch, the last request of the conversation before it. A fork that rebuilds on its first admission has none, so it uses the parent request at the fork point, found through its first, inherited epoch.

The reported input of that request is the expected cache read. The time between the two request starts is compared with the cache lifetime. The derived reason is stored with the request as `provider_requests.cache_miss_reason` and `rebuild_cause`, so `usage -c REF` and `usage` read it without recomputing. It is an estimate whose rules are still tuned. So it lives in a column that a later version can compute again, not in an immutable event. The store clock is a package variable, which lets tests move time past a cache lifetime.

Recording a completed turn also stores its timing. The loop notes when the adapter delivered its first output delta of any kind. This is visible text, or an empty delta that each adapter reports for output without text (a Responses output item or a non-text delta, a Chat reasoning or tool call field, an Anthropic content block start). `core.Turn.FirstOutputAtMS` carries that time to `Store.Assistant`. In one transaction, `Store.Assistant` writes it to `provider_attempts.first_output_at_ms` of the delivering attempt, and writes the new event ID to `provider_requests.event_id`. Each HTTP attempt also stores the provider's response request identifier (`x-request-id`, `request-id`, `X-Request-Id` or `x-oai-request-id`) in `provider_attempts.provider_request_id` (or `NULL` when absent), for both completed and failed attempts, and stores the redacted provider error message in `provider_attempts.error_message` for failed attempts.

`Store.Timings` reads these values for a list of runs: the `run_started` and `run_finished` times of each run, the start, first output and finish of each completed request, by event ID, and the non-empty `provider_request_id` values of each run's attempts in order. `usage -c REF` derives the duration, the time to the first output and the output rate from them. `history runs` derives the wall time of the run and exposes `provider_request_ids` in JSON. `Store.Timings` also returns the journal row of each settled request (`store.LedgerRequest`). A completed request is found by event. A failed or interrupted request has no event, so it is found by run, in the order sent.

`Store.TreeEvents` reads conversation history without hydrating shared `settings_snapshots`, so `uio history events` shows only `local_settings.settings_digest`. `Store.TreeEventsWithSettings(..., true)` hydrates the snapshots for `uio history events --settings`.

## File snapshots for undo

`uio undo` restores the files of a project from two snapshots of each primary run with tools: one before the run and one after it. uio compares files instead of logging edits, so the cause of a change does not matter. This matters because most changes come from programs that uio cannot see into, such as formatters, generators and package managers. Subagent runs take no snapshots. Their changes happen inside the primary run, whose snapshots cover them.

**The store.** `internal/snapshot` keeps one private Git object store per project in `DATA/sandbox/HASH/snapshots`. It sits next to the sandbox home of the project (`sandbox.ProjectFolder`). So the cleanup of unused project folders removes it with them, and sandboxed commands cannot reach it. The project is the Git work tree around the pinned working directory of the conversation, or that directory itself outside Git (`sandbox.ProjectRoot`).

Snapshots work as follows:

- Every command runs Git's plumbing with `GIT_DIR` at the store, `GIT_WORK_TREE` at the project and `GIT_INDEX_FILE` at a private index. It runs without inherited `GIT_*` variables, so the `.git` of the project is never written.
- A snapshot is `git add -A` into the private index, followed by `git write-tree --missing-ok`. The tree ID is all that a run stores.
- The private index keeps file sizes and times, so a snapshot of an unchanged tree reads only changed files.
- `Store.listFiles` clears the skip-worktree and assume-unchanged flags in the private index. Both flags came with the copy of the project's index, and would hide the changes of a run.
- A file that Git tracks although a rule ignores it is not in the private index when the store started without a copy. `Store.trackedButIgnored` finds such files with `git ls-files` in the project, and adds them.
- `SnapshotMetadata` names what a snapshot leaves out: ignored files, files over 10 MiB in a folder without Git or in a Git project, credentials that Git does not track, files that the user may not read, and repositories inside the project. The last three and the oversized files also get a rule in `info/exclude`, so `git add` does not stop at them. Git would record a nested repository only by its commit.
- The metadata also holds the branch that was checked out. When the two sides of a run differ, undo names the branch that the run left, and prints no reset command.
- A `flock` on `snapshots.lock` serialises snapshots, restores and pruning of one project, because two uio processes can work in the same project.
- The store is created with `git init --object-format=sha1`, because stored tree IDs and `blobID` assume SHA-1, and Git's default format can change. Before each snapshot, `checkFormat` reads the `config` file of the store. It refuses a store that names another `objectformat`.

Choices from the [measurements](performance/findings.md#file-snapshots-for-undo):

- The store sets `core.bigFileThreshold=1`, so each `git add` writes one pack instead of one file per object. Writing one file per object took 34 s for a first snapshot of 50,000 files on macOS.
- A Git project with SHA-1 objects seeds a new store.
  - The first snapshot starts from a copy of the index of the project. It reads the objects of the project through `GIT_ALTERNATE_OBJECT_DIRECTORIES`. So committed files are neither hashed nor copied (122 ms instead of 10 s for 50,000 files). The copy keeps the time of the index, because Git hashes a file again when it is not older than the index.
  - An index that Git cannot use from the store, such as a split index, is dropped, and the snapshot runs without the seed. `Store.resetIndex` does this for a new copy after any failure, and for an older private index when Git cannot read it.
  - The project's `info/exclude` is copied into the store's `info/exclude`, because Git reads the file only from the project's own directory.
  - The `git gc` of the project could prune a blob that only the snapshot still names. So `Store.Keep` copies the before and after content of every changed file into the store at the end of the run. `cat-file --batch-check` without the alternate finds what is missing. `pack-objects --stdout` with the alternate, piped into `index-pack --stdin` without it, copies the missing objects. `Store.copyTrees` copies the trees (the Git objects that list the files of a folder) in the same way when a snapshot is taken. It only looks at the trees that differ from the latest snapshot. Undo then never depends on the objects of the project.
  - A repack can leave out file contents, but it needs every tree. The file `uio-trees` in the store says that all trees are there. A store without that file gets them once from the project, at the next snapshot or repack. `snapshot.ProjectStores` finds the project for `uio cleanup`. When a repack fails, the run keeps its undo, and `uio cleanup` reports the error and exits 1.
  - `write-tree --missing-ok` lets a tree name an unchanged file whose blob the project pruned.
- A folder without Git has no ignore rules. So the `info/exclude` of the store lists these entries:
  - The dependency folders of `sandbox.DependencyFolders`, such as `node_modules/`, `vendor/`, `target/` and `dist/`. These are the same folders that the walk for hidden files skips.
  - The hidden files of the sandbox settings, as gitignore rules from `Hidden.IgnoreRules`. These are secrets that a Git project usually ignores, with `!` rules that keep the templates such as `.env.example`.
  - Every file over 10 MiB (`snapshot.LargeFile`), found by a walk before each snapshot.

  When the walk reaches 100,000 files (`snapshot.MaximumFiles`), or when a Git repository's `git ls-files` count exceeds 100,000 files (`snapshot.MaximumGitFiles`), it stops and the run gets no snapshots, printing a one-time notice per project. File tracking starts lazily at the first command of a run, so answer-only runs take no snapshots and write no `file_changes` row. Large files and nested repositories are recorded as uncovered; the name of a repository ends with a slash.

  Git stores file names on macOS in the composed form of Unicode, in which a letter and its accent are one character. The walk records its names in the same form, so a recorded permission is found again.

**When snapshots run.** `trackFiles` starts the first snapshot alongside the first provider request. `trackedTool.Launch` waits for it before it starts a command. `snapshot.Store.Take` records each tree under `refs/uio/runs/RUN/` while it holds the project lock, so a concurrent repack cannot remove it. After tools and children stop, `Loop.BeforeFinish` captures the final snapshot before `Store.Finish` releases the conversation lease. `Store.Keep` copies changed blobs into the private store. A failure to snapshot does not discard the answer.

**Recovery.** `file_changes` records the root, times, trees, commits, changes and paths omitted for size. `Store.OpenFiles` writes the row with an empty `before_tree` before the first snapshot starts, and `Store.BeginFiles` fills it in. A row that never gets its tree is removed by `Store.DropOpenFiles`, at once or during recovery: no command ran, because commands wait for the first snapshot. `recoverFiles` fills a missing final tree under the next live lease. Each entry in `changes_json` then has `recovered: true`. The final tree can include work saved after a crash. So a matching file hash alone does not authorise a restore.

**Undo and redo.** `pickRun` selects the run before it matches literal path components against its original changes. Dependency checks work as follows:

- For undo, they compare selected paths with applied paths in later runs.
- For redo, they compare selected paths with outstanding paths in earlier runs.

Ancestor matches cover file and directory replacements. `Store.AssessRun` is the one assessment that diff, undo and redo read: the overlapping runs of other conversations in the same project, an overlap whose record has been deleted, and a recovered snapshot. An overlap or a recovered snapshot requires a named, forced restore.

The `overlapped` column keeps the overlap evidence when the other run's row goes. `markOverlaps` sets it on both runs when either row is opened or finished. `deleteGroup` sets it on every surviving run that overlapped a purged one, in the same transaction that deletes the rows. Once set, it stays set.

Snapshot metadata records permission bits of files and folders that differ from Git's defaults (`0644` or `0755` for files, `0755` for folders). Diff compares the recorded bits too, so a change from `0600` to `0644` shows in every view, although the Git trees are the same. `Store.Restore` creates missing folders as `0700` and gives them their recorded bits after every file is in place, deepest first. `Store.Matches` compares file modes, link targets and Git hashes. One conflict stops the whole plan before it advances the undo or redo order.

Agent previews stop before they record any intent. `Store.BeginRestore` records the exact ordered group in `file_restores.selection_json` before it writes any file. `files_json` holds the notification for paths that need changes, so a retry still reports files written before an interruption.

Under the project lock, `Store.Restore` stages replacement files with a temporary Git index and `checkout-index` in a temporary project folder. This keeps the original files in place if checkout runs out of space. `Store.Restore` repeats the content checks unless forced. Layout checks always reject unselected descendants and blocked parents. Directory handles opened with `O_NOFOLLOW` prevent writes through symbolic links. Renames are atomic per file, not across the whole project.

A failed final check cancels a new intent before any writes. A crash or write failure leaves the operation pending. Only a retry of the same operation can finish it. A preview never applies it.

`Store.CompleteRestore` clears the pending flag. `FileRuns` replays completed rows in ID order. A null selection means the entire run, even if the notification omits paths or lists kept files. Undo assigns its row ID to each selected path. Redo clears those assignments. The greatest remaining ID identifies the next redo group. Pending rows do not affect either direction.

`Store.Admit` reads completed restores into `Message.Restores` and sets `notified_event_id` in the same transaction. This lets `prompt.RestoreNotice` tell the model about each restore once. Purging a conversation removes its file changes and restores.

**In-progress inspection.** `diff --current` reads the starting tree of the verified run. `Store.Current` uses a disposable Git directory and index, with the retained object stores as read-only alternates. It filters hidden names from both sides before it hashes visible working files. The temporary view never updates the working index, the final snapshot or the retained references. Check previews compare the same trees without rendering a patch. An absent baseline cannot select older work.

**Diff.** `usecase.Diff` picks the same run as undo by default, or any run that `--run` names. It prints `Store.Patch`: `diff-tree -r -p --no-renames` between the two trees of the run, without external diff tools or text conversion. The store sets `core.bigFileThreshold` to 1 so snapshots pack quickly. Git shows every file above that threshold as binary, so the diff command sets it back to Git's default of 512 MiB. For partially undone runs, the default passes the remaining paths as literal Git arguments. A named run keeps the original patch. The command takes no lease, because it only reads objects that the references of the run keep. `Store.Render` gives the same comparison as a patch, a `--stat` summary or a name list. Literal paths after `--` pass through the same `pathSelector` that undo and redo use.

**Combined diff.** `uio diff --all` and `--since` read the completed file records of the conversation in one query, in the order that restore uses. They never take a lease, recover unfinished work or finish an interrupted restore. A pending restore only adds a warning. The command works in these steps:

1. For each selected run, `usecase.diffRange` reads `diff-tree` between the two trees of the run and keeps the applied, selected paths.
2. It follows each path through the runs by object ID and file mode. An empty mode means a missing file.
3. A run that starts from a different state than the previous selected run left is a conflict. The command exits 11 without a patch.
4. The first preimage and the last postimage of each path become two lists of entries. Equal pairs are dropped as net-zero.
5. `Store.Compose` writes the two trees with `update-index --index-info` in a disposable Git directory. That directory reads the snapshot store and the objects of the project as alternates, as `Store.Current` does. So a concurrent repack of the snapshot store cannot remove the composed trees, and the user's index is never touched. `Store.Compose` refuses a name that is also the folder of another entry, because Git would keep only one.
6. Rendering uses the same `diff-tree` options as a single run, and `--numstat` gives the totals.

The work reads object IDs only. So a long history costs one tree comparison per run and never loads file content into memory.

**Retry.** `usecase.Prompt` takes a `RetryRequest`. Its first step under the conversation lease, after recovery and the pending-restore check, is `prepareRetry`.

`Store.RetrySource` finds the newest `user_message` event that the conversation can see. It follows a fork to its parent up to `fork_event_id`, as `lastMessage` does. It reads the run row, the `run_started` schema and the evidence of effects:

- a `tool_processes` row or `tool_started` event of the run,
- a run whose `root_run_id` is the run,
- a `run_finished` check result with attempts,
- a `run_recovered` notice.

Any of these, or status `completed`, requires `--repeat`.

The new message reuses the stored `instruction` and attachments. Media bytes come back from the `media` table by hash, so the files on disk are never read again. Skill requests are expanded again from the frozen skill catalogue of the conversation, which is what the first attempt used. Restrictions come from the hydrated settings snapshot and the run row. `restrictRetry` lowers the current catalogue to the stricter value with the origin `retry`. The user message and `run_started` record `retry_of`. `prompt.Request` adds `RetryNotice` to the context notice of that message. No schema change is needed, because both live in event payloads.

**Retention.** `uio cleanup` calls `Store.Prune` on every store (`snapshot.Stores`) after the retention pass and the removal of unused project folders. Prune deletes the references of runs that have neither a `file_changes` row nor a `runs` row. Then it repacks.

Prune reads the list of runs (`Store.FileRunIDs`) while it holds the lock of the snapshot store. So a run that started after the list was read cannot lose its first snapshot. Listing every stored run covers the moment between the first snapshot of a run and its `file_changes` row.

`git gc` cannot be used. It walks every blob that the trees name, and blobs read through the alternate are not in the store. So it would fail on them, or with the alternate it would copy them all. `repack` instead runs `pack-objects --all --revs --missing=allow-any` without the alternate. This packs everything that the references reach and the store holds. Then `repack` deletes every other pack and all loose objects. `refs/uio/latest` keeps the latest snapshot reachable, because the private index names its blobs.

A store with more than 50 packs or 128 loose object folders is crowded (`Store.Crowded`). `uio status` counts crowded stores, because only `uio cleanup` repacks them, so the end of a prompt never waits for a repack. `Store.Keep` repacks only a store four times past that (more than 200 packs or 240 loose folders), so the store of a user who never runs `uio cleanup` stays bounded. The automatic cleanup after a prompt has a budget of about 100 ms. So when its pass purged conversations, it calls `Prune` without the repack. Dropping references takes milliseconds, and the next repack removes their content.

`uio delete --purge` reads the project folders of the `file_changes` rows of the conversation before the purge. Afterwards, it prunes and repacks those stores (`snapshot.StoreOf`), so the content that only the purged runs held leaves the disk with the purge. `refs/uio/latest` keeps the current files of the project. A failure there only warns, because the database part of the purge is already done, and `uio cleanup` retries it. The purge leaves the upgrade copy of the database in place, because it is the way back after an upgrade. It names the copy in its report instead.

[Technical index](README.md) | [User documentation](../README.md)
