# Settings JSON, schema version 1

`uio settings --json`, `settings get KEY --json` and `settings --conversation REF --json` produce one object on stdout. They are offline: no provider request, executable lookup, instruction-body loading, trust interaction, lease, recovery, attachment, cleanup or database creation occurs. Explicit conversation inspection opens existing storage read-only.

The envelope contains:

| Field | Meaning |
|---|---|
| `schema_version` | Integer `1`. |
| `selection` | `preview` for discovery from the invocation directory, or `pinned` for an admitted conversation's stored selection. |
| `user_config` | Object with `path` and boolean `exists`. |
| `project_config` | Object with `path` and boolean `exists`; empty path means none selected. |
| `global_folder` | Current absolute user configuration folder. |
| `global_skills` | Current derived global skills path; inspection does not scan it. |
| `discovery` | Preview-only path lookup with resolved `start`, inclusive `boundary`, `kind`, selected `agents` and `agents_origin`; absent for pinned inspection. |
| `conversation_id` | Present for explicit conversation inspection. |
| `settings` | Entries sorted by canonical TOML key, or one entry for `get`. Provider and model catalogue entries (`providers.*`, `models.*`) are included only with `--all` or when requested by `get`. |
| `derived` | Selected model, supported efforts, effective context window and output ceiling, effective cache support and prices, resolved subagent choices and verified root restrictions when applicable. |
| `snapshot` | Optional stored local run settings/provenance and captured context metadata. Instruction bodies are omitted. |

Every entry is a writable TOML leaf. Data, routing, project and credential facts are reported by [doctor](doctor-json.md) instead.

Each entry contains `key`, `type` (`string`, `boolean`, `integer`, `number`, `array` or `map`), `unit`, `applies_to` (when a value takes effect), `configured`, `effective_value`, `source` and `writable`. `configured` contains the `builtin`, `user_config` and `project_config` layer values, including overrides masked by higher layers. Missing or unknown values are JSON null; empty strings, arrays, false and zero retain their distinct meanings. Optional `allowed_values`, `minimum`, `maximum` and `constraints` describe choices and bounds; `summary` says in one line what a setting or record field does, and `details` adds what a value means. `settings get` of a provider or model field whose record does not exist yet returns one entry with `effective_value` null, `source.kind` `builtin` and `"record_missing": true`; the field is otherwise absent.

`source` contains `kind` and optional `key`, `path` or `detail`. Kinds are `builtin`, `user_config`, `project_config`, `environment`, `flag`, `conversation_start`, `conversation`, `root_run`, `retry`, `derived` and `snapshot`. `conversation_start` marks a value that a flag chose when the conversation [started](../configuration.md#how-long-a-flag-counts), with that flag as `detail`; compare it with `configured` to see what it hides in the settings files. `conversation` marks a choice of model or effort that the conversation keeps. `retry` marks a stricter limit that [`uio retry`](commands.md#retry-details) kept from the run it repeats. Detail identifies an environment variable, flag, conversation or run where relevant. File sources identify their exact path. Provider and model keys use TOML quoting, for example `models."openai/gpt-6-sol".context_window`.

`derived.context_window_tokens` is the window a run uses: the smaller of the model's `context_window` and `limits.max_context_tokens`. `derived.output_ceiling_tokens` is separate from configured `limits.max_output_tokens`: it is the smaller of that setting and the model's recorded output limit, except that `chatgpt` reports its full recorded limit because the service controls output length, and `fake/echo`, which has no output limit, reports the setting. Prompt runs, compaction and fork suggestions use this same value. For unrecorded models, `verified_model_record` is false and `model_record_source` is `assumed for the service`. Unknown prices remain null. Root deadlines are separate from configured run timeout. Context snapshots are separate from the current candidate configuration and file values.

Delegation entries are `subagents.model` and `subagents.effort`. Their `effective_value` is the resolved starting choice for new subagents. When unset, `source.kind` is `derived` with detail `inherits effective primary choice`; an explicitly empty `subagents.effort` selects the provider default. Configuration origins remain separate from resolved inheritance.

`derived.subagent_model` and `derived.subagent_effort` show the effective starting pair. Verified agent inspection obtains these values from its live root and labels entries `root_run`. Conversation inspection also exposes `derived.historical_subagent_model` and `derived.historical_subagent_effort`, the pair the conversation's last run (or for a subagent, its root run) recorded in its `runs` row, when available. Child snapshots carry `root_run_id` and their actual selection and provenance. A historical choice cannot authorise admission.

`settings set` takes one or more `KEY VALUE` pairs; the target file is validated once after all of them, and the entries of every written key go to stdout. Writes take a plain value whose meaning follows the key type: text as typed, `true` or `false`, numbers, comma-separated lists and `name=value` pairs. A value already written in config file syntax is kept as written. Writes default to user scope. Project writes require `--scope project`. Target and completion diagnostics go to stderr, including `KEY is still overridden by SOURCE` when another layer still masks the written key; the resulting effective entry goes to stdout. `unset` removes an override and displays the lower-priority value. Writes validate without environment or conversation choices masking errors. They do not copy inherited settings into the target. A conversation pinned to no project file retains that selection after a project file is created.

`output.theme` is a writable invocation-scoped string with allowed values `terminal`, `dark`, `light` and `plain`, defaulting to `terminal`. Its effective value is a presentation preference; redirected, unsupported, JSON and verified nested destinations remain plain. Nonempty `NO_COLOR` disables SGR while empty `NO_COLOR` is unset. Inspection does not probe terminal capabilities. The reviewed entry fixture is `testdata/settings/output-theme.json`.

Examples:

```sh
uio settings get output.theme --json
uio settings set --scope project output.theme dark
uio settings unset output.theme
uio settings get output.verbosity --json
uio settings set output.verbosity quiet
uio settings set --scope project tools.executable_hints git,gh
uio settings unset --scope project tools.executable_hints
uio settings get 'models."openai/gpt-6-sol".efforts' --json
```

Settings inspection prints credential environment names (`providers.NAME.api_key_env`), never key values, tokens, authorisation headers or credential-file contents. The strict schema excludes test hooks, routing paths and credential values from writable TOML leaves. Agent Bash permits only inspection in the verified parent scope; writes are refused with exit 6.

Global paths are current invocation values, independent of the data directory and project selection. `snapshot.captured` retains the admitted `Discovery`, `AgentsPath`, `SkillsPath`, `GlobalSkillsPath` and frozen catalogues. Each stored skill has `scope`, `path` and `resolved_path`. Stored origins remain unchanged after cd, file edits or an XDG configuration change; inspection does not rediscover the admitted catalogue. Instruction bodies remain omitted.

Custom Chat options are typed transport entries: `providers.NAME.chat.output_token_field`, `providers.NAME.chat.effort_parameter`, `providers.NAME.chat.include_usage`, `providers.NAME.chat.parallel_tool_calls`, `providers.NAME.chat.cache_key`, `providers.NAME.model_listing`, and `models."NAME/MODEL".tool_support`. Inspection reports defaults for omitted/empty values and preserves configured origins. Defaults are `max_tokens`, `reasoning_effort`, true, null, `disabled`, `standard` and `unknown`, with the shipped OpenRouter effort option explicitly `openrouter` and its cache key explicitly `standard`. Cache key accepts empty, `standard` or `disabled`; `standard` sends the conversation's project-scoped `prompt_cache_key`. Explicit false is preserved for both nullable Boolean settings. Unsupported tool support refuses tool-enabled admission; disabled effort parameters cannot claim explicit effort levels. Disabling usage permits unbudgeted primary runs with unknown totals, refuses children and token-budgeted runs, and disables delegation. Parallel tool calls are sent only with declared tools, whatever the run's tool access.

Model provenance is separate from record presence. `derived.verified_model_record` remains false; provider observations and embedded/local assertions are not maintainer review. `derived.capability_record` indicates usable limits, and `derived.model_evidence` reports source, observation/freshness, profile, digest, overridden leaves and per-field sources for combined records. A stored `snapshot` holds settings and provenance only; the context window, output ceiling and prices a run was admitted with are kept with the run, not in the snapshot.
