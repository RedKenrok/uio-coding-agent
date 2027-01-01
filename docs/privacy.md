# Privacy and data

**A prompt can send project information to your model provider even with `--tools=off`.** This flag prevents command execution. It still allows uio to send the prompt, attachments and conversation context.

Review pasted text before using [`--references`](input-output.md#file-references-and-line-ranges). A reference such as `@notes:3-5` sends the filename and selected lines to the provider and saves them in the conversation. A bare `@notes` sends the whole file. Inline references respect hidden file rules and the project boundary, including through symbolic links. The project starts at the nearest enclosing Git root or the invoking directory outside Git. Explicit `-f` attachments can include external and hidden files. uio warns about hidden files.

## What the provider receives

A request can include earlier messages, summaries, project paths, [project instructions and skills](project-guidance.md), and results from earlier commands. For example, a test failure can include source code or customer data. A follow-up question can send that context again.

Before sharing sensitive work, check the selected model with `uio status`. Review any [custom endpoint](custom-endpoints.md) and the provider's rules for storing and using requests. Start a new conversation with `uio clear` to leave previous messages out. Check the current directory and its instructions too.

API requests can cost money. ChatGPT requests count toward plan limits. Attachments and repeated requests can increase usage. Run `uio usage` to review estimates. Prices may be unknown.

## What commands can access

By default, Bash can read and change project files. It can read some system and development folders. The [sandbox](permissions.md#shell-sandbox) blocks network access for commands. uio itself still contacts the provider. Allowing network access gives commands another way to send data.

The sandbox hides common [secret files](permissions.md#secret-files) by default, such as `.env` and keys that Git does not track. It leaves templates such as `.env.example` readable. Add other sensitive paths to `sandbox.hidden_files`. Review directory trust and project settings before accepting them. These file rules apply to commands. Check files yourself before attaching them.

uio removes configured provider key variables from Bash even with the sandbox off. Inside the sandbox, commands receive your Git `user.name` and `user.email` (so commits keep your author identity while `~/.gitconfig` stays hidden), a filtered `PATH` containing only folders readable inside the sandbox (so tools resolve without exposing unreadable host paths), a short list of non-secret toolchain variables (`VIRTUAL_ENV`, `CONDA_PREFIX`, `JAVA_HOME`, `CARGO_HOME`, `RUSTUP_HOME`, compiler and certificate paths), and any extra variables you explicitly allow with `sandbox.pass_env`. Because a model can run `env`, those values can reach your model provider. Other credentials in your environment can reach commands when you disable the sandbox. uio filters known secret values from command output before storing it or sending it to the model. It can miss unknown or transformed secrets. Keep secrets out of prompts and attachments.

While a run works, uio keeps output that the model does not see in full in files in its data folder. Only your user account can read them. They hold the bytes as printed, including secrets. uio removes them when the run ends. After a crash, they stay until `uio cleanup` removes them. The variables of [`bash_session`](reference/bash-tool.md#bash_session) are stored in the same way, without those that a command gets from the environment.

## What stays on disk

Run `uio doctor` to find the data and settings folders. The data folder holds the conversation database, including attachments and the tool output that the model read, and a private Git store for undo snapshots. ChatGPT sign-in stores OAuth tokens in the macOS login Keychain when available, or in `credentials.json` on other systems, alongside a separate registration file, `chatgpt-host.json`. Protect this folder and any [backups](data-and-recovery.md#backups-and-restore).

By default, inactive conversations expire after 30 days. Deleted conversations normally remain recoverable for seven days. Active sessions and forks can keep history longer.

## Remove data

- `uio clear` starts fresh and keeps the previous conversation.
- `uio delete REF` marks a conversation for deletion. Replace `REF` with its name or ID from `uio list`.
- `uio delete --purge REF` permanently removes the conversation and its subagents. Review [forks and deletion](data-and-recovery.md#remove-a-conversation-now) first. Usage records can still include the project path, time, model, token counts and prices. Review `uio cleanup --dry-run` before removing retained usage with `uio cleanup`.
- To remove all local data, follow [Remove uio](installation.md#remove-uio).

Local deletion cannot recall information already sent to a provider. Check backups, redirected output and shell history separately. If you shared a secret, revoke or replace it.

[User documentation](README.md) | [Permissions](permissions.md)
