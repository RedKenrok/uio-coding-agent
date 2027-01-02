# Bash tool

The model has two tools: `bash` for separate commands, and [`bash_session`](#bash_session) for scripts that share state. With `tools.bash_session = false`, it has only `bash`. A conversation freezes the declaration of its tools with its first message. The frozen declaration includes the command list limit of that run (`tools.max_parallel_commands`, default 8). The neutral declaration is below. Each protocol wraps it in its own tool format.

```json
[{"name":"bash","description":"Run Bash in the pinned working directory. Up to 8 commands run at the same time, each in a fresh process; join dependent steps with && in one command. Separate calls run in order. timeout_seconds overrides the configured default (300 seconds unless changed) per command, including for longer commands; null uses that default. A run deadline, if one is set, still applies. Long output may be minified, and its label then says so; verbatim: true returns every command's output unchanged, for example before matching its text with patch or sed. Results of commands listed as still running arrive automatically later; do not rerun or poll them.","parameters":{"type":"object","properties":{"commands":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":8},"timeout_seconds":{"type":["integer","null"],"minimum":1},"verbatim":{"type":["boolean","null"]}},"required":["commands","timeout_seconds","verbatim"],"additionalProperties":false}},{"name":"bash_session","description":"Run a Bash script in a session that keeps variables, functions and cd for later bash_session calls of this run. The first script starts in the pinned directory. Scripts run one at a time, in order. Use bash for independent commands. timeout_seconds and verbatim work as in bash.","parameters":{"type":"object","properties":{"script":{"type":"string"},"timeout_seconds":{"type":["integer","null"],"minimum":1},"verbatim":{"type":["boolean","null"]}},"required":["script","timeout_seconds","verbatim"],"additionalProperties":false}}]
```

This is tool schema version 3, with or without `bash_session`. A conversation that was frozen with another schema is refused. The error asks you to start a new conversation (`uio clear`).

When `tools.apply_patch` is `true`, commands find [`apply_patch`](apply-patch.md) on `PATH`. This is a patch command built into uio. `UIO_EDIT_FORMAT` names the edit format of the model of the run. The system prompt then names the command and explains the edit format of the model in one line. By default the setting is `false`, and the system prompt explains `git apply` and `sed` instead.

## Arguments

These are the arguments of `bash`. Those of `bash_session` are [below](#bash_session).

| Argument | Meaning |
| --- | --- |
| `commands` | One or more non-empty command strings. |
| `timeout_seconds` | A positive timeout for each command, or null for `tools.timeout_seconds`. A run deadline, if one is set, still applies. |
| `verbatim` | `true` returns the output of every command of the call unchanged. Null or `false` lets uio [minify](#minified-output) output that the model will not edit. |

Each command in `commands` runs as `bash -c` in its own supervised process group. All commands of one call run at the same time. Steps that depend on each other belong in one command, joined with `&&`. Several calls in one model turn run one after another. The next call starts when every command of the previous call has finished.

### Other forms of `commands`

Small models often send `commands` in other forms. Refusing them would cost a step without teaching the model the array. So uio accepts these forms:

- A string that encodes a JSON array of strings, such as `"[\"pwd\",\"ls\"]"`, is read as that array.
- A string that starts with `["` but does not decode is broken JSON. uio refuses it.
- Any other string is one command. So `{"commands":"cd sub && ls"}` runs `cd sub && ls`.

A heredoc can be split over several entries, one line each. uio joins these entries back into one command. For example, `["apply_patch <<'EOF'", "*** Begin Patch", ..., "EOF"]` runs as one `apply_patch` command with the patch as its input. uio joins the entries from the one that opens a heredoc up to the first later entry that closes it. When no later entry closes it, the entries run as sent.

### Calls that run nothing

A call whose arguments do not match the schema runs nothing. The run continues with the next request. These cases are covered:

- a field of the wrong JSON type, such as `commands` sent as a number
- an unknown field
- an empty list
- an empty command
- a command that holds a NUL character (the character with code zero)
- a `timeout_seconds` that is not positive
- a call to a tool other than `bash`, `bash_session` when `tools.bash_session` is `true`, or `apply_patch` when `tools.apply_patch` is `true`

The result has status `not_run`, exit code 0 and a text. The text names the problem and repeats the expected shape. For example: `Invalid bash arguments: commands holds a JSON number, but it must be an array of non-empty strings. Nothing ran. Send a JSON object such as {"commands":["first command","second command"],"timeout_seconds":null,"verbatim":null}.`

Other cases have their own results:

- A call to another tool gets `Unknown tool "NAME". Nothing ran. The tools are bash and bash_session.` When the conversation does not declare `bash_session`, or its setting is off, the text ends with `The only tool is bash.`
- When `tools.apply_patch` is `true`, a call to a tool named `apply_patch` or `applypatch` runs as Bash instead. Models that were trained with such a tool call it even when it is not declared. By default it is refused like any other tool.
  - Arguments with `commands` run as a Bash call.
  - A patch given as a JSON string, or as a string field of an object (such as `{"patch": "..."}` or `{"command": "..."}`), runs as `apply_patch` with the patch on stdin. Next to the patch, the object may only hold `timeout_seconds` and `verbatim`.
  - `timeout_seconds` and `verbatim` may be text, such as `"30"` or `"false"`. The tool is not declared, so a model server does not know their types.
- Arguments that are not valid JSON at all are a malformed provider response. They fail the request.
- A list longer than the `tools.max_parallel_commands` of the run runs nothing. Its result has status `not_run` and the text `Refused: N commands exceed tools.max_parallel_commands (M). Nothing ran; send at most M commands per call.`

Each model request counts as a step. So `limits.max_steps` and the token budget, when they are set, bound how often a model can retry a call that ran nothing.

### Revoked tool access

Tool access can be revoked with `--tools=off` or `tools.enabled = false`. The tools then stay declared. uio answers every call before it checks the arguments. The result has status `not_run` and one of these texts:

- `Tool access is revoked for this turn; the command was not run.`
- `Tool access is revoked for this turn; the commands were not run.` (for a list of several commands)

Nothing starts. The run continues with the next request.

### Failures and stops

A non-zero exit does not stop the other commands. These events stop every running command:

- an interruption
- the run deadline
- the token budget

A command that cannot run at all stops the others and ends the run, as a single command does.

Two events stop only the command that caused them:

- The command reaches its timeout. While a subagent works in the command, uio waits. The command then gets its full timeout again for the work that follows.
- The command prints more than the total output limit.

The result of such a command has the status `timed_out` or `output_limit`. Its exit code is 124, which is what the `timeout` command reports for a command that it stopped. The result holds the output that the command printed until then. The run continues. The label says what happened, such as `(stopped at its timeout after 300.0s, output so far; if it needs longer, run it again with a higher timeout_seconds)`. The advice is only in the text for the model.

When the run reaches its deadline, uio stops every command that still runs. The result of such a command has the status `deadline` and the exit code `null`, because the command has no exit status of its own. The result holds the output that the command printed and the time it ran. The label says `(stopped at the run deadline after 3.0s, output so far)`. The run then ends.

A command that a signal killed has the exit code 128 plus the signal number, as a shell reports it. Its label names the signal, such as `(exit 137, killed by SIGKILL, 0.3s)`.

## Results

The output of each command has a label with three parts:

- its position (only when the call lists several commands)
- the first line of the command, cut to about 60 characters
- its outcome

```text
$ [2/3] go test ./internal/... (exit 1, 4.2s)
<output, at most tools.output_tokens>
$ [1/3] ls -R (exit 0, 0.1s)
<output>
```

Outputs appear in the order in which the commands finished. These labels mark commands without a normal end:

- `(interrupted, outcome unknown)` for a command whose run ended before it finished
- `(not run)` for a command that never started

`tools.output_tokens` bounds the output of each command, not of the call.

### Edits in a list

With `tools.check_order = "wait"`, a command that stands after an edit in the same list starts when that edit has ended, or after 5 seconds. So a test reads the new files:

```json
{"commands": ["sed -i '' 's/dbl/double/g' lib/math.sh", "sh ./test.sh"]}
```

- **What counts as an edit:** `apply_patch`, `git apply`, `patch`, `sed -i`, `perl -i`, `sd` and `tee`, also when `find` or `xargs` starts them, and output that goes to a file with `>` or `>>`. Options that only report, such as `git apply --check`, do not count. Edits by other programs, such as a formatter, are not recognised.
- **What still runs at once:** the commands before the edit, lists without an edit, and the commands of other calls. But a script of [`bash_session`](#bash_session) still waits for the scripts before it, also when one of those waits for an edit.
- **The limit of 5 seconds** is for commands that look like an edit but keep running, such as a server that writes to a log. The command after it may need that server.
- **A failed edit** does not stop the commands after it. Use `&&` for that.
- **Timeout:** the time limit of a command starts when the command starts.
- **Early results:** a command that still waits is listed under `Not started yet, because an edit before them still runs; their results arrive automatically before a later request. Do not run them again:`.

The setting is a trial. By default, all commands of a list start at once.

### When a call returns

The last call of a turn waits up to 5 seconds for all of its commands to finish before returning early; earlier calls wait for every command to finish. When a command is still running after the 5-second grace window, the early result lists the other commands under `Still running; their results arrive automatically before a later request. Do not run them again or poll for them:`. Before each later request, uio sends the outputs that finished since then as one note. The note starts with `Results of commands that were still running when call <provider call ID> returned:`. Their labelled outputs follow.

The note is placed in one of two ways:

- When the note goes out in the same request as the tool results it follows, it ends the last of those tool results, after a blank line.
- Otherwise, uio adds a `bash` call of its own to the conversation, with an empty command list and the ID `uio_late_` followed by 12 hexadecimal characters. The note is the result of that call. An example is a model that answered while commands still ran.

So command output always reaches the model as a tool result, never as the user's own words. On Chat Completions, a note with images or PDFs also becomes such a call, because a tool message holds text only. Its files follow in a user message that names the call. When the model answers while commands still run, uio waits for them. It appends their results and asks the model again. So a run never ends with results that the model has not seen.

### Result wire format and stored fields

The model receives each tool result as plain text: the labelled command output itself, without wrapping it in JSON. This avoids double-escaping newlines, tabs and quotes, and makes exact lines easy to copy into `apply_patch`. The structured fields (`status`, `exit_code`, `bytes` and `duration_ms`) remain stored in the `tool_result` event and visible in `uio history --events --json`.

| Field | Value |
| --- | --- |
| `status` | `unknown` when the outcome of a delivered command is unknown. `not_run` when no delivered command ran. `completed` otherwise. |
| `exit_code` | The first non-zero exit among the delivered commands. |
| `bytes` | The sum of the output sizes of the delivered commands. |
| `duration_ms` | The longest duration among the delivered commands. |

### Images

Output that contains a NUL byte is binary. uio never cleans binary output into text. It looks for whole PNG, JPEG, GIF and WebP images and for PDFs in the output. It also looks for PDFs in output that contains `%PDF-`, because a PDF can be written without NUL bytes. uio keeps a whole copy of the output for this search. It drops the copy after 256 KiB of text without a NUL byte or `%PDF-`, so a long text output keeps only its start and end in memory.

Each image format states where an image ends. A PDF ends with its last `%%EOF` before the next PDF. So text before, between and after the files keeps its place. Each file becomes one line of text.

| Output | Model reads that kind of file | Text in the result |
| --- | --- | --- |
| Whole images of at most 20 MiB and 8000 pixels per side, with or without text around them | yes | `[image: PNG 800x600, 120 KiB, shown after the text of this result]` in place of each image (`[image 1: ...]`, `[image 2: ...]` when there are several), and the images. A shrunk image adds its original size: `[image: JPEG 2576x1449, 91 KiB, shrunk from 5120x2880, shown after the text of this result]` |
| An image that is too large | yes | `[image: PNG 9000x600, 6 MiB, not shown: REASON]`, with a `magick` command that shrinks it |
| Whole PDFs of at most 100 pages and 20 MiB | yes | `[pdf: 12 pages, 1.4 MiB, shown after the text of this result]`, and the documents. They are named `output-1.pdf`, `output-2.pdf` and so on, by their place in the output |
| A PDF that is too large or encrypted | yes | `[pdf: 140 pages, 9.1 MiB, not shown: REASON]`, with a `pdftotext` or `qpdf` command |
| Whole images | no | `[image: PNG 800x600, 120 KiB, not shown: this model does not read images]` |
| Whole PDFs | no | `[pdf: 3 pages, 212 KiB, not shown: this model does not read PDFs; print the text with: pdftotext FILE -]` |
| Files together with other binary data, such as a cut or animated image | either | `[binary output, SIZE, not shown: it holds whole files and other binary data. ...]` |
| Files after more than 256 KiB of text | yes | `[binary output, SIZE, not shown: images and PDFs reach you only when at most 256 KiB of text comes before them. ...]` |
| Binary output of more than 20 MiB | yes | `[binary output, SIZE, not shown: images and PDFs reach you only in output of at most 20 MiB. ...]` |
| Other binary data | yes | `[binary output, SIZE, not shown: only whole PNG, JPEG, GIF and WebP still images reach you as images; convert others with: magick 'FILE[0]' png:-]`, with "and PDFs" for a model that reads both, or `only whole PDFs reach you as files` for a model that reads only PDFs |
| Other binary data | no | `[binary output, SIZE, not shown]` |

#### Which models read files

- A model reads images when its record sets `image_input = "supported"` ([settings](settings.md#additional-setting-leaves)).
- A model reads PDFs when its record sets `pdf_input = "supported"`.

uio recognises an image by its bytes, so any command that prints one works. Examples are `cat shot.png`, `cat before.png after.png`, `for f in *.png; do echo "$f"; cat "$f"; done`, `curl -s https://example.com/chart.png` and `magick diagram.svg png:-`.

The system prompt gives the model one of three hints, by what the model reads: "Call cat on images to see them.", "Call cat on PDFs to see them." or "Call cat on images and PDFs to see them." The notes in the table name the formats when a model prints another one.

#### Where files appear in the request

The files of a call follow its text, in the order of their commands. Their place depends on the protocol:

- **Responses:** inside the `function_call_output`, as `input_image` and `input_file` parts.
- **Anthropic Messages:** inside the `tool_result`, as `image` and `document` blocks.
- **Chat Completions:** Tool messages carry text only. So the files go in a user message after the last tool message of the turn, as `image_url` and `file` parts. This message starts with `Files printed by the commands of call ID:`.

The files of a late result follow its note in the same user message. The OpenAI shapes ask for `detail: "high"`, which bounds an image to 2,500 patches.

#### Shrinking images

uio shrinks each image to the size that the `image_resize` rule of the model allows. This happens before uio stores and sends the image ([settings](settings.md#additional-setting-leaves)). The shrunk image must then fit 5 MiB. The result is the smallest of three candidates:

- PNG
- JPEG at quality 90 (only for an image without transparent pixels)
- the original

A JPEG with an EXIF orientation tag, such as a portrait photo from a phone, is first turned upright. Its size is then that of the upright photo. It is always written anew as PNG or JPEG, never kept as the original, because the new file has no tag that tells a viewer to turn it.

### Minified output

`tools.minify_output` defaults to `auto`. When it is `auto` or `lossless` and `verbatim` is not `true`, uio rewrites the output of a command for the model if the output is at least 1 KiB. In `auto` mode it works in two stages (lossless transforms, then lossy shortening when the excerpt still exceeds `tools.output_tokens`). In `lossless` mode it runs only the first stage and leaves the rest to the token cut. In `off` mode it skips both stages. The label then names the transforms that changed the output, in order. It also gives the size before and after. The sizes are measured before the cut to `tools.output_tokens`.

```text
curl -s api/items (exit 0, 0.3s, minified: json, strings, urls; 223 KiB to 53 KiB; verbatim: true for the exact output)
```

When a transform that loses information ran, the label names a file with the [whole output](#whole-output) instead of the advice about `verbatim`.

#### Transforms that keep all information

These transforms apply to every eligible output:

| Transform | Version | Applies to | Effect |
| --- | --- | --- | --- |
| `json` | 2 | Output that is one JSON object or array, or JSON lines | uio removes insignificant whitespace. Keys, their order, numbers and strings stay byte for byte. An array longer than 1 KiB puts each element on its own line, unindented, and each element stays on one line. An array inside an object is laid out the same way. An array inside such an element is not. JSON lines keep one value per line. |
| `markup` | 1 | Output that is one whole XML or HTML document, from its first start tag to the end tag that closes it | In XML, uio removes whitespace that is the whole text between two tags and holds a line break. In HTML (a document whose root element is `html`), this whitespace becomes one line break instead, because a browser shows a line break between inline elements as a space. Text, attributes, comments, CDATA, the content of `pre`, `textarea`, `script` and `style`, and elements with `xml:space="preserve"` stay byte for byte. In HTML, an end tag without a matching start tag is ignored, as browsers do. In XML, such an end tag leaves the output unchanged. Any text before the first tag or after the root element also leaves the output unchanged. |
| `whitespace` | 1 | Other output | uio removes trailing spaces and tabs. It turns each run of blank lines into one. |

#### Transforms that lose information

These transforms apply in order. They apply only while the output still costs more tokens than `tools.output_tokens`.

| Transform | Version | Applies to | Effect |
| --- | --- | --- | --- |
| `strings` | 3 | JSON | A string value (not a key) that is more than 32 bytes longer than 1024 keeps its first 1024 bytes. uio cuts between whole characters and escapes. The value ends with `... [SIZE omitted]` inside the quotes, such as `... [3.0 KiB omitted]`. While the output is still too long, uio repeats this with 256 bytes and then with 64 bytes. The JSON stays valid. In `go test -json` lines, uio first shortens only the lines of tests that did not fail. It shortens the lines of a failed test only when that is not enough. |
| `urls` | 2 | JSON | This step changes object members whose value is a string that starts with `http://` or `https://`. uio leaves out such a member when its key is `url` or ends in `_url`, as GitHub links do. Any other such member, such as `endpoint` or `redirect_uri`, keeps its key, and its value becomes `"[URL omitted]"`. Array elements stay. |
| `repeats` | 1 | Other output | Three or more identical lines become the first line and `[repeated N more times]`. Six or more lines that differ only in numbers keep their first two and last two lines around `[N similar lines]`. uio never folds a line that contains `error`, `fail`, `panic`, `warning` or `fatal` into a family. |

#### Output that stays unchanged

Output stays unchanged, whatever its content, in three cases:

- The last stage of any pipeline in the command prints files or differences. These are `cat`, `tac`, `head`, `tail`, `sed`, `awk`, `nl`, `less`, `more`, `bat`, `cut`, `grep`, `rg`, `diff`, `cmp`, `od`, `xxd`, `hexdump`, and `git diff`, `show`, `blame`, `grep`, `log -p` and `stash show`. So ending a pipeline with `| cat` also keeps the output unchanged.
- The last stage hands its words to another program (`sh -c`, `xargs`, `env`, `time`, `sudo`, `eval` and similar).
- The command uses syntax that uio does not follow: unbalanced quotes, command substitution, subshells, groups, functions, loops, conditionals and here-documents.

#### Steps for every output

A line that redraws itself with carriage returns keeps only its final frame, as a terminal shows it. This holds for every output.

Output that still costs more than `tools.output_tokens` keeps a quarter of the token budget from its start. It keeps the rest from its end. The text `[SIZE omitted, about T tokens]` sits between the two parts, with a size such as `12 KiB`. The size includes what uio did not keep in memory of an output of more than 256 KiB. Each cut moves to a line boundary when one lies within half of its part. So the excerpt keeps whole lines, and with the `json` layout it keeps whole records.

### Whole output

When the model does not see all of a text output, uio keeps the whole output in a file until the run ends. The result names the file once. In a cut excerpt, the marker names it:

```text
[212 KiB omitted, about 60000 tokens; whole output until this run ends: $UIO_OUTPUT/3.txt]
```

Otherwise, the label names it, for example when shortened strings made the output fit:

```text
curl -s api/items (exit 0, 0.3s, minified: json, strings; 223 KiB to 21 KiB; whole output until this run ends: $UIO_OUTPUT/4.txt)
```

The label also names the file when `tools.output_tokens` is below 256, because the marker then has no room for it.

- **Reading a file.** Every command of the run gets the folder as `UIO_OUTPUT`. The path has no space. The model can use `rg`, `sed -n` or `jq` on a file. Commands in the [sandbox](../permissions.md#shell-sandbox) can read the files but not change them.
- **Content.** A file holds the bytes as the command printed them, with secrets, escape sequences and redrawn lines. When a command prints a secret from a file, uio removes it from that output as from any other output.
- **Stopped commands.** The file of a command that uio stopped holds the output until the stop.
- **Checks and hooks.** The output of a failed check or `after_edit` hook has the same marker. The output of an `after_run` hook gets no file, because no model reads it.
- **Limits.** One run keeps at most 256 MiB of files. This limit is fixed.
- **No file.** uio keeps no file for output that the model sees in full, for output that only lossless transforms changed, and for binary output. When uio cannot write a file, or the limit is reached, the result keeps its text without the name of a file.
- **Lifetime.** uio removes the files at the end of the run. A subagent is a run of its own, with its own folder. `uio cleanup` removes the files of a run that crashed.

#### Token counting

uio counts tokens with the `tokenizer` of the model record:

- `o200k` (OpenAI models) is exact.
- `claude` (Anthropic models) and `generic` (every other model) are estimates from character classes. On the measured corpus, they are within about a fifth of the count of Claude.
- `generic` uses the Claude weights. These give the highest estimate of the measured tokenizers. So a model with an unknown tokenizer usually sees a little less than the limit, not more.

The same limit therefore shows an OpenAI model more bytes than a Claude model. On build and test logs, 8192 tokens are about 26 to 28 KiB for `o200k` and about 15 to 17 KiB for `claude`.

## bash_session

Every command of `bash` starts in a fresh shell. The tool `bash_session` runs a Bash script that keeps its variables, functions and working directory for later scripts of the same run. The first script starts in the pinned directory. `tools.bash_session = false` turns the tool off.

```json
{"script":"files=$(rg -l 'retryPolicy' internal)\nwc -l <<<\"$files\"","timeout_seconds":null,"verbatim":null}
```

| Argument | Meaning |
| --- | --- |
| `script` | The text of one Bash script. |
| `timeout_seconds`, `verbatim` | The same as for `bash`. The time that a script waits for an earlier one does not count. |

The exit code is that of the script. Results, labels and the history show the script as the model wrote it.

- **Order.** The scripts of a run run one after another, in the order of the calls. A script also waits for one of an earlier call that still runs, and it runs after one that failed or reached its timeout. Commands of `bash` do not wait for scripts.
- **Other forms.** uio also accepts the script as a JSON string, as the one string field of an object under another name, or as a `commands` list, which becomes one script per entry. `timeout_seconds` and `verbatim` may be missing, or sent as text. An empty script, or one with a NUL character, runs nothing.
- **Options.** A script can start with an option of [the command](#the-command), with or without the name of the command, such as `--reset` or `bash_session --list`. What follows the option runs in the session as usual.
- **A changed setting.** The declaration of a conversation stays as it is. When the tool is turned off later, a call gets `bash_session is turned off. Nothing ran.` with status `not_run`. When it is turned on later, start a new conversation with `uio clear`, so the model learns about the tool.

### The command

Commands of `bash` can call `bash_session` as a program too. It uses the same session and waits for its turn in the same way. uio does not tell the model about it. It catches a model that calls the tool through Bash.

| Call | Effect |
| --- | --- |
| `bash_session <<'EOF'` | Runs the script from standard input. |
| `bash_session -c 'SCRIPT'` | Runs a short script, which can read standard input. |
| `bash_session --list` | Prints the directory, the names and sizes of the variables and the names of the functions, without values. |
| `bash_session --reset` | Starts again with an empty state, and prints `bash_session: the state is now empty`. |

A call of the command that runs no script has exit code 2 and says why.

### What a session keeps

- **Kept:** variables and arrays with their attributes, functions, and the working directory.
- **Not kept:** shell options such as `set -e` and `extglob`, traps, aliases, open files and background jobs. A variable of the environment that a script unsets is back in the next script.
- **One at a time.** A script that starts another one, for example in the background, cannot share the session with it. The second one is refused and runs nothing.
- **Lifetime.** The state goes when the run ends. The first script of a run prints `bash_session: started with an empty state`.
- **Compaction.** A [compaction](../compaction.md) during the run keeps the state. The new start of the history names the directory, the variables and the functions, without values.
- **Not saved.** The state stays as it was before the script when a signal or a timeout stops the script, when the script sets its own `EXIT` trap or uses `exec`, and when the state is over 1 MiB. `bash_session` says so, after a timeout at the next call.
- **Not readable.** When Bash cannot read the saved state to its end, the script does not run and the state stays. `bash_session --reset` starts again.
- **Errors.** A script that fails or calls `exit` saves its state. Bash reads a script step by step, so a script with a syntax error keeps what ran before that line.
- **Who has it.** Checks, hooks and subagents cannot use the session of the model. A subagent has one of its own.

## History events

`uio history --events --json` shows the start of each command and the deliveries.

- `tool_started` (one per command) has these fields:
  - `boot_id`, `pid` and `start`: the process identity of the supervisor, in the same shape as `owner` in `doctor --json`
  - `pgid`: the process group
  - `command_index`: the position of the command, counted from 0
- `tool_result` (one per call) has these fields:
  - `call_id`, `provider_id`, `result` and `commands`
  - `result.model_output` holds the labelled output as the model read it. uio does not store what it cut or rewrote for the model, and `result.bytes` is the size of all output. A file with the whole output that the text names is gone after the run. Events that an older uio stored also have `result.output`, with up to 256 KiB of the output of each command.
  - `commands` lists each delivered command in finish order as `{"index","label","status","exit_code","bytes","duration_ms"}`. Extra fields appear in some cases:
    - `"signal"` (such as `"SIGKILL"`) when a signal killed the command
    - a `status` of `timed_out` or `output_limit` when uio stopped the command, or `deadline` with an `exit_code` of `null` when the run reached its deadline
    - `"minified":{"transforms":[{"name","version"}],"bytes","minified_bytes"}` when the excerpt of the command was minified
    - `"saved_output"` (such as `"$UIO_OUTPUT/4.txt"`) when the label names a file with the whole output. The file is gone after the run. A file that the marker names appears only in the text.
  - After the delivered commands, `commands` lists `{"index","label","running":true}` for each command that has not ended, also when it still waits for [an edit](#edits-in-a-list).
- `notice` with `reason` `late_results` (no `call_id`) has these fields:
  - `text`: the note that the model read
  - `calls`: a list of payloads in the `tool_result` form, each with the commands of one call that finished since the delivery of its result

[Reference index](README.md) | [Tools user guide](../tools-and-subagents.md)
