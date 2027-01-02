# Configuration

Inspect settings, their effective values and where they came from, or change them with plain values ([settings reference](reference/settings.md), [settings JSON](reference/settings-json.md)):

```sh
uio settings describe
uio settings
uio settings get output.verbosity
uio settings set output.verbosity quiet
uio settings add sandbox.allowed_domains api.example.com
uio settings remove sandbox.allowed_domains api.example.com
uio settings unset output.verbosity
uio settings set --scope project limits.max_steps 20
uio settings --json
```

- `settings` lists active config files and every everyday setting with its source when non-default (`--all` adds `providers.*` and `models.*`).
- `settings describe` groups settings by area with their purpose; `settings get KEY` prints default, choices/range, unit and an example `uio settings set` command (including for provider or model fields before a record exists).
- Pass multiple `KEY VALUE` pairs in one `uio settings set` to create a provider record in one validated write. Writes preserve comments and formatting and save atomically; unchanged writes keep the file's bytes so project trust stays valid.
- List settings accept comma-separated items (`uio settings set sandbox.allowed_domains 'example.com, example.org'`), repeated keys (`uio settings set checks.commands 'make lint' checks.commands './check.sh unit,race'`), or a TOML array. To change one item at a time without splitting on commas, use `uio settings add [--scope user|project] KEY VALUE` and `uio settings remove [--scope user|project] KEY VALUE`. Command lists (`checks.commands`, `hooks.after_edit`, `hooks.after_run`) refuse commas inside a single item with `set`.

## Locations and precedence

- **User settings:** `$XDG_CONFIG_HOME/uio/config.toml` (normally `~/.config/uio/config.toml`) with sibling `skills/`.
- **Data folder:** `~/Library/Application Support/uio`, or `$UIO_DATA_DIR`. Run `uio doctor` to see active paths.
- **Symlinks:** symlinked config folders, config files and data folders (such as dotfile managers or a data folder on another disk) are accepted when the link, its parent folder and every folder on the resolved path belong to you or root and are not writable by group or others; writes resolve the target once so the link itself survives.
- **Precedence:** the flags of this prompt, then the flags that [started the conversation](#how-long-a-flag-counts), then `UIO_TOOLS` from the environment, then project `.agents/uio.toml`, then user `config.toml`, then built-in defaults. A subagent also never gets more than its root run has. uio never loads `.env`.

The first message walks upward to the project boundary for `.agents/uio.toml` and pins it; later turns reread that path, and new `checks.*` / `hooks.*` in the folder are picked up after trust confirmation. uio reads both settings files again for every prompt, so a change also reaches the conversations that you already have. There are two exceptions. A conversation keeps its model and effort, because a switch loses the [prompt cache](conversations.md#prompt-cache). It also keeps the settings that the flags of its first prompt chose.

Settings files stay compatible across uio versions: renamed keys still load with a warning naming the new key, and unknown keys from newer versions are ignored with a warning. Known keys with invalid values are refused before any provider or tool work.

## How long a flag counts

The first prompt is the moment to set up a conversation. Each flag of a prompt belongs to one of these categories:

| One prompt only | Sticks when it starts the conversation | Sticks until another prompt changes it |
| --- | --- | --- |
| `--file`, `--references`, `--edit`, `--edit-file` | `--tools` | `--model` |
| `--schema` | `--network` | `--effort` |
| `--output`, `--json`, `--json-stream` | `--quiet`, `--verbose` | `--subagent-model` |
| `--wait`, `--no-stdin`, `--dry-run` | `--max-steps`, `--max-tokens`, `--timeout` | `--subagent-effort` |
| `--set retention.*` | `--set` for all other settings | `--set` for the settings of these four flags |

```sh
uio --new --tools=off --max-steps 5 "explain the parser"
uio "and the lexer?"                       # no tools, at most 5 steps
uio --tools "now fix the bug you found"    # tools for this prompt only
uio status                                 # Started with: --max-steps 5 --tools=off
```

- **A flag in the middle column counts once on a later prompt.** The prompt after it has the value of the start again. To change the value for good, start a new conversation.
- **A value from the start wins over the settings files,** also when a file becomes stricter later. From the second prompt on, uio names these values on stderr, except with `--json` or in quiet mode. `uio status` lists them, and `uio settings -c REF` shows which values in the files they hide.
- **Limits count for each prompt.** With `--max-steps 5` at the start, every prompt gets 5 steps. Without a flag or a setting, a prompt has no limit. The value 0 also means no limit, so `--timeout 0` lifts a limit of the settings.
- **The subagent model and effort stick only when a flag chose them.** Otherwise they follow the settings files, and without a setting they follow the main model. `--subagent-model ""` chooses the main model.
- **The first prompt that uio stores is the start,** also when it fails or is cancelled later. `--dry-run` and a prompt that uio refuses set nothing. `uio clear`, `--new` and a new `--name` begin again.
- **A [fork](conversations.md#branch-switch-projects-and-compare-models) inherits** the values from the point of the fork. With `--here` it keeps only the model and effort choices, and its first prompt sets new start values. So a network grant does not move to another project.
- **A subagent has start values of its own,** within the limits of the run that starts or continues it.
- **[`uio retry`](reference/commands.md#retry-details) never sets start values.** Its flags count for that run. `uio compact` uses the start values, such as the timeout.
- **`--set retention.*` never sticks,** because cleanup removes other conversations too. `--set providers.NAME.api_key_command` does not stick either, because the command can hold a secret. uio says so when the first prompt has it.
- **`--trust` has no category.** uio remembers the answer for the folder.

## Commands the model is told about

The system prompt of a conversation lists installed commands from uio's built-in hint list (`bash`, core commands such as `cat`, `grep`, `sed`, `awk`, built-in `uio`, plus optional helpers like `rg`, `fd`, `jq`) so the model knows what is available. Add project-specific tools with `tools.executable_hints`:

```toml
# .agents/uio.toml
[tools]
executable_hints = ["git", "gh"]
```

Project lists replace the user list ([settings reference](reference/settings.md#additional-setting-leaves)), apply to new conversations, and appear in `uio doctor` (which warns when a core or configured hint is missing).

[User documentation](README.md) | [Implementation](technical/requests-and-replay.md)
