# Input and output

Quote a prompt as one argument, or put its words after `--`. A one-word prompt that matches a command word needs `--`, such as `uio -- status`. Put subcommand names before options; `uio -c X diff` exits 2.

```sh
uio "explain this failure"
uio -- explain this failure
uio --file failure.txt --file notes.txt "compare these notes"
cat failure.txt | uio "explain this output"
uio --dry-run "preview without sending"
uio "write release notes" --output notes.md
```

A prompt without text and without input prints the attached conversation, like `uio status`. Empty piped input or `--json-stream` with no prompt exits 2 without creating a conversation. `--dry-run` previews the conversation, model, instruction files, attachments, sandbox, checks, hooks, limits and trust state without reading pipes, contacting a provider or creating a database.

## File references and line ranges

```sh
uio -f main.go:42 "Why does this fail?"
uio -f internal/store/files.go:120-180 "Explain this query"
uio --references 'Compare @main.go:10-30 with @other.go.'
uio --references 'Review @{docs/first steps.md}:4-19'
```

Line numbers start at 1 and include both ends. With `-f`, an existing filename wins over a range; write `-f '{main.go}:42'` to force a line range or `-f '{main.go:42}'` for a literal colon.

By default, `@path` tokens expand only with `--references` (including text from `--edit`), so a literal `@` stays plain text. Set `uio settings set input.references true` to expand `@path` on every prompt automatically (and pass `--set input.references=false` to turn it off, which [sticks](configuration.md#how-long-a-flag-counts) on the first prompt of a conversation). Escape a literal `@` with `@@`, and wrap paths with spaces, colons or trailing punctuation in `{...}`. Relative paths resolve from your invoking shell's directory. Inline references must stay inside the project; use `-f` for files outside it. uio never expands globs, shell variables or URLs, and never follows references inside attachments or instructions.

Files and piped stdin are separate attachments (at most 32 per prompt). `--file` refuses FIFOs and devices; stdin from a terminal or `/dev/null` is ignored. Text attachments and piped text share a 1 MiB limit; when piped stdin exceeds the remaining budget, uio keeps its start and end around a marker such as `[3.9 MiB omitted]` and notes the omitted size on stderr. Waiting on an open stdin pipe prints a note naming `--no-stdin` after one second.

## Write the prompt in an editor

```sh
uio --edit
uio --edit "fix the failing test"
git diff | uio --edit --name parser
uio --edit-file PATH
```

`--edit` (`-e`) opens `VISUAL`, `EDITOR`, or the first of `nano`, `pico`, `vim` and `vi` on a temporary `.md` file, then sends its trimmed text. Pass a wait flag for graphical editors (such as `code --wait`). An empty file exits 2, a failed editor exits 1, and Ctrl+C exits 130. If sending fails after the editor closes (for example exit 3 on a busy conversation), uio saves the file in its data folder and prints the `uio --edit-file PATH` command to resend it. `--edit` requires a terminal and is refused in agent runs (exit 5).

## Images

```sh
uio --file screenshot.png "the header overlaps the menu here"
pngpaste - | uio "what does this error dialog mean?"
```

uio detects PNG, JPEG, GIF and WebP by file bytes, including from piped input (such as `pngpaste -`). Attaching a new image requires `image_input = "supported"`, otherwise uio exits 2 and prints the `uio settings set` command. Switching an existing conversation that already holds images or PDFs to a model that does not read them starts a new projection epoch in which earlier files are replaced by short text notes (and tells you once on stderr); switching back to a capable model sends the original stored files again. Images may be up to 20 MiB and 8000 pixels per side (animated images are refused). Phones and cameras can store a second picture after the first one in a JPEG. uio then sends the first picture and tells you on stderr. Before storing and sending, uio turns EXIF-rotated photos upright and shrinks large images to the model's `image_resize` limit (at most 5 MiB after shrinking; [details](reference/bash-tool.md#images)). Models that read images can also inspect files printed by Bash ([tools and subagents](tools-and-subagents.md#images)).

## PDFs

```sh
uio --file invoice.pdf "what is the total amount?"
curl -s https://example.com/paper.pdf | uio "summarise section 3"
```

uio detects PDFs by `%PDF-`. The model record must set `pdf_input = "supported"`, otherwise uio exits 2 and suggests `pdftotext FILE - | uio "..."`. Each PDF may have at most 100 pages and 20 MiB, with at most 40 MiB of PDFs across one conversation's active context (run `uio compact` when full). Encrypted PDFs are refused, and so are PDFs with other bytes than white space and NUL bytes after their end. On OpenRouter, uio always requests the native PDF engine. Models that read PDFs can also open files printed by Bash ([tools and subagents](tools-and-subagents.md#images)).

## Presentation

Model commentary goes to stdout on a terminal and to stderr when stdout is redirected.

When stdout is redirected, stdout receives only the final answer once the run succeeds; progress and diagnostics go to stderr. A cancelled run or a run whose [checks](tools-and-subagents.md#check-commands-after-the-model-finishes) still failed (exit 7) leaves stdout empty and keeps the answer in history and JSON. On a terminal, Markdown answers stream and render block by block.

- `output.theme` (`terminal`, `light`, `dark` or `plain`): `terminal` (default) uses dim, bold and the 16 base ANSI colours with no background fills. Non-empty `NO_COLOR` disables colour; `plain` keeps literal Markdown.
- `output.verbosity` (`quiet`, `tools` or `verbose`; `-q` or `-v` per prompt): `tools` (default) shows `> command` and `< exit ...` blocks (with heredoc line counts and `apply_patch` file lists); `verbose` adds full commands, call IDs and the first 10 lines of output (add `UIO_TRACE_TRANSPORT=1` for HTTP traces).
- `uio history` pipes through `$PAGER` on a terminal when `--json` is not set.
- While a run works on a terminal, the bottom status line shows the elapsed time of the run and moving dots (`.`, `..`, `...`), below an empty line. While uio compacts the history or a subagent runs a command, it names that work too. It hides in `quiet` mode, redirected output, `--json` and subagent runs.

## Usage and estimated cost

At `tools` verbosity, each run ends with one completion line on stderr:

```text
2m 3s 18:42 chatgpt/astra-6.3/medium ↹3 ↑178k ↓15k ↻3.0M/94.0% ◔32.1%/272k
```

The segments show elapsed time in whole seconds, the local time at which the run ended, the model, completed turns (`↹`), uncached input (`↑`), output including reasoning (`↓`), cache reads and share (`↻`) and context fill (`◔` against the active window). Non-UTF-8 locales replace icons with ASCII words; `-v` prints one labelled row per value, with the full model name and the estimated cost; `-q` prints none. The end time helps you judge whether the provider can still have your [prompt cached](conversations.md#prompt-cache).

The model reads `PROVIDER/MODEL/EFFORT`. The effort is left out when the provider chooses it. OpenAI and Anthropic models have a short form: `chatgpt/gpt-6.3-astra` shows as `chatgpt/astra-6.3`, and `anthropic/claude-opus-5-6` as `anthropic/opus-5.6`. Settings and `--model` need the full name. `uio status` shows the estimated cost of the whole conversation.

```sh
uio usage
uio usage --by project --since 7d
uio usage cache
```

`uio usage` totals all stored requests (including subagents, failed requests and orphaned records from purged conversations until `uio cleanup` removes them; see [free space now](data-and-recovery.md#free-space-now)). `--by` groups by `day`, `week`, `month`, `model` or `project`; `--since` takes an age (`12h`, `7d`, `2w`, `3m`) or date (`2026-11-01`). `uio usage cache` breaks down prompt cache misses ([prompt cache](conversations.md#prompt-cache)). Unknown counters are `null` in JSON rather than zero ([usage object](reference/json.md#usage-object)).

## Script examples

```sh
# 1. Loop over lines without uio consuming the loop's stdin
while IFS= read -r file; do
  uio --new --no-stdin --tools=off -q "Summarise $file"
done < files.txt

# 2. Extract structured fields from --json with jq
uio --new --tools=off --json "hello" | jq -r '{status, response}'

# 3. Run inside a CI or build job with explicit limits and trust
uio --new --trust --no-stdin --max-steps 5 --timeout 120 --json \
  "Check why the build failed" > report.json

# 4. Write the final answer atomically on exit 0 with --output
uio --new --tools=off --output release-notes.md "Draft release notes"
```

Use `--wait` or `--wait=SECONDS` when another invocation may hold the same conversation lease, and `--json-stream` to follow progress line by line:

```sh
uio --json-stream "Fix the parser" | jq --unbuffered -c 'select(.type == "command.started") | {command_id, label}'
```

Stream events carry command IDs, redacted program labels and outcomes, never full command text or tool output. Provisional `text.delta` lines are replaced by `turn.finished`; a stream without a final `run.finished` or `error` line is incomplete ([JSON reference](reference/json.md#json-stream), [exit codes](reference/commands.md#exit-codes)).

## Answers a script can parse

```sh
uio --new --schema triage.json "triage this log" < build.log | jq -r .severity
uio --new --schema '{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}' \
  "does this migration drop a column?" < migration.sql | jq -e .ok
```

`--schema FILE` (or an inline JSON object starting with `{`) requires the final answer to match the JSON Schema and prints only that compact JSON value on stdout. Commentary goes to stderr.

- The root must be an object. Every object must set `"additionalProperties": false` and list all properties in `required` (use `["string", "null"]` for optional fields).
- Allowed keywords: `type`, `properties`, `required`, `additionalProperties`, `items`, `enum`, `const`, `anyOf`, root `$defs` with local `$ref`, `description` and annotations (`$schema`, `$id`, `title`, `$comment`). No duplicate keys or self-references; schema size limit is 1 MiB.
- uio validates the answer itself, strips a single outer Markdown fence if present, and asks the model once to correct a mismatch. A second mismatch exits 7 (`schema.mismatch`) with empty stdout.
- Models with `structured_output = "native"` use the provider's native schema field unless preserving a warm prompt cache is much cheaper; set `structured_output = "prompt"` to always place the schema in the message ([custom endpoints](custom-endpoints.md#match-the-deployment)).

[User documentation](README.md) | [Implementation](technical/terminal-output.md)
