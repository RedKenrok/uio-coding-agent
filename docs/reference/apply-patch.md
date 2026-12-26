# apply_patch

`apply_patch` edits files with a patch. It is built into the uio binary, so it works on every system that runs uio, without installing anything. You can always run it as `uio apply_patch`. The model only gets it when [`tools.apply_patch`](#give-it-to-the-model) is `true`: every command of a run with Bash then finds it on `PATH` as `apply_patch` and `applypatch`. A model that then calls `apply_patch` as a tool instead of through Bash gets the same command ([Bash tool](bash-tool.md)). People, primary agents and subagents may all run it. It opens no database and reads no settings.

```text
apply_patch [--check] [--allow-outside] [PATCH]
uio apply_patch [--check] [--allow-outside] [PATCH]
```

The patch is the single argument, or stdin when there is none. `--check` reports what the patch would do and writes nothing. `--help` prints the formats; it explains the format in `UIO_EDIT_FORMAT` first. Paths in the patch are relative to the working directory of the process, or absolute. Every path must stay inside the project: the nearest folder above the working directory that holds `.git`, or the working directory itself when there is none. A path through a symlinked folder counts by where the folder really is, and an update counts by where its symlink points. Without this rule, a run with `sandbox.enabled = false`, or a person at a shell, could edit another project with `../` by mistake. `--allow-outside` lifts the rule. A path outside the project ends with exit code 2 and writes nothing.

## Formats

The first line that is not blank selects the format. Every format is accepted, whatever the model.

Models often wrap or decorate a patch. These forms are read as the patch inside them:

- A Markdown code fence around the whole patch, a heredoc wrapper (`<<'EOF'` ... `EOF`), or both.
- A byte order mark, Windows line endings, and blank lines before or after the patch.
- A patch sent as one line with literal `\n` escapes instead of line breaks.
- An apply_patch patch that starts at `*** Update File:`, `*** Add File:` or `*** Delete File:` without the `*** Begin Patch` line.
- Paths in quotes or backticks, and in search_replace a path written as a Markdown heading or in bold, such as `### src/a.py` or `**src/a.py**:`.
- Empty lines between hunks or before `*** End Patch`. Context lines only place a hunk, so an empty line at the start or end of a hunk is dropped. An empty line inside a hunk still counts as an unchanged empty line.
- A unified diff hunk header such as `@@ -3,4 +3,4 @@` in the apply_patch format. It names no line, so it counts as a bare `@@`.

**apply_patch**, the Codex patch format:

```text
*** Begin Patch
*** Update File: lib/calc.sh
@@ multiply() {
-	echo $(( $1 + $2 ))
+	echo $(( $1 * $2 ))
*** Add File: docs/usage.md
+first line
*** Delete File: old.txt
*** End Patch
```

- `*** Add File: PATH` is followed by the new file's lines, each starting with `+`. `*** Delete File: PATH` takes no lines. `*** Update File: PATH` is followed by hunks, and an optional `*** Move to: NEW` line directly after it renames the file.
- A hunk starts with `@@`, which may name a line to search after, such as a function signature. The named line is found by the first of these that matches after the previous hunk: a line equal to the name (ignoring indentation), a line that starts with it, or a line that contains it, so `@@ handleUpdate` finds `func handleUpdate() error {`. Unified diff line numbers after the name, as in `@@ handleUpdate -10,6 +10,6`, are ignored when the name with them is not found. Several `@@` lines in a row narrow the search step by step. The first hunk may leave out the `@@` line.
- Hunk lines start with a space (unchanged), `-` (removed) or `+` (added). An empty line counts as an unchanged empty line. `*** End of File` after a hunk places it at the end of the file.
- As in Codex, spaces around the markers, an `*** Environment ID:` line and a heredoc wrapper inside the patch (`<<'EOF'` ... `EOF`) are accepted. A patch without `*** End Patch` is refused, because it may have been cut off.

**search_replace**, Aider's SEARCH/REPLACE blocks:

```text
src/calc.py
<<<<<<< SEARCH
    return a + b
=======
    return a * b
>>>>>>> REPLACE
```

- The line before `<<<<<<< SEARCH` names the file. Code fences around a block are ignored. Markers may have 5 to 9 characters.
- An empty SEARCH part creates the file, and fails when the file exists. Several blocks for one file apply one after another.
- The SEARCH part may be part of one line instead of whole lines, as with Claude Code's `Edit` tool. Whole lines are tried first.
- A block may contain more than one `=======` line, for example a reStructuredText underline. Each such line is tried as the separator, from the last to the first, and the first reading whose SEARCH part fits the file applies. The longest SEARCH part that fits explains the most of the file, so an underline in the file stays an underline. When no reading fits, the patch is malformed.

**Unified diff**, as `git diff` prints it. Hunk header numbers are ignored, because hunks are placed by their content and models often miscount them. `/dev/null` sides add or delete a file, and `\ No newline at end of file` after an added line removes the final newline. Codes in quoted names, such as `"b/na\303\257ve.txt"`, are decoded.

- The headers of git after a `diff --git` line also work without text changes: a rename, an empty new or deleted file, and a new file that is a program (mode `100755`).
- A diff is refused as a whole when it holds a change that a text patch cannot make: a binary file, other permissions, a copy, or a new symbolic link or submodule. The message names the line, so you can leave that part out.

## Placing a change

The old lines of a hunk are its unchanged and removed lines; for a block, its SEARCH part.

- **Order.** Hunks of one file are placed in file order, each after the previous one. A hunk with an `@@` line takes the first match after that line. When nothing matches after it, the hunk may start at that line itself, because models often repeat the named line as the first old line. A hunk without old lines is added at the end of the file. A search_replace block is searched in the whole file instead.
- **Tolerance.** Exact lines are tried first, then lines without trailing whitespace, then lines with Unicode quotes, dashes and spaces mapped to ASCII, then one uniform indentation change: the same whitespace added to or removed from every non-blank line. The new lines then get the same change. The last step ignores how many blank lines separate two old lines, also none, with the comparison of the Unicode step: the file keeps its own blank lines there, and an added line stays on its side of them. A removed blank line must still match the file's count, and blank lines before the first or after the last non-blank old line are ignored. Every step after the exact one is reported. Unchanged lines keep the file's text, so a tolerant match never rewrites a line the patch does not change. Any other indentation difference fails.
- **Pasted line-number gutters.** When a hunk or SEARCH block does not match directly and every old line begins with consecutive 1-based line numbers (as pasted from `cat -n` or `nl -ba`) that match the file at those exact line numbers, `apply_patch` strips the pasted gutter and prints a note (`stripped pasted line-number gutter`). When the replacement lines also carry a gutter, their gutter is stripped too. Files whose real content begins with numbers still match directly first and are never altered by this rule.
- **One place only.** Old lines that fit at more than one place fail with every line number, unless an `@@` line chose the place.
- **Already applied.** When the old lines are nowhere in the file but the new lines are present exactly once, the hunk is reported as already applied and skipped. So sending a patch again changes nothing twice.

## Writing

- **All or nothing.** Every change is placed in memory first. If one does not fit, no file is written. Each file is written to a temporary file in its directory and renamed into place. When a write fails, the files written before it are restored.
- **Line endings.** Each line keeps its ending, so a CRLF file keeps CRLF, and new lines take the file's first ending. A file keeps or lacks its final newline as before, unless a unified diff marker changes it.
- **Files.** A file keeps its permissions; a new file gets `0644` minus the umask. An update of a symlink edits the file it points to. A move of a symlink is refused, because it would take that file away from the link. Adding a file over any existing path fails. Binary files (a NUL byte in the first 8 KiB) and files over 16 MiB are refused, but a move without hunks also works for a binary file.
- **Capitals in names.** The default disk of a Mac treats `readme.md` and `README.md` as one file. Changes under both names go to that one file, and a move can change only the capitals.
- **Byte order mark.** Some editors start a file with this invisible character. It does not count when a hunk is placed, and the file keeps it.

## Output and exit codes

On success, stdout has one line per file with the changed lines of the new file, and one line for each hunk that needed tolerance or was already applied:

```text
Updated lib/calc.sh: line 2
Added docs/usage.md: 1 line
Deleted old.txt
lib/calc.sh hunk 1: matched ignoring trailing whitespace
```

On failure, stderr names the file and the hunk, says that nothing was written and shows what lets the model fix the patch without reading the file again. The closest lines are paired by their non-blank lines, so a different number of blank lines is named on its own line (`blank lines before "b": 1 in the patch, 2 in the file`) instead of shifting every later pair:

```text
apply_patch: b.txt hunk 1 does not fit.
Closest lines 1-3 (2 of 3 equal):
  patch: betta
  file:  beta
Nothing was written; fix this part and send the whole patch again.
```

| Code | Meaning |
|---|---|
| 0 | The patch applied, or would apply with `--check`. |
| 1 | The patch does not fit the files, a file is missing or already exists, or a write failed. |
| 2 | The patch cannot be read, a path is outside the project, or the invocation is wrong. |

## Edit formats per model

This section applies when `tools.apply_patch` is `true`.

The model record field `edit_format` (`apply_patch` or `search_replace`) decides which format the first message shows the model and `apply_patch --help` explains first. When the record leaves it empty, Claude models get `search_replace`, the written form of the exact replacement Claude is trained on. Every other model gets `apply_patch`, the format OpenAI models are trained on. uio counts a model as Claude when its name contains `claude` or its `tokenizer` is `claude`, so this also works through OpenRouter or a custom provider. A run passes the format to its commands as `UIO_EDIT_FORMAT`. Set the field for any model in the [settings](settings.md#additional-setting-leaves).

The first message names the command in its list of available commands. After the list, one line asks the model to edit files with it and sketches the record's format: the `*** Begin Patch` envelope for `apply_patch`, or a path line with SEARCH and REPLACE parts for `search_replace`. A later message announces a change of format, for example after a switch to a model of another family. In live runs, Claude used the command for multi-line edits only with this line, and both OpenAI and Claude models then made no failed edit ([findings](../technical/performance/findings.md#editing-with-apply_patch-live-runs)).

Commands that run in the same project apply one after another, also when they start in different folders of it. A model may send two `apply_patch` commands for one file in a single step, and uio runs them in parallel. Each command locks the project root from reading its files to writing them, so the second one reads what the first one wrote. The project root is the Git work tree around the working directory, or the working directory itself outside Git.

## Give it to the model

`tools.apply_patch` is `false` by default. The model then does not get the command. The prompt explains `git apply` and `sed` instead, commands do not find `apply_patch` or `applypatch` on uio's part of `PATH`, and a call to a tool with one of these names gets `Unknown tool`. `UIO_EDIT_FORMAT` is `none`. `uio apply_patch` still works. A conversation keeps the system prompt of its first message, so a later change of the setting is announced in the next message. A `--set` value applies to that run only; its subagents read the settings files.

[Reference index](README.md)
