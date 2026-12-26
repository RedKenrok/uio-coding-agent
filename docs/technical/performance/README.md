# Performance evidence

Read [findings](findings.md) for the results and the decisions they led to, [workloads](workloads.md) to measure again, and [local models](local-models.md) for the checks against local model servers. The measurements do not establish general model quality or release performance guarantees.

## Metrics

The main metrics are completed coding tasks, recovery success, total wall-clock time, and token and cost usage. Startup is a secondary metric. It is the time from `execve(uio)` to the first byte of the model request, in two parts:

- **Local preparation**: argument parsing, shell identity, database open, conversation and lease, history load and request build.
- **Connection setup**: DNS, TCP and TLS. This usually takes far longer than local preparation. Each invocation opens its own connection.

These rules protect startup:

- Nothing initialises globally. `--version` does not open SQLite, and `list` does not create an HTTP client.
- A prompt does not scan the repository, list conversations or load tool output that the request does not need.
- Automatic cleanup runs after the answer, never before the request.
- Every dependency that runs initialisation code has its startup cost measured before it is accepted.

## Tools

| Command | What it measures |
| --- | --- |
| `uio -v` | Stage timings of one prompt |
| `make startup-bench` | Startup with the fake provider for a fresh conversation, one turn and 100 turns ([baseline](findings.md#fake-provider-baseline-on-the-chat-path)) |
| `make performance-bench` | The release binary with all four protocols over loopback HTTPS, up to 1,000 turns |
| `tools/bench` | One chosen [workload](workloads.md), or two binaries against each other with `--compare` |
| `make profile-darwin-arm64` | A build that writes CPU profiles and execution traces ([whole-process profile](workloads.md#whole-process-profile)) |
| `sh tools/performance-native.sh` | uio on [delayed storage](findings.md#native-delayed-filesystem) |
| `go run ./tools/tokencount` | Tokens that each [Bash output transform](findings.md#bash-output-transforms) saves |
| `go run ./tools/cachecost` | The cost of a conversation under several [prompt cache lifetimes](findings.md#prompt-cache-lifetimes) |
| `go run ./tools/eval` | Results of [fourteen tasks](../development.md#verification) with one or two binaries, or with two choices of settings |

### tools/bench

`tools/bench` accepts `--binary`, `--compare`, `--protocol`, `--turns`, `--warmups`, `--samples` and `--out`. Compared binaries take turns against the same seed. `--protocol doctor --turns 0,empty` measures `uio doctor` without storage or network. The seed is made with real CLI turns, and its SQLite integrity is checked. Samples use their own home, config, working and data directories.

Results go to `temp/performance/run-*`, which Git ignores: a manifest, the raw samples, storage sizes and summaries. Quantiles use the ordinary median and nearest-rank p95. Failures and warmups stay in the raw samples. `wait_maxrss_bytes` can include memory that the launcher held before exec, so use `self_maxrss_bytes` for the memory of uio itself. `--verbose` records DNS, connection, TLS and response times of each attempt.

### tools/tokencount

`sh tools/tokencount/capture.sh` records the output corpus from the repository root. `go run ./tools/tokencount` prints the bytes, `o200k_base` tokens and Claude tokens of each fixture, and the saving of each transform. To try a new transform, add it to `candidates` in `tools/tokencount/candidates.go`. Claude counts use Anthropic's free `count_tokens` endpoint with `ANTHROPIC_API_KEY` from the environment or `.env`. `tools/tokencount/testdata/claude-counts.json` caches them, so only changed texts need a request. `-claude-model ''` skips them.

### tools/cachecost

`go run ./tools/cachecost` uses a simulated cache and the built-in model prices. It prints the input cost at each pause before a prompt, and the pause from which each policy is cheaper than the default. `go run ./tools/cachecost probe` replays recorded live checks from `tools/cachecost/testdata/probe` without a key. `-record` sends them to the providers again with the keys from `.env`, which costs money. A recording keeps each answer, and a SHA-256 hash of each request, so a replay refuses a request that differs. Response IDs and signatures in the committed recordings are placeholders. Replace them again after a new recording.

[Technical index](../README.md) | [User documentation](../../README.md)
