# Extended measurement fixtures

Build a release executable with bundled SQLite using `make darwin-arm64`. Compile `tools/bench-launcher/main.c` and pass it with `--memory-launcher`. Use `tools/bench --binary PATH --protocol openai-chat|openai-responses|anthropic|gemini --instrument --storage-growth`, selecting one protocol per invocation. The recorder serves synthetic responses over a private verified TLS certificate. It sends no hosted inference request.

| Operation | Behaviour | Expected provider POSTs |
| --- | --- | --- |
| `skill` | Explicitly request `/skill:global-0000` from the frozen global catalogue | 1 |
| `tools` | Execute Bash `printf benchmark-tool`, then return its result | 2 |
| `tool-large` | Produce 256 KiB of synthetic output, retaining the configured model projection (32 KiB unless `--tool-output-model-bytes` says otherwise) | 2 |
| `tool-flood` | Produce just under 16 MiB of synthetic output, which uio also writes to a file for the model | 2 |
| `tool-repeat` | Perform three sequential large-output calls with stable call IDs | 4 |
| `fork` | Fork a closed source with `--turns 1,100` | 0 |
| `epoch` | Enable tools on a closed source seeded without tools, `--turns 1,100`; with `--storage-growth` a new epoch fails the sample | 1 |
| `near-limit` | Send 5,000 synthetic characters with context 6,000 and output reserve 128 | 1 |
| `refusal` | Refuse the request under context 512 with output reserve 128 | 0 |
| `retry` | Return HTTP 503 with reported zero usage and Retry-After zero, then succeed | 2 |
| `cancel` | Hold a flushed stream until the one-second run deadline cancels it | 1 |
| `task` | Scripted ten-turn coding task over a restored fixture repository; see [multi-tool task workload](#multi-tool-task-workload) | 10 |
| `fork-prompt` | Fork the seeded conversation during seeding, then send a tool-free prompt in the fork | 1 |
| `setting` | Send a tool-free prompt with `--max-steps 7`, which adds a settings notice | 1 |
| `summary-prompt` | During seeding, compact, accept the summary and send its first turn; then send the second turn. Chat Completions only | 1 |

`--operation skill --catalog global --turns 0,1,100,1000` creates 100 synthetic global skills and seeds tool-enabled ordinary prompts. Only measured invocations explicitly request the skill. The recorder requires the explicit invocation note, so a plain prompt cannot silently pass as a catalogue lookup. All adapters can compare matched arms. Other catalogue fixtures remain restricted to fresh prompt measurements.

These context sizes exercise the application's conservative byte estimates; they do not establish provider tokenization. Refusal and deadline cases retain actual exit 4 with their diagnostics. Certificate and proxy refusal modes retain actual exit 1. The retry fixture supplies known zero usage so budget admission can permit the next physical attempt. Ambiguous transport failures retain separate no-repeat regression coverage.

Tool continuations must preserve their previous model-visible prefix and include the actual Bash result. The recorder computes ordered semantic hash chains over every physical POST, keeping generation controls and opaque fields and separating cache routing identity. Real tool results include measured duration, so tool operations use one arm and retain their actual hashes. `--compare` rejects tool operations rather than asserting identical inputs. Other operations can alternate matched binaries against the same closed seed. Restoring the same seed produces the same next epoch namespace in both arms; it does not merge that namespace with the source epoch.

## Prompt prefix check

For every POST the recorder reports how many bytes it shares with the previous POST of the same conversation, compared in the order a provider reads a prompt: every field except the conversation items (model, tools, system text or instructions, generation controls), then each item. Raw JSON field order differs per adapter, so raw bodies are not compared. The first measured POST of a seeded case is compared with the seed's final POST, which every sample restores. `prompt_cache_key` only routes a request, so a changed key is reported separately. Sample rows carry `prefix_per_post` with `shared_bytes`, `previous_bytes` and `cache_key_changed`; the console and `summary.json` add one `prefix` line per arm, where a break reads `POST:shared/previous`:

```text
  prefix posts=10 compared=9 append_only=9 breaks=none cache_key_changes=none
```

A POST that should only append must share all of its predecessor's bytes. Use `--turns 1` or more with `prompt`, `fork-prompt`, `setting`, `skill --catalog global` and `summary-prompt`, and `task` for a tool loop. `epoch` and the tool operations on a seed without tools must be append-only too, because tool access does not change the request prefix. `--seed-access` lists the tool access of the seed turns as `on` or `off`, repeated over the turns (default `off`; `on` trusts the directory), so `--operation epoch --turns 2 --seed-access on,off` measures the third step of an on, off, on sequence and `--operation prompt --turns 1 --seed-access on` measures revoking access. Results are in [performance findings](findings.md#prompt-cache-prefix-and-hit-rate).

The check compares POSTs within one conversation. Across conversations, the end-to-end test `TestFirstRequestsShareProjectContext` asserts for all three adapters that the first requests of two conversations in the same directory share every byte up to their request, that the system prompt of a subagent is the same up to the line on delegation, and that Responses requests, and Chat requests with `chat.cache_key = "standard"`, send the same cache key ([findings](findings.md#shared-project-context)).

## Other fixtures

`--auto-cleanup-hours N` sets the automatic cleanup interval for older builds that exposed it in config. The shipped build uses a fixed 24-hour interval so the usual invocation only reads the previous claim. `--catalog combined|maximum|deep --turns 0` exercises repository/global instructions and skill selection, maximum bounded catalogues and deep paths. `--network loopback|hostname|h2|delay|tls-failure|proxy-failure` selects a [transport fixture](#transport-fixtures).

`--provider-cache typical|maximum|stale|overrides` writes a synthetic OpenRouter listing into the global folder: 100 records, 10000 records with 512-byte identities, 100 records observed 48 hours earlier, or 100 records that the settings file each assert a `context_window` for. Prompts select another provider, so they never refresh it. The fixture is written in the cache format of the tree the bench is built from, so builds that store the cache differently cannot share one `--compare` run: measure each with a bench built from its own tree, as the [plain JSON model catalogue findings](findings.md#plain-json-model-catalogue) do. `--seed-all-arms` rotates the seed turns through the compared binaries, so state that a build writes on its first invocation against a database is present for every arm, as it is after any earlier invocation of that build. It needs at least one seed turn per binary.

Closed-seed verification checkpoints outside the measured process interval and checks database integrity, foreign keys, closed runs and leases, resolved tool calls, valid JSON and contiguous segment ordinals. It records page/freelist counts, ordered replay hashes and prompt/tool/diagnostic/raw byte subsets. Before/after reports distinguish WAL/SHM bytes before verification from files present during verification, because the verifier can create shared memory. These closed observations are not live-process WAL peaks. Logical storage can grow while database file size stays fixed by consuming existing pages; fork/reset costs are therefore recorded separately with logical counts and bytes.

Shared settings, request segments and the request journal live outside the event rows. Event JSON bytes alone therefore do not describe total retained evidence; closed database size includes these tables. Release binaries with different schemas need their own valid seeds and compatible recorders. For semantic comparisons use a valid common-schema seed and explicitly identify any compatibility overlay; do not interpret separately captured paths as matching replay hashes or use a compatibility build as a release timing baseline.

Private process RSS uses `RUSAGE_SELF` at teardown before measurement-report encoding. It excludes reaped descendants but does not claim an exact post-exit high-water reading. The tiny launcher excludes inherited recorder memory; its wait RSS can include a larger reaped descendant. `TestLauncherExcludesRecorderHeap` in `tools/bench` compiles the launcher with the system C compiler, when one is available, and verifies 8/64/8 MiB allocations under a 256 MiB recorder heap and a separate 8 MiB parent with a 64 MiB reaped child.

Repeat each workload in three independent batches with `--warmups 3 --samples 10`, keeping interleaved arm order and raw warmups, expected failures, platform/build information and counts. Use ordinary medians and nearest-rank p95 within each batch. Report ranges across batches rather than treating pooled samples as independent experiments. Recorded results and remaining boundary limitations are in [performance findings](findings.md).

## Transport fixtures

`tools/bench --compare ... --network loopback|hostname|h2|delay|tls-failure|proxy-failure --instrument` compares complete CLI invocations against identical restored seeds.

- `hostname` resolves localhost, so it says nothing about external DNS.
- `delay` adds 20 ms before the server handles each accepted TLS connection. It does not imitate an Internet link.
- `tls-failure` and `proxy-failure` need a fresh prompt. They must end with exit 1 and no provider POST, and are counted apart from unexpected failures.

The recorder keeps the final wire hash and an ordered semantic hash chain over every POST. The chain leaves out only `prompt_cache_key`, which is checked separately: every Responses sample must send the same project key, because all samples start in the same directory with the same settings and files.

HTTP traces are kept until the response closes. HTTP/2 may finish a write callback after the response headers, so a trace value that has not arrived by then stays absent.

Tests cover the reuse of connections after a complete response, idle expiry, a close by the server, a cancelled request followed by a healthy one, and EOF after a received POST. uio never repeats a POST that may have arrived. The connection pool belongs to one invocation, so no connection stays open between CLI processes. The [connection adoption](findings.md#connection-adoption) finding explains why uio does not open connections early.

These fixtures cannot show what a hosted cache does. Cache lifetimes, minimum sizes and routing come only from live runs, which the [findings](findings.md#prompt-cache-prefix-and-hit-rate) record.

## Multi-tool task workload

`--operation task --turns 0 --instrument` replays a scripted coding task through the real CLI, Bash tool and storage. It measures end-to-end task cost rather than one mechanism. The recorder plays the model and sends the same ten responses for every protocol and sample:

| POST answered | Scripted response |
| --- | --- |
| 1 | Three independent read-only calls in one turn: `ls -R`, `grep -rn '()' lib \| sort`, `cat README.md` |
| 2 | `cat test.sh` |
| 3 | `sh scripts/build.sh`, about 188 KiB of build log reduced to the configured model excerpt (the binary's default unless `--tool-output-model-tokens` or `--tool-output-model-bytes` says otherwise), whose start and end reach the model |
| 4 | Edit: write `lib/multiply.sh` with a bug |
| 5 | `sh test.sh`, which fails with exit 1 |
| 6 | `cat lib/multiply.sh` |
| 7 | Fix: rewrite `lib/multiply.sh` |
| 8 | `sh test.sh`, which passes |
| 9 | `grep -rn multiply lib test.sh \| sort` |
| 10 | Final text answer |

The task makes 10 POSTs and 11 Bash calls; the CLI runs calls of one turn in order. The fixture repository is a small shell calculator in `tools/bench/testdata/task`. It is embedded in the recorder, so cross-compiled recorders need no checkout, and it is restored into the working directory before seeding and before every sample, outside the timed invocation. Edits use heredocs rather than `sed -i`, and directory-order output is sorted, so tool output does not depend on the platform's `sed` or on directory order. BSD and GNU tools still format some output differently, such as `ls -R` headers, so hashes and byte counts are compared within one platform. Each request must keep the previous request as an unchanged prefix, carry a result for every previous call ID and contain that call's expected output, such as the failing check, so a task cannot pass with a skipped or wrong command.

`--tool-latency-ms N` (0 through 1000) prefixes each command with `sleep`, modelling slower tools separately from process overhead. The sleep is part of the model-visible command, so batches with different latencies are separate experiments. Requested sleep is a lower bound: measured tool time also includes process creation and scheduling.

`--task-commands N` (1 through 5) replaces the first step with N independent read-only commands: the three above, then `head -n 3 scripts/build.sh` and `cat lib/calc.sh`. Command i of N sleeps (i+1)/N of `--tool-latency-ms`, so the commands finish in list order whether they run one after another or at the same time, and every sample delivers the same results in the same requests. They are separate calls by default; `--task-list` sends them as one Bash call with a command list, and `--parallel-results early|all` sets the parallel-results mode for older builds that exposed it in config (the shipped build always uses early results). `--minify-output on|off` sets `tools.minify_output` the same way, and `--sandbox on|off` sets `sandbox.enabled`, which changes the requests (the sandbox description) and adds the sandbox's start-up time to every call; the task prints no JSON and reads files with viewers, so both settings produce the same requests. A list counts as one call. With early results a list delivers its first command in the next request and the others one request later, which the request checks allow for exactly that step. The recorder reads the Bash schema from each request and encodes calls in the shape the measured binary declares, so binaries from before command lists can run the separate-call arms.

`--tool-output-model-tokens N` (1 through 1048576) sets `tools.output_tokens` for every real-adapter operation. `--tool-output-model-bytes N` writes the byte key `tool_output_model_bytes` instead, for binaries from before the limit was counted in tokens; the recorded baselines up to the token limit used `--tool-output-model-bytes 32768`. At most one of the two is accepted, and without either the binary's default applies. The recorder's model has no `tokenizer`, so the token limit is counted with the `generic` estimate. In the task the limit bounds the build log excerpt that every later POST resends. Both values are recorded in the manifest, and batches with different values are separate experiments.

Each sample row reports, besides whole-process `process_ms`:

- `tool_ms` and `tool_calls`: the time the invocation waited for tool results, and the number of calls. Each call has one private `tool_execution` span, from before its commands' durable start records until its result is committed and delivered, so it includes Bash startup, the tool supervisor and the result commit; `tool_wait` spans, in which a model answer waits for commands still running, add to `tool_ms` without counting as calls. Tool time therefore requires `--instrument`.
- `requests`: POSTs, which must equal 10.
- `request_bytes_per_post` and `request_bytes`: the JSON body size of each POST in order, and their sum over the task. The body is what the model sees plus a few fixed protocol fields (model, stream, output limit and the Responses cache key). Bytes stand in for tokens because the recorder does not tokenize.
- `normalized_request_sha256`: the ordered semantic hash chain with measured tool durations (the `duration_ms` field and the duration in command labels) and the private temporary directory masked.

`summary.json` and the console add a `task` block per case: POSTs, tool calls, tool median/p95, median cumulative request bytes, the per-position median of each POST's bytes, dropped measurement events and the normalised chain. Two batches can be compared by diffing those two console lines.

Tool results carry their measured `duration_ms` to the model, so tool output is not deterministic and `--compare` is rejected for this operation, as for the other tool operations. A task batch is a single arm: exact semantic hash chains stay in the raw rows, and every successful sample must produce the same normalised chain, otherwise the sample fails. That chain is stable across batches of one build, protocol and platform. A sample also fails when it makes a different number of POSTs or tool calls, or drops measurement events. The manifest records the prompt, every scripted command with its latency prefix, the expected POST and call counts, the configured latency, the first-step command count and list choice, `parallel_results` and a digest of the fixture files; `minify_output` records the minification control.

Run three batches with `--warmups 3 --samples 10 --instrument --storage-growth` for each adapter:

```sh
make darwin-arm64
go build -tags sqlite_omit_load_extension -o bin/bench ./tools/bench
for batch in 1 2 3; do
  for protocol in openai-chat openai-responses anthropic; do
    ./bin/bench --binary dist/uio-darwin-arm64 --protocol "$protocol" --operation task --turns 0 \
      --warmups 3 --samples 10 --instrument --storage-growth --out temp/performance/task
  done
done
```

The baseline is in [performance findings](findings.md#multi-tool-task-baseline); command lists are measured in [parallel Bash commands](findings.md#parallel-bash-commands).

## Whole-process profile

With `--instrument`, each sample row also splits the time outside Main. The measurement report carries the wall clock at which Main created its recorder, so `startup_ms` is the time from the launcher's clock before exec until then (process creation, dynamic loading, runtime startup and package initialisation) and `exit_ms` the time from `invocation_complete` until the launcher's wait returns (report encoding, exit and teardown). `user_ms` and `system_ms` are the child's CPU time from its wait status. Spans for the assistant record, maintenance and store close separate post-answer storage from maintenance.

`--godebug VALUE` passes `GODEBUG` to measured samples; with `inittrace=1` each row gets `init_ms`, the summed package initialisation clock, and `init_end_ms`, when the last package finished. The trace lines themselves cost time, so take other phases from samples without it.

CPU profiles and execution traces need a measurement build. The `uio_profile` build tag adds `internal/measure/profile_on.go`; release targets never set it, and their binaries contain neither `runtime/pprof` nor `runtime/trace`, which `go tool nm` confirms. `make profile-darwin-arm64` builds it with the release flags into `dist/uio-*-profile`. When `UIO_PROFILE=PREFIX` is set, the build removes the variable from its environment at once, so tools and subagents never inherit it, and writes `PREFIX.cpu.pprof`, `PREFIX.trace` and `PREFIX.process.json` (rusage), refusing to overwrite existing files. It samples CPU at 1000 Hz instead of pprof's fixed 100 Hz, which makes the runtime print a warning about the profile rate on stderr, and starts each profile after a random fraction of one sampling period, so merged profiles of identical invocations are not sampled at the same points. Each measurement span labels its CPU samples with `phase` and logs its edges into the trace.

`tools/bench --profile DIR` gives each measured sample its own `UIO_PROFILE` prefix under `DIR/run-*/CASE-ARM-ORDINAL`, recorded in the row's `profile` field. A release arm ignores it, so it can be combined with `--compare`. Profiling slows the work inside Main by up to about 40% and stretches exit to about 220 ms on macOS while the profile is written ([overhead](findings.md#profiling-overhead)), so take phase timings from release builds and use profiles for where CPU goes. Merge profiles with `go tool pprof -proto DIR/run-*/1-0-*.cpu.pprof > merged.pprof`. Labels are inherited by goroutines that a span starts, including the garbage collector's workers, so attribute CPU samples to spans by their timestamps in the trace (`go tool trace -d=parsed`, `StackSample` against the `Log` events) rather than by label alone.

```sh
make darwin-arm64 profile-darwin-arm64
go build -tags sqlite_omit_load_extension -o bin/bench ./tools/bench
./bin/bench --binary dist/uio-darwin-arm64 --protocol openai-chat --turns 1,1000 --warmups 3 --samples 10 \
  --instrument --auto-cleanup-hours 24 --storage-growth --out temp/performance/process
./bin/bench --binary dist/uio-darwin-arm64 --protocol openai-chat --turns 1,1000 --warmups 3 --samples 20 \
  --instrument --auto-cleanup-hours 24 --godebug inittrace=1 --out temp/performance/init
./bin/bench --binary dist/uio-darwin-arm64-profile --protocol openai-chat --turns 1,1000 --warmups 5 --samples 150 \
  --instrument --auto-cleanup-hours 24 --profile temp/performance/profiles --out temp/performance/profile
```

## Disk writes

`tools/write-trace` is a small library that records the calls with which a process changes the disk: writes with their number of bytes, flushes, commits of SQLite, and files that are created, linked, renamed or removed. It records paths and never content. `bench --write-trace` loads it into uio and adds `disk_writes` to each sample, with one entry for each kind of file:

```sh
clang -O2 -dynamiclib -o temp/write-trace.dylib tools/write-trace/main.c
go run ./tools/bench --binary dist/uio-darwin-arm64 --protocol openai-chat --operation task --turns 0 \
  --warmups 1 --samples 5 --instrument --storage-growth --write-trace temp/write-trace.dylib
```

- **Flushes:** `flushes` counts `fsync`. `drive_flushes` counts `F_FULLFSYNC` and `F_BARRIERFSYNC`.
- **Commits:** the library recognises the last page of a commit in the write-ahead log by its header. The number of flushes is higher, because SQLite also flushes when it starts the log and when it copies the log into the database.
- **Between samples** only the database is restored, without a write-ahead log. So a sample does not show the copy of a full log into the database, which happens once in many invocations. The snapshots of earlier samples stay, so the first warm-up shows what the first run in a project writes, and the measured samples show the later runs.
- **Names:** identifiers, hashes and random endings become `*`, so files of the same kind add up.
- **Child processes** count too, such as the supervisor of a command and the Git of Xcode. Programs that macOS protects, such as `sandbox-exec`, drop the library. So the writes of a sandboxed command are missing.
- **Time:** the trace makes a sample slower. Measure time without it.
- **The database after the last sample** stays in the artifact folder as `database-TURNS.db`, so that its tables can be measured, for example with `dbstat` in `/usr/bin/sqlite3`. It holds synthetic content only.

The library works with every local build of uio, because it needs no change in uio. It does not load into a program with the hardened runtime.

## Controlled filesystem and kernel boundaries

`--filesystem warm|cold-sqlite --filesystem-helper PATH` uses the compiled [cache control helper](../../../tools/fs-control/main.c) before each invocation. Both controls sync the restored database first. Warm requires every database page resident; cold requires zero pages resident after `msync(MS_SYNC | MS_INVALIDATE)`, checked with `mincore` without touching the pages. The helper maps the synced file with `MAP_SHARED`; [Apple documents the invalidation flag](https://developer.apple.com/library/archive/documentation/System/Conceptual/ManPages_iPhoneOS/man2/msync.2.html). Raw rows retain the residency evidence. This controls SQLite data pages only. Executables, configuration, directory metadata and the rest of the OS cache remain warm. A successful hint without verified eviction is rejected.

`--seed-data-root PATH` builds closed seeds on separate fast storage, then restores each measured database onto the selected filesystem. Work-directory and configuration identity remain those of the measured fixture. Seeding, restoration, sync and residency inspection are outside the timed invocation.

### Native macOS controls

Compile the same filesystem helper with the native C compiler. `F_NOCACHE` returned success but left all 64 pages resident in the private control file. The helper therefore uses `msync` invalidation and rejects any remaining resident pages. This verifies SQLite data-page eviction, not an entirely cold machine or device cache.

`sh tools/performance-native.sh` measures uio on delayed storage. It needs macFUSE with its kernel extension allowed and the system restarted once afterwards, and mounting needs to run outside any command sandbox. It builds the release binary, the bench, the cache helper and [`tools/delayfs`](../../../tools/delayfs/main.c), mounts a fast (no delay) and a slow copy of the passthrough filesystem under a private temporary directory, and runs each adapter on warm and cold SQLite with `TMPDIR` on the measured mount and seeds on fast native storage. The slow mount delays read and fsync callbacks by `UIO_PERF_READ_US` and `UIO_PERF_FSYNC_US` (5000 by default) and write callbacks by `UIO_PERF_WRITE_US` (0 by default); [the findings](findings.md#native-delayed-filesystem) explain why writes stay undelayed. `UIO_PERF_BATCHES`, `UIO_PERF_WARMUPS`, `UIO_PERF_SAMPLES` and `UIO_PERF_TURNS` select the number of batches, warmups, samples and turns. `platform.txt` in the artifact directory records the delays, mounts and OS build, and the mounts are removed on exit.

Use the kernel extension backend. macFUSE's FSKit backend mounts but reports `fsync` and `F_FULLFSYNC` complete without calling the filesystem, so it cannot delay durable writes.
