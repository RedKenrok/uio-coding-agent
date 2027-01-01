# Custom endpoints

Add any OpenAI-compatible, Anthropic-compatible or Gemini-compatible local server or hosted gateway with one `uio settings set` command (provider records belong in user settings only; `.agents/uio.toml` cannot set `providers.*`):

```sh
uio settings set \
  providers.local.protocol openai-chat \
  providers.local.base_url http://localhost:11434/v1 \
  providers.local.api_key_env ''
uio models local
uio --model local/MODEL --tools=off "hello"
```

`uio` appends `/chat/completions`, `/responses`, `/messages`, `/models/{model}:streamGenerateContent` and `/models` to `base_url`, so `base_url` usually ends in `/v1` (including for Anthropic-compatible servers) or `/v1beta` for native Gemini endpoints. A server that exposes two APIs can be added twice under two names. Set `api_key_env` to an environment variable name for hosted gateways, or `''` to send no `Authorization` header. HTTP/HTTPS URLs may not contain credentials, queries or fragments.

## A server on a Unix socket

```sh
uio settings set \
  providers.fm.protocol openai-chat \
  providers.fm.base_url unix://~/run/fm.sock \
  providers.fm.api_key_env ''
uio models fm
```

Unix sockets work with all four protocols, default to API root `/v1` (override with `?path=/api/v1`), and keep traffic off the network. Socket paths may be at most 103 bytes.

## oiu on another Mac

uio finds an oiu server on the same Mac [automatically](providers-models.md#local-oiu-discovery). For [oiu](https://github.com/RedKenrok/oiu-mlx-daemon) on another Mac, set the HTTPS address and name the environment variable that holds its API key:

```sh
uio settings set \
  providers.remote.protocol openai-chat \
  providers.remote.base_url https://my-mac.example.ts.net:8443/v1 \
  providers.remote.api_key_env OIU_API_KEY \
  providers.remote.chat.cache_key standard
uio models remote
```

## Match the deployment

Configure protocol and model leaves in `~/.config/uio/config.toml` (inspect any leaf with `uio settings get providers.NAME.FIELD` or `uio settings get 'models."PROVIDER/MODEL".FIELD'`):

```toml
[providers.local]
protocol = 'openai-chat'
base_url = 'http://127.0.0.1:8080/v1'
api_key_env = ''
model_listing = 'standard'
[providers.local.chat]
output_token_field = 'max_tokens'   # or 'max_completion_tokens'
effort_parameter = 'disabled'       # or 'reasoning_effort', 'openrouter'
include_usage = true
cache_key = 'disabled'              # set 'standard' to send prompt_cache_key

[models."local/my-model"]
context_window = 32768
max_output_tokens = 4096
tool_support = 'unsupported'        # 'supported', 'unsupported' or 'unknown'
```

- **Inheriting model records:** set `extends = "openai/gpt-6-sol"` on a `[models."PROVIDER/MODEL"]` table to copy fields from a built-in or other configured model record and override only the fields that differ (cycles and unknown bases are refused).
- **Media and tools:** set `image_input = 'supported'`, `pdf_input = 'supported'` (with `chat.document_part = 'image_url'` for Gemini-style endpoints) and `tool_support = 'supported'` only for deployments that support them.
- **Structured output:** set `structured_output = 'native'` when the server enforces JSON Schema in its protocol field, or leave empty/`prompt` to validate in the message ([answers a script can parse](input-output.md#answers-a-script-can-parse)).
- **Replay and cache:** set `replay_fields` (such as `['reasoning_details']` for OpenRouter or `['extra_content']` for Gemini thought signatures) and `chat.unreported_cache = 'zero'` for Gemini-style usage reporting.
- **Usage reporting:** `chat.include_usage` defaults to `true`. Setting it to `false` allows unbudgeted primary runs with unknown totals and disables subagent delegation.

## Listed context limits

`uio models` reads `max_model_len` (vLLM, oMLX), `context_length` or `context_window` and optional `capabilities` (`vision`, `tools`, `reasoning`) from `/models` responses (`model_listing = 'standard'`, `'anthropic'`, `'gemini'`, `'openrouter'` or `'disabled'`). Servers like llama.cpp and Ollama do not report an active serving window, so configure it explicitly (configured values always win over listed values). Without it, uio assumes 65,536 tokens and 4,096 output tokens. A prompt reads the same list when you choose a model whose limits nothing states, so you do not have to run `uio models` first. A server that was started with less may refuse a long request or silently drop its start:

```sh
uio settings set 'models."local/MODEL".context_window' 32768
```

Failed requests report the HTTP status, error type/code and a redacted message (up to 240 bytes) on stderr and in `uio history --events`. Same-host permanent redirects (301/308) on model listings are followed; cross-host redirects are refused. See the [local deployment recipe](technical/performance/local-models.md) for verified Ollama and llama.cpp examples.

[User documentation](README.md) | [Implementation](technical/providers-and-accounting.md)
