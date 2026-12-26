# Troubleshooting

Start with `uio doctor` (or `uio doctor --json`). It checks shell continuity, project selection, config/data paths, provider credential availability and [executable hints](configuration.md#commands-the-model-is-told-about) without reading secret values, opening the database or running commands ([doctor JSON](reference/doctor-json.md)). Use `uio help exit-codes` and `uio help files` for quick local lookup.

```sh
uio doctor
uio --version --verbose
```

Missing optional commands (`rg`, `fd`, `sd`, `ast-grep`, `jq`, `pgrep`) are informational; missing core commands or user-added hints are warnings; missing `bash` is a failure. To test shell continuity, run `uio doctor --json` twice in the same shell and confirm `routing.key_digest` matches.

## Common problems

| Symptom | Action |
| --- | --- |
| Missing credentials | Check `uio doctor`, export the provider's key variable (uio does not load `.env`), or run `uio login chatgpt` ([providers](providers-models.md)). |
| Signed in to ChatGPT, still asks for `OPENAI_API_KEY` | Login does not switch the default model. Run `uio --model chatgpt/gpt-6-sol "..."` or `uio settings set model chatgpt/gpt-6-sol`. |
| Missing commands in `uio doctor` | Add the command's folder to the invoking shell's `PATH` (Bash does not source shell profiles), or remove it from `tools.executable_hints`. |
| Unexpected new conversation | Compare `routing.key_digest` in `uio doctor --json`, inspect `UIO_SHELL_KEY`/`UIO_CONVERSATION`, or use `uio continue REF` / `-c REF`. |
| Busy, exit 3 | Check `uio list --active`, pass `--wait`, or use a separate `--name`. Stale leases after a crash recover automatically on the next prompt or `uio cleanup`. The message names the process that holds the conversation. |
| Provider unavailable or rate limited, exit 9 | Wait and run `uio retry` (add `--repeat` if the failed run already ran commands; see [retry](conversations.md#retry-a-prompt)). |
| Context limit, exit 4 | [Compaction](compaction.md#when-it-happens) could not free enough space. Send a shorter prompt, `uio fork --at EVENT_ID`, or `uio clear`. |
| Trust required, exit 6 | Confirm on `/dev/tty`, pass `--trust` explicitly, or use `--tools=off` ([permissions](permissions.md)). |
| Incomplete usage or unknown cost | Check model prices and `chat.include_usage` ([usage](input-output.md)); unknown is not zero. |
| Broken settings / missing directory / interrupted tool | Fix the named TOML file ([settings](reference/settings.md)), run `uio clear` in an existing directory, or follow [data and recovery](data-and-recovery.md). |

## Error messages

| Message | Action |
| --- | --- |
| `PROVIDER has no saved model list: ...` | Check `base_url` (usually ends in `/v1`, [custom endpoints](custom-endpoints.md)) and key variable, then run `uio models refresh PROVIDER`. |
| `model cache folder PATH must be private; run: chmod 700 PATH` | Run the printed `chmod 700` command. |
| `provider HTTP 400 ...` | Inspect the redacted provider error type/message (also in `uio history --events`). |
| `ChatGPT plan usage limit reached` | Wait for quota reset at [chatgpt.com/settings/usage](https://chatgpt.com/settings/usage) or switch to `--model openai/MODEL` ([ChatGPT plan usage](providers-models.md#chatgpt-plan-usage)). |
| `ChatGPT plan usage was not allowed at sign-in` | Re-run `uio login chatgpt` and grant plan usage permission. |
| `unknown setting "KEY"; did you mean OTHER?` | Use the suggested key or `uio settings describe`. |
| `the database needs an upgrade, but another uio is running` | Wait for other `uio` runs to finish and retry ([upgrades](data-and-recovery.md#upgrades)). |
| `database schema N is from an early uio build` / `needs a newer uio` | [Back up](data-and-recovery.md#backups-and-restore) first; upgrade uio or roll back within 7 days ([upgrades](data-and-recovery.md#upgrades)). |
| `PATH: Git marker must be a directory or regular file` | uio does not support a `.git` that is a symbolic link. Move the Git folder back into the project, or work in a second work tree from `git worktree add`. |
| `the file snapshots in PATH could not be cleaned up: ...` | The undo data of one project cannot be packed again, for example because the project folder is gone. It leaves with the conversations of that project; `uio delete --purge REF` removes them now. |
| `model cache for PROVIDER unavailable` | Run `uio models refresh` to replace the damaged cache file. |

Use `-v` on a prompt for full command diagnostics (and `UIO_TRACE_TRANSPORT=1` for HTTP traces), and always check [exit codes](reference/commands.md#exit-codes) alongside JSON status.

[User documentation](README.md) | [Implementation](technical/architecture.md)
