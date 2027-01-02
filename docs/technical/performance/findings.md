# Performance observations

This page lists the performance decisions that hold today. Each section gives the decision, the number behind it and how to measure it again. The measurements ran on an Apple M1 with macOS, unless a section says otherwise. They are single-host observations, not release guarantees. [Workloads](workloads.md) describes how to set up each fixture with `tools/bench`. Git history holds the full tables. uio has no fixed latency target. Performance work aims for the best measured result while it keeps correctness and durability.

A prompt through the loopback recorder takes about 7 ms to prepare its request after 100 turns and about 12 ms after 1,000 turns, for all three protocols. The whole process takes about 20 ms and 26 ms on macOS for those two cases. Measure again with `make startup-bench` or `bench --protocol openai-chat|openai-responses|anthropic --turns 100,1000`.

The OS wait counter for maximum memory also counts memory that the launcher held before exec, so the benchmark reports it as `wait_maxrss_bytes`. The child's own memory comes from the small launcher described under [measurement instruments](#measurement-instruments).

## Process cost and long conversations

### Fake provider baseline on the chat path

The `fake/echo` model renders each request with the Chat Completions adapter. It records its turns through the same storage path as a real endpoint, so `bench --protocol fake` includes request rendering. On an Apple M1 a process takes about 19 to 21 ms with 0 to 100 earlier turns. Measure again with `make startup-bench`.

### Whole-process profile

A one-turn prompt takes about 18 ms. After 1,000 turns it takes about 24 ms ([whole-process measurement](workloads.md#whole-process-profile)). Nearly all of this is CPU time, so on warm storage an invocation computes and does not wait. The time before Main is about 6.5 ms. About 2.8 ms of that comes from linking `crypto/x509`, which loads the CoreFoundation and Security frameworks. About 2 ms is process creation. Neither cost can be avoided while TLS uses Go's standard certificate check on macOS. Preparation takes 6 to 8 ms, mostly admission, settings and the schema load of the database connection. Package initialisation takes under 1 ms. The goldmark library (a Markdown renderer) takes about 0.4 ms of it and the YAML library under 0.1 ms, so both stay.

### Growth with history

From 1 to 1,000 turns a prompt grows by about 6.4 ms. The reasons are the projection and rendering of the history, the recorder's work on a larger body, and admission.

### Shared connection for settings and run

A continued prompt or compaction opens the read-write connection once and reads its pinned settings through it. It does not open a separate read-only connection first. Each connection loads the schema in its first statement, so this saves about 0.7 ms and 21 reads per invocation.

### Profiling overhead

The `uio_profile` build without `UIO_PROFILE` set runs as fast as a release build. With profiling active, the time inside Main grows by about 40%, and exit takes about 220 ms on macOS, because the reader of the CPU profile drains every 100 ms. So profiles show where CPU goes within a phase, and phase timings come from release builds with `--instrument`.

### Measurement instruments

`bench --instrument` records at most 256 content-free spans per invocation, such as opening the database, admission and rendering the request. Spans may nest, so they must not be added up. Recording them made no measurable difference. The optional C launcher starts the measured process from a small fresh executable, so the benchmark's own heap does not count towards the memory of the child. `TestLauncherExcludesRecorderHeap` in `tools/bench` checks this.

### Background process

A long-lived uio process would save about 9 ms of process start. It would also save about 2 ms of database opening and the first history read of each prompt. With a remote provider it would save about 50 ms for the connection, because TLS session resumption does not avoid the network round trips. That totals about 65 ms per prompt with a remote provider and about 15 ms with a local model. This is small against model steps of seconds, so uio has no background process. It stays a short-lived process for each invocation.

### Long conversations

The history is stored as replay segments, which are parts of the request already rendered for the protocol. Three changes keep long conversations cheap without a background process.

- `transport.Split` and `transport.Encode` splice the stored items into the body as text. They do not decode and encode the items again. `TestEncodeMatchesDecodedItems` checks that the bytes are the same.
- `Store.Projection` keeps the segments it has read and reads only new ones on later steps of the run.
- The sandbox reads the Git identity when the first command runs.

With a 4 MB history, about a million tokens, a prompt went from 32 to 22 ms, and five command steps from 161 to 79 ms. The upload of the body still costs time: 4 MB takes about 3 seconds at 10 Mbit/s.

### Streamed text built once

The stream parsers keep streamed strings in builders, so parsing time grows in a straight line with the answer. For an answer of about 30,000 tokens, the Messages parser took 0.19 s and 56 MB. A parser that joined strings repeatedly took 4.4 s and 3.7 GB. `TestLongStreamGrowsLinearly` checks that ten times the deltas allocate at most fifteen times the memory. `BenchmarkLongStream` in `internal/provider/anthropic` and `internal/provider/openaichat` measures it.

## Storage and durability

### Storage cost per invocation

Two indexes keep the lookups of every invocation from growing with the history. `events_partial` serves the check for an interrupted response in admission. `runs_open` serves agent detection, which otherwise looks through every run for each ancestor process. After 1,000 turns the indexes cut the reads before the request from 1,706 to 158. Preparation went from 12 to 9 ms on warm storage and from 36 to 16 ms on cold storage. Cold storage means that the OS cache holds none of the database pages. Automatic maintenance reads its last claim on the open connection first, and opens its own connection only when a pass may be due. With the default 24-hour interval this saves about 10 reads per invocation, and about 50 ms on delayed storage. Durability is unchanged: WAL, `synchronous=FULL`, durable admission and the commit before a tool process starts.

These changes were rejected:

- **A read-only schema check on open** changed no read, write or sync, because an empty write transaction does no file I/O. Every opener takes the write lock for its lease right afterwards anyway.
- **Memory-mapped I/O** made delayed storage slower in every batch, and on top of the indexes it gave no gain on cold storage. An I/O error would also surface as a signal, not as an error code.
- **A larger page cache** changed nothing, because an invocation touches each page about once.
- **Removing path checks on open** would save under 0.1 ms on APFS, which is too little to give up the checks.

Measure again with `bench --compare` and `--instrument --storage-growth`, on warm, cold and [delayed](#native-delayed-filesystem) storage.

### Bytes written per invocation

uio writes far more to the drive than it keeps. Measured on an Apple M6 with the [disk write counter](workloads.md#disk-writes), with OpenAI Chat Completions. Each row is the median of 9 invocations.

| Invocation | Starts with | Written | Of which the database | Database growth | Commits | Flushes |
| --- | --- | --- | --- | --- | --- | --- |
| Prompt without tools | an empty data folder | 295 KB | 295 KB | 111 KB | 10 | 26 |
| Prompt without tools | 1 turn | 58 KB | 58 KB | 10 KB | 6 | 8 |
| Prompt without tools | 100 turns | 77 KB | 77 KB | 11 KB | 6 | 8 |
| One short command (`tools`) | 1 turn | 114 KB | 113 KB | 14 KB | 15 | 17 |
| One command with 256 KiB of output (`tool-large`) | 1 turn | 420 KB | 157 KB | 55 KB | 15 | 17 |
| Ten requests with 11 commands (`task`) | 1 turn | 786 KB | 591 KB | 86 KB | 59 | 61 |
| Manual compaction | 3 turns | 56 KB | 56 KB | 4 KB | 6 | 8 |
| Fork | 1 turn | 16 KB | 16 KB | 0 | 3 | 5 |

The other three protocols differ by less than 1% in the rows for 1 turn. A prompt after 100 turns writes between 70 and 79 KB, depending on the protocol and the invocation.

- **Why so much:** SQLite writes whole pages. Each commit writes every page that it changed to the WAL (the file that SQLite writes changes to first), also when an earlier commit of the same run wrote that page already. A prompt without tools after 1 turn adds about 1.3 KB of events, and changes one page in nearly every table and index that it touches.
- **Pages of 1 KiB:** most commits change a few bytes per page, so small pages save most of the bytes. With the 4 KiB pages that are the default of SQLite, and the indexes of schema 34, the prompt after 1 turn writes 243 KB and the ten requests 2,523 KB. With 1 KiB pages and the same indexes, they write 75 KB and 904 KB. Pages of 512 bytes save nothing more over 300 prompts, because the file system writes blocks of 4 KiB. Small pages do not change the time of an invocation with a warm cache. After 1,000 turns with a cold cache, a prompt takes about 35 ms instead of 33 ms. Rewriting a database of 411 MB takes about 1.7 seconds.
- **Long output:** the store keeps only the excerpt that the model read, and not the full capture of up to 256 KiB. That keeps about 258 KB out of the database for the long output and 197 KB for the ten requests. The other 263 KB in the row of the long output are its temporary file.
- **Indexes cost a page per commit:** every event changes a page of each index on `events`, so every index that is not needed adds a page to nearly every commit. So the indexes that change most often leave out rows whose column is NULL, and `request_segments`, `tool_calls`, `tool_processes` and `leases` are `WITHOUT ROWID`, which keeps the rows inside the index of their key. This saves 23% of a prompt after 1 turn and 13% of the ten requests, and takes 7% off the size of the database after 300 prompts. A prompt after 1,000 turns takes the same time or slightly less.
- **Responses:** a request segment refers to the response in its event. After 1,000 short turns, this keeps 37 KB of segments out of the database with Chat Completions and 86 KB with Responses. It hardly changes the bytes written. Reading the responses from their events adds about 0.2 ms after 100 turns and about 1 ms after 1,000 turns.
- **Commits of a command:** starting a command writes 7 to 10 pages of 1 KiB, and a turn with three commands 12. A result that is ready before the result of its call is delivered is stored first, so that a crash cannot lose it. That takes one commit of 5 pages. In 663 saved conversations of a small model, 2,933 of 5,968 results waited like this, with about 350 bytes of text each. So uio keeps this commit: it costs less than the start of the same command.
- **Settings:** a snapshot names each source once, with the settings that came from it. Naming the source for every setting would make a snapshot with one settings file 4.1 KB instead of 2.5 KB.
- **The log stays on exit:** uio leaves its changes in the WAL, and SQLite copies them into the database when the WAL reaches 1,000 pages, which is about 1 MiB. The table does not show that copy, because each measured invocation starts without a WAL. Over 300 prompts in a row it is included: each prompt then writes 76 KB and flushes 7 times. Copying the WAL on every exit would write more and flush 10 times, because most pages change again in the next prompt. A limit of 2,000 or 4,000 pages saves only 7% more, and every open would read a longer WAL.
- **Flushes that are no commit:** SQLite also flushes when it starts the WAL, and when it copies the pages into the database.
- **Snapshots for undo** add about 35 KB in the first run with commands in a project. The table leaves this out, because later runs find the same Git objects and write about 3 KB.
- **Commands that only read**, such as `uio last`, `uio history`, `uio status` and `uio search`, commit nothing and write no data. They only create the side files of the database.
- **How strong a flush is:** SQLite uses `fsync`, which on macOS does not empty the cache of the drive. Files that uio replaces with `File.Sync`, such as the settings, do empty it.

### Tool results, forks and storage growth

A tool result of 256 KiB adds about 20 ms to a native invocation. A fork copies no events or segments and takes about 13 to 17 ms. A normal invocation after 100 turns grows the database file by 10 to 11 KiB, and its new replay segments are 49 to 74 bytes, depending on the protocol, because the response is stored only in its event. Measure again with the `tools`, `tool-large`, `fork` and `epoch` operations of `bench` and `--storage-growth`.

### Durable bookkeeping, shared settings and summary semantics

The request intent and its first attempt commit together before any request is sent, which saves one synced transaction per invocation. Unchanged settings and captured context share one content-addressed row, so a database after 1,000 turns is about 85% smaller (8 MB instead of 52 MB on macOS). Each event that a summary can see gets a small semantic row in the transaction of the event, so a summary request reads those rows and does not parse whole event envelopes. For a 64 MiB history this kept compaction at about 21 ms and 23 MiB of memory, against 60 ms and 150 MiB without the rows.

A prompt makes five sync calls before its request write.

### Verified native SQLite cache controls

On macOS only `msync(MS_SYNC | MS_INVALIDATE)` on a shared mapping evicts the database pages. `F_NOCACHE` and `F_GLOBAL_NOCACHE` left every page resident. The helper checks eviction with `mincore` and does not trust a successful return value. A prompt after 100 turns takes about 23 ms with a warm cache and about 25 ms with cold database pages.

### Native delayed filesystem

[`tools/performance-native.sh`](../../../tools/performance-native.sh) mounts the [`tools/delayfs`](../../../tools/delayfs/main.c) passthrough filesystem with the macFUSE kernel extension, which adds a delay before every read and fsync. The FSKit backend is not used, because it reports `fsync` and `F_FULLFSYNC` complete without calling the filesystem. FUSE alone adds about 7 ms. With 5 ms per read and fsync, a prompt after 100 turns takes about 140 to 165 ms with a warm cache and 570 to 670 ms with a cold one. Warm runs mostly pay for synced commits, and cold runs add a read for every evicted page they touch. These are callback delays on a FUSE mount, not the delays of a real disk.

### Superseded epochs and synchronous commits

An epoch is one rendering of the stored request segments. A new epoch replaces the previous one.

- Rebuilding a 1,000-turn history into a new epoch holds the write lock for about 3 ms, far below the 5 second busy timeout, so the rebuild stays inside the admission transaction. A new epoch deletes the segments of the epochs it replaces, unless a fork inherits from them.
- Request segments stay stored. Rendering them from events would cost about as much as a rebuild on every request, where the stored segments cost one rebuild per switch.
- `synchronous=FULL` stays. `NORMAL` saved under 1% of a 420 ms task on macOS, within the spread between rounds, and was not faster in the VM.

Measure again with `bench --operation epoch --turns 1000 --seed-access on --instrument`, and with `bench --operation task` against two builds that differ only in the `_synchronous` connection parameter.

### File snapshots for undo

[Undo](../storage.md#file-snapshots-for-undo) snapshots the project with Git's plumbing: `git add -A` into a private index, then `git write-tree`, with `GIT_DIR` and `GIT_INDEX_FILE` outside the project, plus a versioned coverage and permission metadata blob per snapshot. Every store packs its objects (`core.bigFileThreshold=1`), because one loose file per object made a first snapshot of 50,000 files take 34 s on macOS. The first store of a Git project is seeded from the project's own index and object store when no `.gitattributes` or `core.autocrlf` rules apply. With coverage and permission recording, a seeded first snapshot of 50,000 files takes about 372 ms on macOS (store size 3.87 MiB) and a later snapshot takes about 301 ms; a 2,000-file Git project takes about 115 ms on the first snapshot and 67 ms on a later one (store size 0.18 MiB). The planned diff between two snapshots takes about 22 to 23 ms. A folder without Git has nothing to seed from, so its first snapshot of 20,000 files takes about 1.4 s and a later one takes 139 ms (store size 1.62 MiB), which the first request usually covers. Because the store borrows the objects of the project, undo copies the content of every file that a run changed into the private store.

### Conversation search

`uio search` scans the stored messages and has no full-text index. Over 500 conversations (394 MB), `Store.Search` takes about 50 ms. A whole `uio search` takes about 73 ms, against 40 ms for `uio list`. The query reads only `user_message` and `assistant_turn` rows and extracts one field, and SQLite skips tool results without reading their overflow pages. An FTS5 index (SQLite's full-text search) would make the search itself about 20 times faster. But it adds a second copy of every message, an upgrade step and a purge rule that needs the `secure-delete` option of FTS5. It also needs a build tag that adds 590 KB to the binary. With 1,000 conversations the scan takes about 100 ms. A data directory that keeps much more than 30 days of history is the case in which to measure an index again. Measure with `go test -tags sqlite_omit_load_extension -run '^$' -bench BenchmarkSearch ./internal/store`. `UIO_SEARCH_FIXTURE=DIR` keeps the database for timing a binary.

### Combined diff over long histories

`uio diff --all` runs one `git diff-tree` per selected run and then builds two trees in a disposable Git directory. It compares object IDs and file modes only, so it never loads file content into memory to compose the patch. In a Git project of 2,000 files with 100 completed runs, each changing 6 files, the whole command took about 345 ms (best of 5) on macOS 27 with an Apple M6 and Git 2.56. `--stat` and `--json` took about 355 ms, and a single-run `uio diff` took 16 ms. The cost grows by about 3 ms per run, which is mostly the start of one Git process. If ranges of many hundreds of runs become common, `git diff-tree --stdin` can compare every pair of trees in one process. Measure again with a throwaway end-to-end test that runs many prompts against the fake provider and times `uio diff --all`.

## Compaction and summaries

### Summary continuation

A summary request continues the last request of the conversation. It does not send the history as a new document, because the continuation reads almost all of its input from the provider's cache. On Anthropic the continuation read 98% of 37,600 input tokens from the cache and cost $0.015, against $0.104 for the same summary as a standalone request. On the ChatGPT subscription it read 96 to 99.6% of its input, while the standalone request read nothing. The summary format gives an example and describes each field. With a free model this raised the share of summaries that flag an injected instruction from 0 to 10 of 10, and the share that record a denied action from 2 to 9 of 10. Neither format recorded that a denied deploy must not be retried, so that fact depends on the model. Measure the request size again with `bench --operation compact`, and the quality with live runs scored blind against a written ground truth.

### Automatic compaction

Compaction decides from a token estimate, not from the request size in bytes. A byte limit would compact at about a third of the real fill. When a history is too large for a summary request, compaction cuts it before a step or user message that comes earlier in the history. It keeps the latest steps word for word. A small window compacts more often, because the summary request needs a room that shrinks little with the window. In the live runs, all five summaries kept the user's rules and the warnings from tool output.

#### Summary-only start

The compacted start holds the summary only. It does not repeat the user's earlier requests word for word. In a comparison with a free model, no run with the summary-only start broke a user rule, and one run with the repeated requests did. Repeating the requests added 200 to 320 tokens per start for this workload. Facts that only a tool output showed depend on the summary in both forms.

#### Rejected compaction lookup

Every replayed history first reads which compaction markers a provider rejected (`rejectedCheckpoints`). For a conversation of 20,000 events (about 80 MB), the lookup took about 4 ms, against about 60 ms to read the history itself. It reads no payload except those of `projection_reset` events, so its cost grows with the number of events, not their size. It is cheap enough to run on every rebuild.

### Free summary evaluation

Live summary trials with a free model showed that schema and keyword checks cannot prove that a summary is faithful. The summaries kept objectives, restrictions and pending work. But they sometimes kept an old objective after the user cancelled the task. So a summary needs a human review when its fidelity matters.

### Context estimate density

`core.DensityFor` estimates `o200k` at 0.3 tokens per byte of request JSON. It estimates Claude and every unknown tokenizer at 0.5 tokens per byte plus 256 tokens per request. Every one of the 47 captured requests with reported usage is at or below its estimate, which `TestDensityCoversCapturedRequests` checks. Small requests cost more per byte, because the provider adds its own tokens to every request. Large Claude requests are estimated about 45% high, so compaction starts earlier than it must, not late. Requests with much text outside ASCII or many images can be denser. A context rejection from the provider still makes the run compact and retry once.

## Context and skills

### Instruction discovery catalogue matrix

Discovery keeps path selection cheap and reads skill files only when they are in scope. Choosing the paths to search took under 0.1 ms, and about 1 ms for a project 40 levels below its Git root. Reading the catalogue dominates only for very large catalogues: 100 skills per scope took about 15 ms on macOS, and 2,000 per scope took about 315 ms. The automatic and manual lists each stay capped at 100 entries. Measure again with `bench --catalog empty|global|combined|duplicates|maximum|deep --protocol fake --turns 0` ([workloads](workloads.md)).

### Context and skill parsing measurements

A YAML library parses the skill headers. It adds about 0.7 MB to the binary and about 0.7 ms to a first prompt with 100 skills. Parsing 100 headers of the maximum size takes about 60 ms. The [skill fixtures](../../../testdata/skills/README.md), the parser and discovery tests and their benchmarks stay in the suite.

### Focused skill catalogue reads

An explicit `/skill:NAME` request reads only the first `skill_catalog` of the conversation, following fork boundaries and the summary start. It does not load the whole history. After 1,000 turns this cut the time before the request from about 1 s to about 20 ms, and memory from 166 MiB to 27 MiB.

### Skill discovery path resolution

Discovery opens `SKILL.md` with `O_NOFOLLOW` first. When that open succeeds, the file is not a link, so its joined path is its resolved path, and no `filepath.EvalSymlinks` walk over every path component is needed. When the open fails, a second open follows links and the path is resolved in full, so a dangling, looping or unreadable file fails as before. This saves about 14 to 15 microseconds per skill: 1.4 ms of a 30 ms first prompt with 100 skills, and about 58 ms with the largest catalogue. A separate `Lstat` was slower and looks the path up again. `TestSkillLinkDecisions` and `TestOpenSkillLinkReportMatchesFullResolution` check that every accepted `resolved_path` equals the full walk. The behaviour is described in [skill discovery](../requests-and-replay.md#skills-agentsskills). Measure again with `bench --compare --turns 0 --catalog global`, `combined` and `maximum`.

## Model catalogues

### Provider catalogue resolution

Checking the signature and payload of a downloaded model listing costs well under 1 ms. Resolving a listing of 300 records costs about 45 ms, so resolution is where large listings spend their time. An invalid listing falls back to the embedded records with one warning.

Two changes cut the cost of large listings. A message snapshot keeps only the selected and locally configured models, and provenance is derived when someone inspects it. With a cache of 10,000 downloaded models this brought a whole process from about 8 seconds and 2.7 GiB to about 460 ms and 330 MiB. Catalogue resolution also builds the embedded defaults once, computes the endpoint kind of each provider once and decodes only the fields that a listing supplies. Supplied prices and effort lists use their own storage, so a listing cannot change the shared embedded records. With [plain JSON](#plain-json-model-catalogue) listings and on-demand lookup, an invocation reads the JSON file and overlays only the models it resolves, rather than overlaying every entry up front. With 10,000 downloaded records (`--provider-cache maximum`), a whole process takes 75 to 76 ms and about 54 MiB (about 80 ms on `openai-chat`), down from about 380 ms when every record was overlaid eagerly. With 100 records (`--provider-cache typical`), a process takes 25 to 30 ms. Overlaying all 10,000 records in full (`BenchmarkProviderDataResolution/10000`) takes about 95 ms and 92 MiB.

Measure again with `bench --protocol fake --turns 0 --provider-cache maximum --warmups 3 --samples 10 --memory-launcher PATH` and `go test -tags sqlite_omit_load_extension -run '^$' -bench BenchmarkProviderDataResolution -benchmem ./internal/models`.

### Plain JSON model catalogue

Each provider's downloaded model listing is one plain JSON file. Every invocation reads, decodes and checks it in full, then keeps it in a map by model identity. Records are laid over the embedded records only when a command resolves them. The format is described in [stored listings and lookup](../providers-and-accounting.md#stored-listings-and-lookup). An indexed binary format made a listing of 10,000 records almost free, but it needed about 1,000 lines of its own reader, writer and damage tests. Plain JSON adds 0.3 to 0.5 ms for a typical listing of 100 records, and about 51 ms and 29 MiB for 10,000 records, the largest listing that a refresh accepts. A file damaged after a refresh makes the whole listing of that provider unavailable. Measure again with `go test -tags sqlite_omit_load_extension -run '^$' -bench Read ./internal/models/listing`.

## Local models and connections

### Local deployment checks

The [local model recipe](local-models.md) passes text, one and two tool calls, tool continuations and cancellation against Ollama and llama.cpp with the same small Qwen3 model.

### Matched live CLI endpoint comparison

The generic Chat Completions settings and the verified local recipe perform alike against local servers. llama.cpp answered in about 65 to 105 ms per invocation and Ollama in about 180 to 240 ms. uio itself used about 22 MiB of memory. Measure again with `sh tools/local-model-test.sh` and the `UIO_LOCAL_BENCH_BINARY` and `UIO_LOCAL_MEMORY_LAUNCHER` variables.

### llama.cpp connection isolation diagnostic

The pinned llama.cpp server closes a keep-alive connection after a streamed answer. The client can reuse that connection before it sees the close. uio keeps its normal transport and its rule never to repeat a POST that may have arrived. Instead, the repository builds the server with [a narrow completion correction](../../../tools/local-model-server/README.md). With it, each six-request probe uses one new connection and reuses it five times. A regression test covers an EOF after a pooled POST was received.

### Connection adoption

uio keeps the default transport and does not open a connection early. A measurement transport opened one TCP connection after the attempt was journaled. It changed medians by well under a millisecond in either direction. The safe window starts only after admission and journaling, so there is little setup work to overlap.

## Tools and Bash

### Multi-tool task baseline

The [multi-tool task workload](workloads.md#multi-tool-task-workload) makes 10 requests and 11 Bash calls. It takes about 220 ms, with every adapter. Tool execution is most of that time: about 14.5 ms per Bash call, including Bash startup, the supervisor and the durable start record. One large build log dominates the request bytes, because every later request sends it again. Bytes stand in for tokens here, because the recorder does not count tokens. Measure again with `bench --operation task --turns 0 --warmups 3 --samples 10 --instrument --storage-growth`.

### Tool output limit

A cut tool output keeps a quarter of its budget from the start and three quarters from the end. A `[SIZE omitted, about T tokens]` marker joins the two parts, and the cuts move to line boundaries. In a live trial with a free model and four failing builds, this cut found the cause in 12 of 12 runs. Keeping only the start found it in 3 of 12. A budget of 16 KiB matched 32 KiB in every run at half the prompt tokens. A budget of 8 KiB lost a linker error whose cause sat 8.7 KB before the end. The [token limit](#tool-output-token-limit) is sized from that 16 KiB result.

### Tool output token limit

`tools.output_tokens` (default 8192) limits a tool output in tokens, so a cut excerpt costs about the same whatever its layout. OpenAI models count exactly with the embedded `o200k_base` vocabulary. It adds 7 MB to the binary and takes 6 to 19 ms to build on first use, so output shorter in bytes than the limit is never encoded. Other models use an estimate from character classes, fitted on the Claude counts of the `tools/tokencount` corpus. It is within 18% on that corpus and within 31% on a fixture left out of the fit. No fixed ratio to `o200k_base` fits Claude: the ratio ranges from 1.09 to 2.01. The last 16 KiB of a build or test log is 8,000 to 8,900 Claude tokens, so 8192 tokens keeps what the byte limit kept. On the multi-tool workload this adds about 2% request bytes and 3 to 5 ms. Measure the estimate again with the `internal/tokens` tests, and the workload with `bench --operation task`.

### Whole output files

uio writes the [whole output](../tools-and-supervision.md#whole-output) of a command to a file when the model does not see all of it. A command with small output creates no file. Such a run takes about 88 ms with and without the feature, because the folder of the run costs less than the variation between samples. With just under 16 MiB of output, the fastest of six rounds took 541 ms with the file and 533 ms without it. Other work on the machine made single rounds up to 300 ms slower, so the cost of about 10 ms is a rough value. Measure again with the `tools` and `tool-flood` operations of `bench`, in alternating rounds of a binary from before the feature and one with it. The effect on solved tasks and their cost is not measured yet.

### bash_session

A script in [`bash_session`](../tools-and-supervision.md#bash_session) restores and saves all state of the session, so its cost grows with the state. These are times per call, as the mean of 20 calls:

| State | Bash 3.2 of macOS | Bash 5.3 |
| --- | --- | --- |
| `bash -c true`, for comparison | 1 ms | 4 ms |
| Little state | 12 ms | 15 ms |
| One text of 1 MB | 64 ms | 43 ms |
| An array of 20,000 numbers | 295 ms | 84 ms |

The time for the array is the reason for the limit of 1 MiB. The effect on solved tasks and their cost is not measured yet.

### Bash output transforms

[Bash output minification](../tools-and-supervision.md#tools) keeps a transform only when it saves measured tokens. The corpus in `tools/tokencount/testdata/corpus` holds real command outputs. `go run ./tools/tokencount` counts every transform on it with `o200k_base` and with cached Claude counts. The decisions that hold:

- **Final frames** turn progress output into its last state. This saves 96% on `git clone --progress` and 26 to 33% on a `curl` download.
- **JSON compaction** saves 12 to 28% for `o200k_base` and 8 to 21% for Claude on every JSON output. Only arrays above 1 KiB are broken, one element per line and without indentation, so a cut ends on a record boundary. This costs at most 1%, while indentation that shows nesting gives up most of the saving.
- **Whitespace** removal saves 1 to 3% on `git clone` and `git log --stat` and loses nothing a reader needs.
- **Fit steps** run only on output over the limit. Shortening strings and dropping URL members let 10 whole GitHub issues reach the model instead of 2, and all 100 tags instead of 33. Folding similar lines saves nothing on the corpus, but stays for long logs that differ only in counters and times.
- **Markup** joins the tags of XML, which saves 4 to 23%. It keeps one line break between the tags of HTML, because joining HTML can remove a visible space between words.

In live trials with free models, compact JSON was not misread more often than indented JSON: 10.0% against 11.8% wrong answers, and the intervals overlap. When an excerpt was cut, the model asked for more commands and did not answer. Compaction that let the whole output fit removed that extra request. In agent sessions, Bash output was 4 to 7% of the input tokens, and most of it was source files, which no transform may shorten. So the candidate transforms in `tools/tokencount/candidates.go` (`columns`, `jsonstream`, `identical` and `progress`) stay out of the Bash tool until sessions use the programs they help.

### Parallel Bash commands

The Bash tool accepts a list of commands that run at the same time. A list costs about the time of its slowest command, not the sum. With three commands of 100, 200 and 300 ms in the first step of the [multi-tool task workload](workloads.md#multi-tool-task-workload), the whole process took 19% less time when it waited for `all` results, and 28% less when it returned after the first result (`early`). With a single command the saving is zero, and the command labels and the longer tool description add about 2% request bytes. The ChatGPT subscription accepted the strict schema with `minItems` and `maxItems`, and the model sent two independent commands as one list. Measure again with `bench --operation task --tool-latency-ms 300 --task-commands 3`.

### Shell sandbox

The sandbox adds about 10 ms per command, almost all of it `sandbox-exec` itself. Against a model latency of seconds per step, that is 1 to 2% of a step that runs one command. Preparation reads the Git commit identity with one `git config --get-regexp`, which keeps the policy setup under 8 ms. Without network, uio sets `GOSUMDB=off`, because modules can only come from the user's cache. `TestGoBuildOffline` keeps that working. The default network mode stays `off`. The built-in proxy hosts also accept uploads. The walk for hidden files takes about 4 ms for this repository and 210 ms for 50,000 files. It runs in the background while the first request is sent. Measure the start cost again with `go test -run '^$' -bench BenchmarkCommandStart ./internal/sandbox`, and the workload with `bench --operation task --sandbox off` and `--sandbox on`.

### Go build cache

With the build cache helper, a project starts from the results in the user's own Go cache. The times below are the first and the second run of a command on an Apple M6, with a private cache that starts empty and a user cache that holds the results. Without such results in the user's cache, the first run builds as before.

| Command | First run without | First run with | Second run without | Second run with | Private cache without | Private cache with |
| --- | --- | --- | --- | --- | --- | --- |
| `go test` of a package that imports `net/http` | 2.9 s | 0.16 s | 0.12 s | 0.13 s | 130 MB | 0.2 MB |
| `go test ./internal/store` in this repository | 11.4 s | 0.29 s | 0.28 s | 0.29 s | 109 MB | 0.01 MB |
| `go vet ./...` in this repository | 13.1 s | 0.19 s | 0.15 s | 0.18 s | 261 MB | 0.01 MB |
| `go run` of a program that imports `net/http` | 2.3 s | 0.12 s | 0.04 s | 0.10 s | 108 MB | 0.06 MB |

Starting the helper and asking it for each result adds about 20 ms or less to a later command. A repeated `go run` takes longer, because Go keeps linked programs only in its own cache. Copying a small base cache to every project with `clonefile` also saves the space, but it takes about 100 ms for 75 MB, and uio would have to build and refresh that base. Measure again with an empty folder in `GOCACHE`, once with `GOCACHEPROG="uio __gocache $HOME/Library/Caches/go-build"` and once without.

### Editing with apply_patch: live runs

These runs had `apply_patch` turned on, as with `tools.apply_patch = true`. The prompt then explains it in the format of the `edit_format` of the model. Claude models default to `search_replace` and every other model to `apply_patch`. Without a record value the format follows the model family, so a Claude model behind OpenRouter or a custom provider also gets its own format. For edits over several lines, `gpt-6-sol` and `claude-sonnet-5-5` both used `apply_patch` in every run with the guidance, and no edit failed. Claude never used it when the command was only named. The guidance cost GPT 3 to 5% more input tokens. Claude spent 22% less with `search_replace`, because it finished in fewer steps. For single-line edits the guidance neither helped nor caused failures. Live runs also led to these rules:

- An `@@` line may hold a bare name or unified diff numbers.
- A hunk may start at its anchor line.
- A hunk whose old lines are still in the file is never reported as already applied.
- `apply_patch` locks the working directory from reading to writing, so parallel commands apply one after another and do not undo each other.
- Claude used GNU `sed -i` first, which macOS rejects. A line on `sed -i ''` took failed edits to zero and saved one step per run. The prompt holds that line only when `tools.apply_patch` is `false`.

No model used a native edit tool, so uio has none. Measure again with live runs on fresh Git repositories that compare every file byte for byte, with two or more runs per task and arm.

### Editing with git apply, sed and patch

Without `apply_patch`, the prompt explains the commands of macOS. These results come from small test files, not from live model runs:

| Case | `patch` | `git apply` | `sed -i ''` |
|---|---|---|---|
| The change does not match | can apply with wrong context lines, exit 0 | writes nothing, exit 1 | writes nothing, exit 0 |
| One of two changes fails | writes the other one, exit 1 | writes nothing, exit 1 | not tested |
| The same patch again | reverts the first edit, exit 0 | writes nothing, exit 1 | not tested |
| Parallel edits of one file | not tested | can lose edits | can lose edits |

- `patch` asks whether to reverse a patch that is already applied. Stdin is empty, so it takes the default answer, yes. `-N` prevents this.
- `git apply` refuses wrong line counts, which models often write. `--recount` accepts them. With it, a second file in the patch is misread unless a `diff --git` line comes first, so the prompt asks for one file per patch.
- `git apply` needs unchanged lines around a change. When the same lines occur more than once, it picks a place without a warning.

## Prompt caching

### Prompt cache prefix and hit rate

Every request extends the previous one byte for byte. The system text and tool schema are frozen per conversation, and the project context is part of the first message. Changes of directory, settings or tool access go into the new message as notices. The [prompt prefix check](workloads.md#prompt-prefix-check) confirms that the prompt, setting, skill, fork and tool cases are append-only for all three protocols. Forks and the conversations of one project share a project-scoped cache key.

- **The ChatGPT subscription needs a `session_id` header.** With `prompt_cache_key` alone it read almost nothing. With the key also sent as a `session_id` header, every request after the first read about 98% of its input, with and without pauses.
- **Anthropic keeps one top-level cache marker.** Explicit breakpoints on the system prompt and the last block brought no gain on append-only requests. Each request read the whole previous prefix and wrote only what it appended.
- **An interrupt appends and does not start a new epoch.** A rebuilt request drops earlier reasoning, so it reads only the shared start. Appending cut the uncached input after an interrupt by about a fifth on the OpenAI API and Anthropic, and the saving grows with the conversation.
- **Hit tolerance.** The subscription reads in 128-token blocks and can stop one block short, so a request counts as a hit when it reads all but 256 tokens or 1% of the previous input.

Measure again with the prompt prefix check, and live with `uio usage -c REF`, which shows cache reads and miss reasons per request.

#### Tool access

Tool access is not part of the epoch contract. The tool definitions stay in every request, the next message announces a change of access, and a call made while access is revoked gets a refusal result. Every on and off sequence of the [prompt prefix check](workloads.md#prompt-prefix-check) is append-only and keeps the cache key, for all three protocols. In a live run on the subscription, every switch kept reading the previous prefix, and 79.5% of all input came from the cache.

#### Structured output and the prompt cache

A `--schema` run in native structured output mode costs one uncached request. On the OpenAI API and the subscription the schema changes the request from its start, so that request read nothing. The request after it read only the turns before the schema run. On Anthropic the schema adds about 260 tokens before the conversation, with the same effect on the turns of the conversation. Prompt mode keeps the cache, because the schema then travels in the appended message. uio reports these misses as `unexplained`, because the miss reasons do not consider the schema.

### Shared project context

A first message opens with the project context (`AGENTS.md` and the skill catalogue). The request comes after it ([the first message](../requests-and-replay.md#the-first-message)). So new conversations in one directory share every byte up to their request. A subagent has another system prompt than its parent, without the line on delegation, so it writes its own copy of the project context to the cache. `TestFirstRequestsShareProjectContext` checks this for all three protocols. On Anthropic the project context gets a breakpoint of its own. With it, three first requests that share all of the project context cost $0.0055 together instead of $0.0409. Every request uses the project-scoped cache key. Four parallel subagents at about 36 requests a minute on one key read more from the cache than with a key per conversation, so there was no sign of harmful concentration.

#### Subagent reads on OpenAI endpoints

On OpenAI endpoints a subagent pays for the project context in full. The subscription reads a shared prefix only within the last 128-token block of an earlier request, and the API read none at any distance. The system prompt of a subagent has no line on delegation, so its requests differ from those of the main agent before the project instructions. A warm-up request before the subagents broke even on the subscription and saved nothing on the API, so uio sends none.
### Prompt cache lifetimes

`go run ./tools/cachecost` prices one conversation under several cache lifetime policies without calling a provider. On Anthropic a one-hour cache is 44 to 57% cheaper when the pauses between prompts are between 10 minutes and an hour. It costs 14 to 19% more when the pauses are shorter than five minutes, and 40 to 46% more when they are longer than an hour. Mixing a one-hour breakpoint before the prompt with five minutes at the end is never clearly better than one hour everywhere. On the OpenAI Responses API, a 12-hour lifetime costs 38 to 48% more when every pause is shorter than 30 minutes, and 55 to 63% less from 40 minutes. Which lifetime is cheaper overall depends on how the pauses are spread, so the defaults stay at five minutes and 30 minutes.

#### Live checks

`go run ./tools/cachecost probe` replays recorded requests and answers from `tools/cachecost/testdata/probe` without a key, and `-record` sends them again. The live lifetimes behave as documented, and every measured conversation cost was within 2% of the simulation, so the break-even model holds for both providers. The probes use code-like filler, because the safety filter of Anthropic refused random English words, which made those runs say nothing about the cache. The ChatGPT subscription refuses any `prompt_cache_options` lifetime with HTTP 400, so uio never sends one to it. The endpoint facts are in the [provider fact review](../provider-fact-review.md#prompt-cache-lifetimes).

## Images and PDFs

### Images through cat

The model sees an image only when a command prints it, so the system prompt tells a model that reads images: "Call cat on images to see them." The live runs used the wording "To see image files, print them with cat." Without that line, no tested model ran `cat` on an image. Models tried Python, `tesseract` or `sips` instead, and used two to five times the input tokens and more steps. With the line, `nvidia/nemotron-3.5-super-vl:free`, `gpt-6-luna` and `claude-haiku-5-5` all ran `cat` within three commands and answered correctly. The short wording costs about 9 tokens instead of 35 and worked as well on the paid models. The free model gave different results for the same wording on the same day, so it cannot tell wordings apart. A model that does not read images never gets the line. Measure again with live runs on a project that holds one image whose content answers the question.

### Image shrinking

An image that is too large for the model is shrunk and sent as the smallest of three versions: PNG at the default level, JPEG at quality 90, or the original. JPEG wins for photos and most screenshots. PNG wins for flat graphics such as charts. The original wins when the PNG encoder of Go writes more bytes than the tool that made the file. `BestCompression` saves 5 to 25% on screenshots but is four times slower, and on a photo it took 31.6 s instead of 224 ms. Quality 85 saves another 13%, and quality 75 shows faint artefacts around text. In a live check, a 14 MB screenshot reached `claude-haiku-5-5` and `gpt-6-luna` as JPEGs under 100 KiB. Both models read the small text, and the token estimates were within 2% of the reported counts. Measure again with `go test -run '^$' -bench BenchmarkFit ./internal/mediafile`.

### PDF input

uio estimates 2,500 tokens per PDF page on every provider (`core.DocumentTokens`), which is above every measured page. Claude counts about 1,568 tokens per page image plus its text, and measured pages cost 1,556 to 2,064 tokens. OpenAI counted only the text of a page that holds only text. So the estimate is about 15 to 20% high for text pages and up to 55% high for scanned pages, and a dense page with small text can cost more. Both `claude-haiku-5-5` and `gpt-6-luna` read a table value and a scanned meter reading correctly, and both ran `cat report.pdf` themselves when the file was only in the project. The native PDF engine of OpenRouter is not verified live.

## JSON stream under pressure

`internal/output/stream.go` bounds its queue by record count (`streamQueue = 1024`), not by bytes. Measured on Apple M1 (`darwin/arm64`) with `BenchmarkStreamUnderPressure`, `TestStreamSlowAndStalledPressure` (`internal/output/stream_test.go`), `TestJSONStreamReportsCommandsAndChecks` and `TestStalledStreamReaderCannotHoldTheRun` (`e2e/json_stream_test.go`):

| Scenario | Peak memory / allocations | Cancellation / completion time | Leases remaining | Stored run status |
| --- | --- | --- | --- | --- |
| Large final result (1 MiB answer across `turn.finished` and `run.finished`) | 8.17 MiB allocated (106 allocs) | 1.98 ms/op | 0 | `completed` |
| Full 1,024-record queue of mixed `command.finished` and `text.delta` events | 1.77 MiB allocated (37,115 allocs) | 1.98 ms/op | 0 | `completed` |
| Full 1,024-record `text.delta` queue held by a blocked writer | +1,090 KiB live heap | `Emit` after `Hurry`: < 1 ms; `Finish` returns `ErrStalled` in 2.001 s | 0 | `cancelled` |
| Slow reader draining line by line (`TestJSONStreamReportsCommandsAndChecks`) | Bounded by the 1,024-record queue | Completes with all events in order and 0 dropped | 0 | `completed` |
| Stalled pipe reader with `SIGTERM` during a blocked write (`TestStalledStreamReaderCannotHoldTheRun`) | Bounded by pipe buffer and queue | 2.30 s (`pause_before_finish`, includes 2 s `StreamGrace`); 0.18 s (after run finished) | 0 | `cancelled` (pre-finish) / `completed` (post-finish) |

**Decision:** Do not add a separate byte budget or delta-merging layer. Command events carry only identifiers and outcomes (never raw commands or tool output), so a full 1,024-record queue stays around 1 to 2 MiB of live heap, backpressure bounds memory under slow readers, and `Stream.Hurry` with the 2-second `StreamGrace` ensures signals release the lease and exit promptly even when a reader stops reading without closing stdout.

## Subagent root watching

`watchRoot` (`internal/usecase/subagents.go`) waits for the exit of the root process with `procinfo.WatchExit` (`kqueue` with `EVFILT_PROC` and `NOTE_EXIT`), which detected an exit in 0.64 ms on an Apple M1. It checks SQLite for a cancellation every 500 ms, so a waiting subagent makes 2 queries per second, and it reads the boot ID once per process. Polling the process through SQLite would need far more queries for the same response time. Measure again with `TestWatchExitDetectsChildExitWithin100ms` in `internal/procinfo/watch_test.go`.

## Long stream allocations without frame buffering

The stream parsers in `internal/provider/openaichat` and `internal/provider/anthropic` do not keep the raw SSE frames. Keeping them would allocate about 70 to 85% more bytes on a long stream. On an Apple M1, `BenchmarkLongStream` takes 38.9 ms and 22.29 MB per operation for `openaichat`, and 44.1 ms and 28.18 MB for `anthropic`.

## Lazy run work and large Git repository snapshots

A run starts `fileTracker` (`internal/usecase/files.go`), the hidden-path walk (`sandbox.Build`) and the secrets scan (`newTool`) only when it launches its first command. `sync.Once` keeps that work ahead of every command. So in this repository an answer-only prompt with tools on takes about 26 ms on an Apple M1 with a warm cache, close to the 24 ms of `--tools=off`. Doing the work at the start of every run would take about 200 ms.

To pick a Git snapshot limit, a 150,000-file Git repository (150 directories of 1,000 files on APFS) was measured with `snapshot.Open` and `snapshot.Take`:

- `snapshot.Open`: **10.4 ms**
- `git ls-files -z --cached --others --exclude-standard` (150,000 files): **204 ms**
- `snapshot.Take` #1 (first, seeded from project index): **1.26 s**
- `snapshot.Take` #2 (warm): **1.06 s** (2.32 s combined per run with two snapshots)

**Decision:** Set `snapshot.MaximumGitFiles = 100_000` (matching `snapshot.MaximumFiles` for non-Git folders). Repositories above 100,000 tracked and untracked files stop after the `ls-files` count, skip `stat` and `git add -A`, write no `file_changes` row, and print a one-time notice per project that undo is off for that repository. `sandbox.DependencyFolders` also skips `.tox`, `.mypy_cache`, `.pytest_cache`, `.next`, `.nuxt`, `.turbo`, `.zig-cache` and `Pods` during `FindHidden` walks while keeping secret-file pattern rules active inside them.
