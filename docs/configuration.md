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
- **Precedence:** CLI flags, then project `.agents/uio.toml`, then user `config.toml`, then built-in defaults. uio never loads `.env`.

The first message walks upward to the project boundary for `.agents/uio.toml` and pins it; later turns reread that path, and new `checks.*` / `hooks.*` in the folder are picked up after trust confirmation. Model and effort defaults apply to new conversations; existing conversations keep their stored model unless overridden by a flag.

Settings files stay compatible across uio versions: renamed keys still load with a warning naming the new key, and unknown keys from newer versions are ignored with a warning. Known keys with invalid values are refused before any provider or tool work.

## Commands the model is told about

The first message of a conversation lists installed commands from uio's built-in hint list (`bash`, core commands such as `cat`, `grep`, `patch`, `sed`, `awk`, built-in `uio` and `apply_patch`, plus optional helpers like `rg`, `fd`, `jq`) so the model knows what is available. Add project-specific tools with `tools.executable_hints`:

```toml
# .agents/uio.toml
[tools]
executable_hints = ["git", "gh"]
```

Project lists replace the user list ([settings reference](reference/settings.md#additional-setting-leaves)), apply to new conversations, and appear in `uio doctor` (which warns when a core or configured hint is missing).

[User documentation](README.md) | [Implementation](technical/requests-and-replay.md)
