# Keep the whole output of a command readable

Status: feature plan, ready to build. It proposes an interface, not a current command. There are no open decisions.

## Goal

The model sees at most `tools.output_tokens` of each command (8192 by default). The marker says how much is missing, but not where to find it. The model must run the command again to see the rest. That costs time, can give a different result and can repeat a side effect. For text output above 256 KiB, uio does not keep the middle at all.

uio keeps the whole output in a file until the run ends, and the result names that file:

```text
$ go test ./... (exit 1, 41.2s)
<start of the output>
[212 KiB omitted, about 60000 tokens; whole output until this run ends: $UIO_OUTPUT/3.txt]
<end of the output>
```

The model can then use `rg`, `sed -n` or `jq` on the file.

## Decisions

- **Lifetime.** uio removes the files when the run ends. The marker states this, because it stays in the history and a later prompt can read it.
- **Size.** A run keeps at most 256 MiB in files. This is a fixed limit without a setting. One command already stops after 16 MiB.
- **Secrets.** A file holds the bytes as printed. The command that printed them could already read them. Output that the model prints from a file passes the same redaction as any other output. The bytes never enter the store, a log or an error message.
- **Contracts.** The tool declaration, the system prompt and the database schema do not change. Existing conversations continue to work.

## Behaviour

### Which outputs get a file

| Output | File | Where the result names it |
| --- | --- | --- |
| Text that the token limit cuts | yes | the marker |
| Text that fits only after a [transform that loses information](../reference/bash-tool.md#transforms-that-lose-information) | yes | the label |
| Text that both rules apply to | yes | the marker only |
| Text of a command that stopped at its timeout, the output limit or the run deadline, when it is cut | yes, up to the stop | the marker |
| Text that the model sees in full, or that only lossless transforms changed | no | |
| Binary output, images and PDFs | no | |
| Output of a check or an `after_edit` hook, when it is cut | yes | the marker in the failure text |
| Output of an `after_run` hook | no, because no model reads it | |

A label that names a file leaves out `verbatim: true for the exact output`, because reading the file is cheaper than running the command again:

```text
$ curl -s api/items (exit 0, 0.3s, minified: json, strings; 223 KiB to 21 KiB; whole output until this run ends: $UIO_OUTPUT/4.txt)
```

### The folder

- The files are in `<data>/output/<run ID>`. The folder has mode 0700 and the files have mode 0600.
- Commands get the folder as `UIO_OUTPUT`. The default data folder has a space in its path, which breaks a command that leaves out the quotes. So the variable holds a link without a space in `~/Library/Caches/uio/o`, made in the same way as the link for `TMPDIR`. When the link cannot be made, the run saves no files.
- Sandboxed commands can read the folder but not write to it. uio writes outside the sandbox. In a folder that commands can write to, such as `$TMPDIR`, a command could place a link and make uio write somewhere else.
- The folder is not below `sandbox/<hash>`, because it also has to work with the sandbox off. `TMPDIR` is then the user's own temporary folder.
- A subagent is a run of its own, so it gets its own folder and its own `UIO_OUTPUT`. The sandbox keeps it out of its parent's folder. A parent can still pass a file on with `uio --file`.

### Failures

A problem with a file never changes the outcome of a command. When the disk is full, the limit of the run is reached or a file cannot be created, uio removes the partial file and gives the result without a file name, with the current marker and label.

## Steps

Each step passes the checks in `AGENTS.md` before the next one starts. Steps 1 and 2 change nothing that a user or model sees.

### 1. The store for output files

Add `internal/tools/bash/outputfiles.go` with a type `OutputFiles` that belongs to one run and that parallel commands share.

- `NewOutputFiles(folder, reference string, limit int64)` opens the folder as an `os.Root`, so a path can never leave it. `reference` is the text that the model reads, `$UIO_OUTPUT`.
- `Create` returns a writer for the next number, such as `3.txt`. It opens the file with `O_CREATE|O_EXCL`, which refuses an existing file and a link. It tries the next number when the name is taken.
- Each write first reserves its bytes from the limit of the run with an atomic counter. A write that does not fit fails the file.
- `Keep` closes the file and returns its reference. `Discard` closes and removes it, and gives its bytes back to the limit. After an error, `Keep` discards the file and returns an empty reference.
- A nil `*OutputFiles` saves nothing, so tests and callers without a data folder need no special case.

Tests: two goroutines create different files; an existing link is not followed; the limit removes the partial file and frees its bytes; a closed or missing folder gives no reference and no error.

### 2. The folder of a run

- Add `Output` and `OutputLink` to `sandbox.Policy` and `Output` to `sandbox.Options`. Add the resolved folder to `ReadRoots` and to the list that `privateParts` returns as readable, because the data folder is closed after the rules for all roots. `delegate.Limits` takes both lists, which allows `uio --file` on these files.
- Add a function in `internal/usecase`, next to `shellSandbox`, that creates the folder, the link and the `OutputFiles`, and returns the cleanup. `prompt.go` calls it before `shellSandbox` and passes the same `OutputFiles` to each `newTool` call, except the one for `after_run` hooks. It does nothing when tools are off.
- Set `UIO_OUTPUT` in `Tool.environment`. That function replaces an inherited value, so a subagent does not keep the folder of its parent.
- Generalise `shortTemporary` to take the folder of the links, and add the new folder of links to `unusedLinks`.
- Extend `sandbox.Leftovers` with the folders in `<data>/output` that are older than the run timeout. `uio cleanup` then removes what a crashed run left behind, and reports it in `sandbox_folders`.
- Add the limit of the run to `config.Limits` beside `ToolTotal`, and a name for it to `UIO_TEST_LIMITS`.

Tests in `internal/sandbox`: a sandboxed command reads a file in the folder; it cannot create, change, remove or rename anything there, or replace the folder; it cannot read the folder of another run; `TestLeftovers` covers an old and a young folder.

### 3. Save the output

- Give `Capture` an optional `OutputFiles`. When `keepRaw` drops the text it holds because the output passed 256 KiB, it first writes that text to a new file. `Write` then sends every later byte to the file too. Memory use stays as it is today.
- Discard the file when a NUL byte arrives after that point, because the result is then a summary of binary output.
- In `finish`, decide whether the excerpt lost information: the capture dropped bytes, the excerpt does not fit the token limit, or a transform that loses information ran. Then keep the open file, or write `Capture.Raw` to a new one. In every other case, discard an open file.
- `Launch` discards the file on every path that returns an error, such as an interruption.
- `MinifyMode` also reports whether one of the `FitTransforms` ran. Those are the transforms that lose information, so `finish` does not compare names.

Tests: outputs just below and above 256 KiB give files with exactly the printed bytes; `TestFloodCapture` still proves bounded memory; a small complete output creates no file; late binary output leaves no file.

### 4. Name the file in the result

- Give `Truncate` the reference as an argument, and let `omitted` add `; whole output until this run ends: REFERENCE`. `Truncate` already counts the marker, so the excerpt stays within the token limit. When a very small limit has no room for the reference, the marker leaves it out.
- Add `SavedOutput` (`saved_output`, omitted when empty) to `core.Result`. It holds the reference and is set only when the label must name it. `modelCommandOutcome` in `internal/core/commands.go` then uses it in place of the `verbatim` advice.
- The excerpt and the label are stored with the event. A replay sends the same bytes, and the prompt cache stays warm.
- Checks and `after_edit` hooks need no code of their own, because `runOne` passes on the excerpt.

Tests: the marker with and without a reference around the token limit, for each tokenizer family; the label for lossless, lossy and cut output; a result without a file has the same bytes as today.

### 5. End-to-end tests

Add `e2e/whole_output_test.go`, which runs the real binary with a scripted provider:

- A command prints more than 256 KiB with a unique line in the middle. The next command finds that line through `$UIO_OUTPUT`, without quotes and with a data folder that has a space in its path.
- The same works with the sandbox off.
- Several commands of one call, and a command whose result arrives late, each name their own file with their own content.
- A command that reaches its timeout names a file with the output until then.
- With a low limit through `UIO_TEST_LIMITS`, the result has the current marker and the command keeps its exit code.
- A subagent gets another folder and cannot read its parent's.
- A failing check names a file that the model can read in its next step.
- No folder or link remains after a normal end and after an interruption. After a hard kill, `uio cleanup` removes them once they are older than the run timeout.
- A second prompt sends the first result with the same bytes.

### 6. Measure the effect

- Add two tasks to `tools/eval`: a failing test whose cause is in the middle of a long log, and a question about a large JSON output that needs two different parts of it.
- Add a count of commands that run again with the same text after their output was cut. `analyzeHistoryEvents` already reads the calls and results that this needs.
- Run `tools/eval -compare` with at least one large and one small model, several times for each arm. Judge cost per solved task, not tokens alone.
- Measure a command with small output and one with 16 MiB of output with `tools/bench`. Record the results in the [findings](../technical/performance/findings.md).

### 7. Documentation

| Page | Change |
| --- | --- |
| [Bash tool](../reference/bash-tool.md) | the marker, the label, `UIO_OUTPUT`, the limits and the lifetime |
| [JSON output](../reference/json.md) | `saved_output`, and the new kind of folder in `sandbox_folders` |
| [Tools and subagents](../tools-and-subagents.md) | what the model can do with cut output |
| [Permissions](../permissions.md) | the folder that commands can read |
| [Privacy](../privacy.md) | whole output, with secrets as printed, is on disk until the run ends |
| [Project guidance](../project-guidance.md) | the rule about `$TMPDIR` is then useful only for output that a command filters or combines |
| [Storage](../technical/storage.md) | the capture writes to disk above 256 KiB |
| [Tools and supervision](../technical/tools-and-supervision.md) | the folder, its sandbox rules and its cleanup |

Then remove this plan and its line in the [plan index](README.md).

## Acceptance

- All tests of steps 1 to 5 pass, together with the checks in `AGENTS.md`.
- Output that the model sees in full gives the same result as before and creates no file.
- A sandboxed command cannot change the folder, and a link in it never makes uio write somewhere else.
- No file outlives its run, apart from a crash followed by `uio cleanup`.
- The evaluation shows no lower solve rate and no higher cost per solved task. If it does, keep the change out of a release until the cause is known.

## Not part of this plan

- Keeping files for later prompts. Consider it when stored runs show that later prompts look for files that are gone.
- A setting to turn the files off or to change the limit.
- Whole binary output.
- The [Bash session that keeps its state](../feature_request.md#a-bash-session-that-keeps-its-state). It is a separate idea and does not depend on this plan.
