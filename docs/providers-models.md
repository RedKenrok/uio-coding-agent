# Providers and models

A model name is `PROVIDER/MODEL_ID`. Everything after the first slash reaches the server unchanged, including namespaces and tags.

`uio help providers` prints this table and how to add a custom endpoint.

| Provider | Authentication |
| --- | --- |
| `openai` | Export `OPENAI_API_KEY` |
| `chatgpt` | `uio login chatgpt` |
| `openrouter` | Export `OPENROUTER_API_KEY` |
| `anthropic` | Export `ANTHROPIC_API_KEY` |
| `gemini` | Export `GEMINI_API_KEY` |
| `oiu` | Automatic via `~/Library/Application Support/oiu/endpoint.json` |

Gemini and the ChatGPT subscription are in preview: they work, but they need the most special cases and behaved unreliably in live checks, so their behaviour may still change between releases. `uio models` marks their models with `preview`.

Export real keys in your shell, or configure `providers.NAME.api_key_command` in user settings to read a key from a password manager (such as `op read ...` or `security find-generic-password ...`); never put keys in prompts. A key kept as `GOOGLE_API_KEY` works too after `uio settings set providers.gemini.api_key_env GOOGLE_API_KEY`.

`uio logout chatgpt` removes stored subscription sign-in. When the Keychain is locked, as in an SSH session, it fails and tells you to unlock the Keychain first. On macOS, ChatGPT OAuth tokens live in the login Keychain (migrating any legacy `credentials.json` on sign-in or refresh); on other systems, or when the Keychain is unavailable or the sign-in is too long for it (about 1,950 bytes), they live in private `credentials.json` in the data directory. Beside it, `chatgpt-host.json` keeps uio's identity toward OpenAI, so a new sign-in reuses the same registration on your ChatGPT account, even after `uio logout` or a new database.

API and subscription authentication do not fall back to each other. Bash receives a limited environment by default, and uio removes configured provider key variables even with the sandbox off. Other credentials can reach commands when the sandbox is off ([privacy and data](privacy.md)).

### Gemini

The `gemini` provider uses Google's native Gemini API (`protocol = "gemini"`, `https://generativelanguage.googleapis.com/v1beta`) with `x-goog-api-key` authentication, native `inlineData` images and PDFs, native `responseJsonSchema`, `thoughtSignature` replay, and optional thought summaries via `output.reasoning_summary` (`includeThoughts`). Tool calls, images, PDFs, `--schema` and the prompt cache work as with the other providers. `uio models gemini` lists every Gemini model that can answer a chat request, with the limits from Google's own model list. The built-in records add prices and effort levels for `gemini-4-carbon`, `gemini-4-neon`, `gemini-4-hydrogen`, `gemini-3.1-pro-preview`, `gemini-3.5-flash-lite` and `gemini-3.1-flash-lite`. Other models run with the provider's default effort, and their cost shows as unknown until you set their prices. Google documents that Gemini 3 and 4 models cannot turn thinking off, so their effort levels choose how much they think (`thinkingLevel`). The built-in record of `gemini-3.1-flash-lite` also lists `none` (`thinkingBudget` 0), which turned its thinking off in a live check. A free-tier key reaches only some models; the others answer with a quota error.

```sh
uio --model gemini/gemini-3.1-flash-lite --effort low "inspect this code"
```

### ChatGPT plan usage

`uio login chatgpt` uses OpenAI's Sign in with ChatGPT. Over SSH or on a headless machine, pass `--port N` (for `ssh -L N:127.0.0.1:N`) or `--no-browser` (automatic when `SSH_CONNECTION` is set) so you can open the URL in a local browser and paste the callback URL back. On OpenAI's page, allow ChatGPT plan usage: uio needs it to run models, and refuses a sign-in without it. The sign-in does not let uio see your ChatGPT conversations. Requests with `chatgpt` models count toward your plan's usage, which [ChatGPT settings](https://chatgpt.com/settings/usage) shows per app, and the completion line of each run says `ChatGPT plan`.

When the plan's usage runs out, or the limit you set for uio in ChatGPT settings, the run stops with `ChatGPT plan usage limit reached` and the link to that page, which shows when usage returns. uio does not retry, as OpenAI asks. Continue the conversation later, or switch to an API key for now with `--model openai/MODEL`. An account that may not use its plan in other apps gets `this ChatGPT account cannot use its plan in other apps`; only an API key helps then. Each message keeps the HTTP status, OpenAI's error code and the request ID, which OpenAI support asks for.

When `model` is not configured in settings, new conversations pick the first provider that has credentials available (`chatgpt`, `openai`, `anthropic`, `gemini`, `openrouter`, then `oiu`), and stderr notes which model was chosen and how to change it with `uio settings set model ...`. Existing conversations keep their saved model until you change it with `--model`. `doctor` reports which model new conversations will use, whether `oiu`'s discovery file was found and which endpoint it would use, and which provider credentials are available.

### Local `oiu` discovery

When `oiu` is installed or running, it writes `~/Library/Application Support/oiu/endpoint.json` (mode `0600`). uio reads that file automatically for the built-in `oiu` provider, choosing the Unix socket first (because socket permissions control access without an API key) and falling back to HTTPS or HTTP with its referenced `api_key_file`. Models come from `oiu`'s `/v1/models` listing, including each model's `max_model_len` context window. When the file is missing, `oiu` counts as having no credentials and causes no error; an unsupported discovery file `version` is refused with a message naming that version. You can still override `providers.oiu.*` in `~/.config/uio/config.toml`.

```sh
uio models
uio models openai
uio models --json
uio models refresh --json
uio --model openai/gpt-6-sol --effort high "inspect this code"
uio status
```

`models` prints an aligned table of model, effort levels, context window and record source, marking the configured model with `*`. "provider default" means the model takes no effort setting.

- **Caching and refresh:** providers with a fresh cached list are read straight from disk; missing or stale caches refresh in parallel with a short timeout, falling back to saved and configured records with a warning. `uio models` says `oiu is offline` when `oiu` is installed but does not run, and does not mention providers without a key or sign-in. `models refresh` always queries the network, loads global settings only, creates no database and exits 1 if any provider fails (`models refresh PROVIDER` refreshes one provider). Subscription listing defaults to disabled.
- **What listings report:** listings are observations; they do not establish account access or supported reasoning efforts. uio reads context limits from four listing types: Anthropic, Google's Gemini listing, official OpenRouter and custom endpoints that state `max_model_len` (such as vLLM and oMLX; see [listed context limits](custom-endpoints.md#listed-context-limits)). The `SOURCE` column names the record origin (`built-in`, `provider list` or `configured`) and notes the context window's own source when it differs.
- **Models without a known window:** when you choose a model of a local, custom or OpenRouter provider and no fresh list is saved, uio asks that server for its model list before the first prompt and saves it for 24 hours. When the limits stay unknown, or for the services below, uio assumes them from the provider's address and sign-in, and marks the window as assumed when it compacts. A line on stderr names the assumed limits when the server could not help. The assumption is a round figure for the service, not a fact about the model. Set `models."PROVIDER/MODEL".context_window` when the real window differs.

  | Service | Context window | Output ceiling |
  | --- | --- | --- |
  | ChatGPT sign-in | 272,000 | 128,000 |
  | `api.openai.com` | 272,000 | 16,384 |
  | `api.anthropic.com` | 400,000 | 32,000 |
  | Google's Gemini API | 1,048,576 | 65,536 |
  | Any other server, including OpenRouter and local ones | 65,536 | 4,096 |

  `limits.max_context_tokens` (272,000 by default) and `limits.max_output_tokens` still cap these values. The ChatGPT service ignores a lower output ceiling.
- **Offline prompts:** prompt preparation uses saved metadata offline and reads only the records of the models it uses, so a long saved list does not slow prompts down. `models`, `settings --all` and `settings get` of a model key read the whole list.

`--model` and `--effort` stick to the conversation, and so does `--set` for these settings ([how long a flag counts](configuration.md#how-long-a-flag-counts)). Settings provide defaults for new conversations; explicit flags change existing ones. Use the full provider prefix to avoid ambiguity. A short ID uses the current default provider. Empty effort selects the provider default. Supported levels are model-specific members of `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`; unsupported levels are errors.

Switching models or providers keeps history but drops incompatible reasoning and may lose cache reuse. Effort changes keep the request layout but can still affect provider caching. Refresh does not reprice historical runs. To change defaults:

```sh
uio settings set model openai/gpt-6-sol
uio settings set effort high
```

For local or hosted compatible servers, see [custom endpoints](custom-endpoints.md). For the starting model and effort of subagents, see [tools and subagents](tools-and-subagents.md).


[User documentation](README.md) | [Implementation](technical/providers-and-accounting.md)
