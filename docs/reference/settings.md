# Settings reference

| Item | Location |
|---|---|
| Database | `~/Library/Application Support/uio/uio.db` |
| Override | `UIO_DATA_DIR` (used by every test) |
| Trusted directories and project settings files | In the database |
| ChatGPT sign-in tokens | macOS login Keychain when available and the tokens fit; otherwise `credentials.json` in the data directory, mode `0600` |
| ChatGPT host identity | `chatgpt-host.json` in the data directory, mode `0600`; `uio logout` keeps it |
| User config | `$XDG_CONFIG_HOME/uio/config.toml` (default `~/.config/uio/config.toml`) |
| Project instructions and skills | Nearest `AGENTS.md` and usable `.agents/skills/` within the Git boundary (starting directory only outside Git), plus independently merged global skills |

`uio help files` and `uio help environment` print these locations and variables. Precedence: flag of this prompt, then flag that started the conversation, then environment variable, then selected project config, then user config, then built-in default. [Locations and precedence](../configuration.md#locations-and-precedence) explains which project file a conversation selects, and [how long a flag counts](../configuration.md#how-long-a-flag-counts) which values a conversation keeps.

The app does not load `.env` automatically; export credentials in the invoking shell, or configure `providers.NAME.api_key_command` in user settings. Settings come from flags and settings files, not from the environment, with one exception: `UIO_TOOLS` (`tools.enabled`: `1` or `true`, `0` or `false`), which Bash exports for a `uio` that a run's command starts. A `uio` started from the shell sandbox gets exactly this variable from its caller.

Validation and compatibility rules:

- Malformed TOML, a known key with a value of the wrong type, invalid provider records, invalid capability records and invalid limits are refused before provider or tool access.
- An unknown key in a settings file is ignored with a warning on stderr that names the file, the key and the nearest known key (`uio: PATH: uio ignores unknown setting "KEY"; did you mean OTHER?`). Each warning appears once per command.
- A renamed key keeps working under its old name with the warning `setting "OLD" is now called "NEW"`, and `uio settings set OLD` writes `NEW`: `retention.unnamed_days` is `retention.inactive_days`.
- `limits.tool_output_model_bytes` became `tools.output_tokens`, which counts tokens instead of bytes, so its old value is ignored with a warning. A key from before settings were grouped, such as `max_steps`, warns with its new name (`unknown setting "max_steps"; it is now "limits.max_steps"`).
- Provider `http` and `https` URLs must not contain credentials, query parameters or fragments; `unix://` URLs are also accepted for local Unix sockets (see [provider records](#provider-records)). Prices must be finite and nonnegative.
- `uio status` validates config without contacting a provider; `uio help`, `--version` and `uio doctor` remain available with a broken config.

Example config:

```toml
# Hand-written example; IDs are examples. `uio settings set` and `unset` keep comments and layout where possible.
model = "chatgpt/gpt-6-sol"
effort = "high"

[subagents]
model = "chatgpt/gpt-6-sol"       # starting model; the agent may choose another
effort = "low"                         # empty: provider default
max_count = 4
max_tokens = 2000000                   # billed tokens shared by one root run's subagents

[tools]
enabled = true                         # false revokes Bash (same as --tools=off)
output_tokens = 8192                   # counted with the model record's tokenizer
timeout_seconds = 300
max_parallel_commands = 8              # commands one Bash call may run at the same time

# Built-in providers (openai, chatgpt, openrouter, anthropic, gemini) need no
# entry. Any other OpenAI-compatible endpoint is added like this:
[providers.local]
protocol = "openai-chat"
base_url = "http://localhost:11434/v1"
api_key_env = ""                       # none needed for a local server

# Capability record for a model uio does not know, so it gets a real context
# window and effort levels instead of assumed defaults.
[models."local/qwen3-coder"]
context_window = 131072
max_output_tokens = 16384
efforts = ["none"]

[checks]
commands = ["make test"]               # must pass after a final answer that changed files
attempts = 2                           # failures sent back to the model before exit 7
timeout_seconds = 600                  # for each check

[limits]
max_steps = 0                          # 0 means no limit
timeout_seconds = 0                    # 0 means no limit
max_tokens = 0                         # billed tokens per primary run; 0 means no limit
max_output_tokens = 32768              # capped by the model's capability record
max_context_tokens = 272000            # window a run uses, capped by the model's own; compaction starts at 85%

[retention]
inactive_days = 30                     # days without a new turn, named conversations included
deleted_days = 7
```

`uio settings set`, `add`, `remove` and `unset` edit changed lines in place so comments and layout stay intact, falling back to a full TOML encode only for layouts the line editor does not handle (such as inline tables). Unchanged writes leave the file's bytes untouched so project trust stays valid, and a table left empty by `unset` is removed.

Capability records are assertions about an endpoint and model, so configure them from verified protocol behaviour. Unsupported thinking modes and tool choices are errors. Custom Chat Completions providers default to no extra replay fields; configure `replay_fields = ["reasoning_details"]` only when the endpoint supports them.

- **Pricing and long context:** records can set per-million-token prices (`input_price`, `output_price`, `cache_read_price`, `cache_write_price`, `cache_write_1h_price`) and `long_context_threshold`. A request above the threshold multiplies every input price by `long_context_input_factor` and the output price by `long_context_output_factor`, or stays unpriced when either factor is missing. A run that sends such a request warns at its end and names the `limits.max_context_tokens` that compacts before the threshold. Setting `long_context_cap = true` stops the active window at the threshold so the run compacts before reaching the higher tier; the built-in `anthropic/claude-haiku-5-5` record sets it, and `false` gives the larger window back.
- **Cache diagnostics:** `cache_min_tokens` (the shortest prefix the provider caches) and `cache_lifetime_seconds` (how long an unused prefix stays cached) only explain [cache misses](../conversations.md#prompt-cache); unset values stay unknown and such misses read `unknown`.

The schema is plain and documented; inspecting the database with `sqlite3` is a supported debugging path.

## Built-in scalar and limit defaults

Generated from the settings registry. Values describe a new conversation without overrides; model metadata and provider defaults are separate transport records. `uio settings get KEY` prints the same purpose with the choices or range a setting accepts.

| Key | Type | Default | Scope | Purpose |
| --- | --- | --- | --- | --- |
| `checks.attempts` | integer | `2` | run | How often a failing check sends the run back to the model. |
| `checks.commands` | array | `none` | run | Commands that must pass after the model's final answer when the run changed files. |
| `checks.timeout_seconds` | integer | `600` | run | Time one check command may run. |
| `effort` | string | `""` | conversation | Reasoning effort for new conversations; empty uses the provider default. |
| `hooks.after_edit` | array | `none` | run | Commands that run once after the final answer when the run changed files, before the checks, such as a formatter. |
| `hooks.after_run` | array | `none` | run | Commands that run once after each prompt has ended, such as a notifier. |
| `hooks.timeout_seconds` | integer | `120` | run | Time one hook command may run. |
| `input.references` | boolean | `false` | run | Attach @path file references in prompts without passing --references. |
| `limits.max_context_tokens` | integer | `272000` | run | Largest context window a run uses, capped by the model's own; compaction starts at 85% of it. |
| `limits.max_output_tokens` | integer | `32768` | run | Most tokens the model may write in one response, capped by the model's own limit. |
| `limits.max_steps` | integer | `0` | run | Most provider requests one prompt may make; 0 means no limit. |
| `limits.max_tokens` | integer | `0` | run | Billed tokens one primary run may use before it stops; 0 means no limit. |
| `limits.timeout_seconds` | integer | `0` | run | Longest one prompt may run, including every request and command; 0 means no limit. |
| `model` | string | `openai/gpt-6-sol` | conversation | Model for new conversations, written as provider/model. |
| `output.reasoning_summary` | boolean | `false` | run | Requests a readable summary of the model's reasoning. |
| `output.theme` | string | `terminal` | invocation | Colors of terminal output. |
| `output.verbosity` | string | `tools` | invocation | How much progress uio prints while a prompt runs. |
| `retention.deleted_days` | integer | `7` | maintenance | Days a deleted conversation can be restored before cleanup purges it. |
| `retention.inactive_days` | integer | `30` | maintenance | Days without a new turn after which cleanup purges a conversation, named or not. |
| `sandbox.allow_localhost_ports` | array | `none` | run | Loopback TCP ports sandboxed commands may connect to. |
| `sandbox.allowed_domains` | array | `none` | run | Hosts sandboxed commands reach in proxy mode. |
| `sandbox.editable_paths` | array | `none` | run | Files uio protects by default that sandboxed commands may change. |
| `sandbox.enabled` | boolean | `true` | run | Runs Bash commands in the shell sandbox. |
| `sandbox.hidden_files` | array | `none` | run | Secret files sandboxed commands may not read or change. |
| `sandbox.network` | string | `off` | run | Whether sandboxed commands use the network: off, proxy or on. |
| `sandbox.pass_env` | array | `none` | run | Environment variable names or glob patterns forwarded into sandboxed commands. |
| `sandbox.protected_paths` | array | `none` | run | Files or folders in the project sandboxed commands may not change. |
| `sandbox.read_paths` | array | `none` | run | Files or folders sandboxed commands may also read. |
| `sandbox.write_paths` | array | `none` | run | Files or folders sandboxed commands may also read and write. |
| `subagents.effort` | string | inherits effective primary choice | run | Reasoning effort subagents start with. |
| `subagents.max_count` | integer | `4` | run | Most subagents of one run that may be unfinished at the same time. |
| `subagents.max_tokens` | integer | `2000000` | run | Billed tokens all subagents of one run may use together; each child gets a fixed share when it starts. |
| `subagents.model` | string | inherits effective primary choice | run | Model subagents start with. |
| `tools.apply_patch` | boolean | `false` | run | Gives the model the apply_patch command to edit files; false leaves editing to git apply, sed and other commands. |
| `tools.bash_session` | boolean | `true` | run | Gives the model the bash_session tool, whose scripts keep their variables, functions and directory until the run ends. |
| `tools.check_order` | string | `parallel` | run | Trial: what happens to a command that stands after an edit in the same list. |
| `tools.enabled` | boolean | `true` | run | Gives the model the Bash tool; false is the same as --tools=off. |
| `tools.executable_hints` | array | `none` | context | Commands added to the built-in ones that the system prompt names when they are on PATH. |
| `tools.max_parallel_commands` | integer | `8` | run | Most commands one Bash call may run at the same time. |
| `tools.minify_output` | string | `auto` | run | Controls how command output the model only reads is shortened to save tokens. |
| `tools.output_tokens` | integer | `8192` | run | Most tokens of one command's output the model sees; longer output keeps its start and end. |
| `tools.timeout_seconds` | integer | `300` | run | Time one command may run when the model asks for no other timeout. |

## Environment variables

| Variable | Meaning |
| --- | --- |
| `UIO_TOOLS` | `0` disables tools, `1` enables within root restrictions |
| `UIO_DATA_DIR` | Data directory override |
| `XDG_CONFIG_HOME` | Absolute global config/skills base, default `~/.config` |
| `UIO_CONVERSATION` | Explicit routing reference; does not change shell attachment and conflicts with `--new`/`--name` |
| `UIO_SHELL_KEY` | Integration-owned stable shell routing key |
| `UIO_PARENT`, `UIO_TOOLS` | Nested invocation hints exported by Bash; verified run ancestry decides whether a primary agent or a subagent runs the command |
| `UIO_DELEGATE_FD` | Set by Bash inside the shell sandbox: the descriptor through which a `uio` command runs outside the sandbox. Do not set it |
| `UIO_OUTPUT`, `UIO_SESSION` | Exported by Bash: the folder with the [whole output](bash-tool.md#whole-output) of earlier commands, and the folder of [`bash_session`](bash-tool.md#bash_session) |
| `UIO_EDIT_FORMAT` | Exported by Bash: the run model's edit format, which `apply_patch --help` explains first, or `none` when `tools.apply_patch` is `false` |
| `OPENAI_API_KEY`, `OPENROUTER_API_KEY`, `ANTHROPIC_API_KEY`, `GEMINI_API_KEY` | Built-in API credential sources |
| `VISUAL`, `EDITOR` | The editor `uio --edit` runs, in that order; when neither is set, it tries `nano`, `pico`, `vim` and `vi` on `PATH` |
| `TERM`, `NO_COLOR`, `CLICOLOR_FORCE` | Terminal capability and colour hints; forced colour never styles redirected output |
| `PATH`, `HOME` | Executable discovery and default home-based paths |

Bash also sets `GIT_TERMINAL_PROMPT=0`, `GIT_PAGER=cat`, `PAGER=cat`, `NO_COLOR=1`, `CLICOLOR=0` and `TERM=dumb` for commands. Arbitrary custom `api_key_env` names select credentials. Test and measurement harness variables are documented beside their tools rather than being user settings.

## Additional setting leaves

### Output

- `output.verbosity` defaults to `tools` (`quiet`, `tools` or `verbose`).
- `output.theme` defaults to `terminal` (`terminal`, `light`, `dark` or `plain`). Theme is an invocation preference. A verbosity flag on the first prompt also counts for the later prompts and retries of the conversation, but not for reports such as `uio history`; `--set output.verbosity=tools` gives the normal output for one prompt.
- `output.reasoning_summary` (default `false`) asks `openai` and `chatgpt` models for a readable reasoning summary (`reasoning.summary = "auto"`) and `gemini` models for thought summaries (`includeThoughts`), which `uio history --reasoning` shows; other protocols ignore it. It applies per run: earlier turns replay unchanged, and a returned summary replays with its reasoning item.

### Tools and images

- **Executable hints (`tools.executable_hints`):** the system prompt names available commands on `PATH`. The built-in list is `bash` (required), core commands (`cat`, `head`, `tail`, `find`, `grep`, `sed`, `awk`), `uio`, and `apply_patch` when `tools.apply_patch` is `true` (both linked to the running uio binary first on `PATH` in tool-enabled runs, so they need no lookup), and optional commands (`rg`, `fd`, `sd`, `ast-grep`, `jq`, `pgrep`). The system prompt lists all names in alphabetical order. `tools.executable_hints` adds unique names (at most 64 items, 1 to 64 bytes matching `[A-Za-z0-9._+-]+`, excluding `.`, `..` and leading `-`). Like every array setting, a project list replaces the user list. Hints are checked without execution and captured once when tools are enabled; `uio doctor` checks the same list ([doctor JSON](doctor-json.md)).
- **Bash session (`tools.bash_session`):** `true`, the default, declares the tool [`bash_session`](bash-tool.md#bash_session) to the model. With `false`, a new conversation declares only `bash`. A conversation keeps the declaration of its first message, so start a new one with `uio clear` after you turn the tool on. After you turn it off, a call in an older conversation runs nothing and says why.
- **Patch command (`tools.apply_patch`):** `true` gives the model the [`apply_patch`](apply-patch.md#give-it-to-the-model) command, in the prompt and on the `PATH` of commands. With `false`, the default, the prompt explains `git apply` and `sed` instead.
- **Disabling tools (`tools.enabled`):** setting `false` (or `--tools=off`) revokes Bash while keeping the frozen tool schema so the request prefix stays unchanged ([run without tools](../tools-and-subagents.md#run-without-tools), [Bash tool](bash-tool.md#arguments)). A refused call counts against `limits.max_steps`. A model profile with `tool_support = 'unsupported'` declares no tools and still requires `--tools=off`. `--tools` wins over `false` in the settings files.
- **Parallel commands (`tools.max_parallel_commands`):** default 8, at most 64 per Bash call. The [Bash tool](bash-tool.md) describes how a conversation keeps its first-message limit, returns results early, refuses longer lists and announces limit changes.
- **Order of edits and checks (`tools.check_order`):** a trial, which will be removed once one behaviour is chosen. `parallel` (the default) starts all commands of a list at once. `advice` does the same, and the system prompt of a new conversation tells the model to join an edit and its check with `&&`. `wait` starts the commands after an edit when the edit has ended ([edits in a list](bash-tool.md#edits-in-a-list)).
- **Output minification (`tools.minify_output`):** default `auto` (`auto` runs lossless transforms and lossy shortening when output exceeds `tools.output_tokens`; `lossless` runs lossless transforms only; `off` cuts only at the token limit). Older settings files with `true` or `false` still work as `auto` and `off`. History keeps the output in the form that the model read ([minified output](bash-tool.md#minified-output)).
- **Image shrinking:** uio shrinks every image from `--file`, piped input or command output to the model's `image_resize` rule before storing and sending it (input limit 20 MiB). Stored images keep their stored size if the conversation later switches models ([images](bash-tool.md#images)).

### Sandbox

- `sandbox.enabled` (default `true`): runs every Bash command in the shell sandbox. Tool calls are refused while it is enabled but cannot start.
- `sandbox.network` (default `off`): `off`, `proxy` (built-in package registries plus `sandbox.allowed_domains` through an outside proxy) or `on` (full network). Settings files may also write `true` or `false` for `on` and `off`. Bare `--network` enables `proxy`; `--network=on` enables `on`.
- `sandbox.read_paths` and `sandbox.write_paths`: extra files or folders commands may read, or read and write (absolute or `~/`, at most 64 per list; missing paths are skipped). Commands can change a single file in `sandbox.write_paths`, but they cannot replace or remove it. Add its folder instead for a program that saves by renaming a new file over the old one. Commands do not run when a path passes through a link inside another writable folder, or inside a folder that commands could change in an earlier run; use the path that the link leads to. A `sandbox.read_paths` entry inside the project also opens the credential files there that Git does not track. It does not open files that match `.env`, `.env.*` or `sandbox.hidden_files`.
- `sandbox.hidden_files`: extra patterns hidden from commands (at most 64), in addition to built-in `.env` and `.env.*` (except `.env.example`, `.env.sample`, `.env.template` and `.env.dist`) and [credential files that Git does not track](../permissions.md#secret-files). Patterns without `/` match any filename; patterns with `/` match from the project root. Patterns use `*` and `?` only, ignore case and cannot contain `[`, `]`, `\`, `~`, `.` or `..` parts.

- `sandbox.protected_paths`: extra files and folders that commands may not change (at most 64), with the pattern rules of `sandbox.hidden_files`. A folder covers everything below it.
- `sandbox.editable_paths`: built-in protected files that commands may change, such as `.vscode` or `.husky` (at most 64). User settings only. A pattern that covers `.git`, `HEAD`, a shell startup file or `.agents`, or that names no [protected file](../permissions.md#protected-files), is refused. A path in both lists stays protected.

The `sandbox.hidden_files` and `sandbox.protected_paths` lists of the user and the project are combined.

A project's `.agents/uio.toml` may set all sandbox keys above except `sandbox.editable_paths`. Commands cannot change that file, and the trust prompt names every loosened sandbox setting. The system prompt describes the sandbox, and the next message announces changes ([permissions guide](../permissions.md#shell-sandbox)).

### Checks and hooks

- **Checks (`checks.commands`):** commands uio runs after a primary tool-enabled run edits project files (at most 16, none empty). They run in order from the project root inside the sandbox with the same output limits as Bash; the first failure stops the rest and returns the command, failure reason and shortened output to the model up to `checks.attempts` times (default 2, at most 20; 0 sends nothing back) before ending with status `stopped`, cause `check.failed` and exit 7. Runs that hit a step, token or context limit after changing files run checks once as a report without another model attempt. `checks.timeout_seconds` (default 600) bounds each check (exceeding it or printing over 16 MiB counts as failed). `--set checks.commands=` empties the list ([check commands](../tools-and-subagents.md#check-commands-after-the-model-finishes)).
- **Hooks (`hooks.after_edit`, `hooks.after_run`):** at most 16 non-empty commands each, bounded by `hooks.timeout_seconds` (default 120), each receiving a versioned JSON object on stdin. `after_edit` runs once per batch of changed files before checks (failures go back to the model up to `checks.attempts` times before exit 7, cause `hook.failed`). `after_run` runs once after each primary prompt that was not interrupted and did not time out (failures warn only). User hooks (in `~/.config/uio/config.toml` or `--set`) run outside the sandbox with your normal permissions. Project hooks (in `.agents/uio.toml`) run inside the shell sandbox (`after_run` read-only) and are skipped with a warning when the sandbox is off. Hooks never run in subagents or `--tools=off` runs. `--set hooks.after_edit=` or `--set hooks.after_run=` empties a list ([hooks](../tools-and-subagents.md#hooks)).

The system prompt names active checks, the next message announces changes, and the trust prompt lists checks and hooks in `.agents/uio.toml`.

### Provider records

`uio settings get` explains every provider and model field for any record name, and `uio settings describe --all` lists them. Only user settings can set `providers.*` keys; a project file that sets one is refused with an error naming the user settings file.

| Field | Values and rules |
| --- | --- |
| `protocol` | `openai-responses`, `openai-chat`, `anthropic` or `gemini`. |
| `base_url` | `http` or `https` URL (no credentials, query or fragment), or `unix:///PATH/model.sock` / `unix://~/PATH/model.sock` (API root `/v1`, override with `?path=/api/v1`; socket path at most 103 bytes). |
| `api_key_env` | Environment variable holding the API key, or empty for no `Authorization` header. |
| `api_key_command` | Command run once per invocation outside the sandbox whose trimmed stdout supplies the API key (user settings only; output is never logged in errors). uio stops the command after 60 seconds, which leaves time to unlock a password manager. |
| `auth` | Empty for key authentication, or `chatgpt` for `uio login chatgpt` (accepted only on the official OpenAI Responses endpoint; billed by subscription). |
| `api_equivalent` | Provider whose per-token prices value a subscription provider's requests (for example, built-in `chatgpt` sets `api_equivalent = "openai"`). |
| `model_listing` | Empty/`standard` (OpenAI shape), `anthropic`, `gemini`, `openrouter` (also supplies limits, prices or PDF support) or `disabled`. |
| `replay_fields` | Endpoint-specific allowlist of extra fields to replay on Chat Completions turns. |
| `chat.*` | Chat Completions options: `output_token_field`, `effort_parameter`, `include_usage`, `parallel_tool_calls`, `cache_key`, `document_part` and `unreported_cache` ([custom endpoints](../custom-endpoints.md)). |

Built-in providers set these fields themselves (`chatgpt` sets `auth = "chatgpt"` and `api_equivalent = "openai"`; `anthropic`, `gemini` and `openrouter` set their own `model_listing`), so a custom provider gets the same behaviour with the same fields.

### Model records

Dynamic map keys are quoted TOML components where needed, such as `models."local/namespace/model:tag".context_window`. Unknown leaves are rejected.

| Field | Values and rules |
| --- | --- |
| `extends` | Base `PROVIDER/MODEL` record to inherit fields from before applying overrides (unknown bases and cycles are refused). |
| `context_window`, `max_output_tokens` | Positive token limits. A run uses the smaller of `context_window` and `limits.max_context_tokens` as its compaction window. The scripted `fake/echo` model accepts only `models."fake/echo".context_window`. |
| `efforts`, `effort_map` | Supported normalised effort levels and optional string map to provider-specific parameter values. |
| `thinking`, `tool_choice`, `cache_breakpoints` | Anthropic options: `thinking` (`""`, `adaptive`, `disabled`), `tool_choice` (`""`, `auto`), and Boolean `cache_breakpoints`. |
| `tool_support` | Empty/`unknown`, `supported` or `unsupported`. |
| `image_input`, `pdf_input` | Empty/`unknown`, `supported` or `unsupported`; only `supported` allows [images](../input-output.md#images) or [PDFs](../input-output.md#pdfs) to reach the model. Built-in OpenAI, Anthropic and Gemini records set both; Anthropic and OpenRouter listings report them where supported. |
| `image_resize` | Scaling and token-estimate rule: `claude-high` (2,576 px/side, 4,784 tokens; Claude 4.7+ and default when empty), `claude-standard` (1,568 px, 1,568 tokens), `openai-high` (2,048 px, 2,500 patches of 32 px; GPT-5.4 to GPT-5.6) or `openai-patches` (2,500 patches, no side cap; GPT-6 models). |
| `tokenizer` | Empty/`generic`, `o200k` (built-in OpenAI) or `claude` (built-in Anthropic); counts `tools.output_tokens` ([results](bash-tool.md#results)). |
| `edit_format` | Empty, `search_replace` or `apply_patch`; decides which [apply_patch](apply-patch.md#edit-formats-per-model) format is shown first (empty selects `search_replace` for Claude models and `apply_patch` for others). Only used when `tools.apply_patch` is `true`. |
| `structured_output` | Empty/`prompt` or `native`; chooses whether `--schema` uses the protocol's schema field or the message ([answers a script can parse](../input-output.md#answers-a-script-can-parse)). |
| `compaction` | Empty or `native` (`openai-responses` and `anthropic` only); asks the provider for native [compaction](../compaction.md#provider-compaction). The built-in `openai` and `anthropic` records set `native`; `chatgpt` and OpenRouter leave it empty. |
| `input_price`, `output_price`, `cache_read_price`, `cache_write_price`, `cache_write_1h_price` | Nonnegative per-million-token prices; missing values stay unknown and explicit zero is preserved. |
| `long_context_threshold`, `long_context_cap`, `long_context_input_factor`, `long_context_output_factor` | Nonnegative threshold, Boolean cap and factors of at least 1 for long-context pricing tiers. |
| `cache_min_tokens`, `cache_lifetime_seconds` | Positive values used to explain cache misses. |

### Limits, subagents and fixed bounds

- **Primary token limit:** a run with `--max-tokens` or `limits.max_tokens` checks before each request that billed tokens so far, estimated new input and `limits.max_output_tokens` fit the limit, stopping with exit 4 otherwise.
- **Subagent token pool:** a subagent gets a fixed cap at startup: the lower of its own token limit and the remaining `subagents.max_tokens` pool divided by free child places (`subagents.max_count` minus unfinished children). What remains is the pool minus billed tokens of finished children (or full cap when usage is unknown) and caps of unfinished children. Actual usage may exceed a cap by one request's estimate error. A child exits 4 when no places or pool tokens remain.
- **Subagent defaults:** `subagents.model` and `subagents.effort` set the starting choice for new subagents (unset inherits the primary's choice; explicitly empty `subagents.effort` selects the provider default).
- **Numeric ranges:** integer limits are positive except `limits.max_tokens` (0 removes the cap) and retention values (0 removes age delay). Retention day maximum is 365000; `tools.max_parallel_commands` maximum is 64. Most limits are at most 2147483647; token budgets and context windows use wider integer bounds.
- **Fixed safety bounds (not settings):** compaction thresholds ([compaction internals](../technical/compaction.md#limits)), 100 discovered skills, automatic cleanup every 24 hours, 1 MiB aggregate text input, 64 MiB of images and PDFs per prompt, 32 attachments per prompt, 30-second piped stdin deadline, 64 KiB of `AGENTS.md`, 256 KiB tool output in memory per command, 16 MiB total output per command before stop, and 8 MiB per provider response. Configuring them under `[limits]` is an unknown-key error.

[Settings JSON](settings-json.md) exposes every concrete configured leaf's type, unit, allowed values, bounds, `applies_to` and origin.

[Reference index](README.md)
