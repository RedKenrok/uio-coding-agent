# Model listing fixtures

Each file is the `/models` response of one self-hosted server, or of Google's Gemini API, used by `internal/models/listing/data_test.go` to check which fields uio reads as the deployed context window.

The two oMLX files are live captures from oMLX on localhost, taken with `GET /v1/models` on both APIs; the Anthropic-compatible request sent `x-api-key` and `anthropic-version`, and the server answered in the OpenAI listing shape. The other files follow each server's documented response shape, because those servers were not available when the files were written. Replace a file with a live capture when the server is available, and keep the test expectations in step.

| File | Server | Window field |
| --- | --- | --- |
| `omlx-openai.json` | oMLX, OpenAI-compatible API | `max_model_len`, 262144 for every model |
| `omlx-anthropic.json` | oMLX, Anthropic-compatible API, which answers in the OpenAI listing shape | `max_model_len` |
| `vllm.json` | vLLM | `max_model_len`, the window the server was started with |
| `llamacpp.json` | llama.cpp `llama-server` | none: `meta.n_ctx_train` is the trained window, not the deployed one |
| `ollama.json` | Ollama | none |
| `lmstudio.json` | LM Studio | none |
| `gemini.json` | Google's native `GET /v1beta/models`, three entries of a live capture, with `nextPageToken` set to test paging | `inputTokenLimit` and `outputTokenLimit` |
