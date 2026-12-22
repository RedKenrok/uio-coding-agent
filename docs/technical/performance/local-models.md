# Local model deployment checks

Run `sh tools/local-model-test.sh` from the repository. The script manages the existing Podman VM, which runs the model servers, through its local API socket, leaves an already running VM running, and stops a VM it started. It removes its containers on success/failure and retains private synthetic artifacts under `temp/local-model-*`. It never executes generated tool commands or contacts a paid inference provider.

## Pinned deployments

Both deployments use Qwen3 0.6B Q4_K_M, distributed under Apache 2.0. The Ollama library manifest is pinned to `7df6b6e09427a769808717c0a93cadc4ae99ed4eb8bf5ca557c90846becea435`; its 522640096-byte GGUF layer is `7f4030143c1c477224c5434f8272c662a8b042079a0a584f0a27a1684fe2e1fa`. Both hashes are checked before inference. llama.cpp uses the same GGUF file and its embedded Jinja chat template.

Ollama 0.6.8's official Linux arm64 archive is pinned to `cd5849a12c20ab5e363f57a09ceabd2c388f1bd71391a1336033fd067da51788`. The script builds a CPU-only image from its binary and CPU libraries on the pinned llama.cpp image, avoiding GPU libraries that exceed the test VM's disk capacity. Model/template/licence manifests are retained. Ollama's model alias sets temperature zero and context 4096.

llama.cpp uses the [corrected source build](../../../tools/local-model-server/README.md), based on image `ghcr.io/ggml-org/llama.cpp@sha256:559ac229adefe0f7e2d4e32f5222f26927b6bb8ba44b9db08e2544afebf41984` and source commit `11fe02151f79c41d0d4af7da708755d73b9c0da6`. The original image fingerprint was `b11382-11fe02151`; the archive build's identity is its source/archive/patch evidence, not an inferred Git version. It runs with Jinja, reasoning off, temperature zero, seed one, context 4096, one slot and two threads. Each server runs separately with two CPUs and a 1600 MiB container limit on the 2 GiB VM. The larger 8192 context exceeded available Ollama memory and is not the verified recipe.

Sources: [Ollama release](https://github.com/ollama/ollama/releases/tag/v0.6.8), [Ollama Qwen3](https://ollama.com/library/qwen3:0.6b), [Qwen3 model card](https://huggingface.co/Qwen/Qwen3-0.6B), [llama.cpp Docker documentation](https://github.com/ggml-org/llama.cpp/blob/master/docs/docker.md).

## Verified protocol recipe

Use the printed loopback `/v1` URL and exact alias `uio-qwen3-0.6b`:

```toml
[providers.local]
protocol = 'openai-chat'
base_url = 'http://127.0.0.1:PORT/v1'
api_key_env = ''

[providers.local.chat]
effort_parameter = 'disabled'
parallel_tool_calls = true
include_usage = true

[models.'local/uio-qwen3-0.6b']
context_window = 4096
max_output_tokens = 512
efforts = []
tool_support = 'supported'
```

The synthetic prompt disables thinking with `/no_think`; llama.cpp also disables reasoning in its launch settings. Omitting `parallel_tool_calls` caused the llama.cpp two-call case to return one call; explicit true is part of this recipe.

Both deployments passed text streaming, one/two calls with validated arguments, full tool-result continuation, reported input/output usage, and cancellation after streaming began. Each run made six HTTP requests. Ollama omitted cache counters; llama.cpp reported cache reads. These observations establish this deployment recipe, not support for every server/model/template combination or summary fidelity.

Sanitised complete exchanges are in `testdata/openai-chat/local-ollama` and `local-llama` and replayed under one-byte fragmentation in ordinary tests. Cancelled streams remain in private run artifacts. The capture records body reads, which are not a count of model token fragments.

For controlled end-to-end comparisons, set `UIO_LOCAL_BENCH_BINARY` to the native release executable and `UIO_LOCAL_MEMORY_LAUNCHER` to the compiled `tools/bench-launcher/main.c` worker. The script measures three interleaved generic/recipe batches, checks request semantics and missing-usage refusal, and records separate CLI and server resources. See [performance findings](findings.md) for results and memory scope.

The published llama.cpp image closes successfully completed streams as cancelled while it advertises keep-alive. The corrected build fixes that server callback. With it, both deployments pass text, one and two tool calls, both continuations, usage and cancellation. uio never repeats a POST that may have arrived. See [performance findings](findings.md#llamacpp-connection-isolation-diagnostic) for the diagnosis.
