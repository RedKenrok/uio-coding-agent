# Tools

Helper programs and verification scripts used during development, testing, and releases. None of these are compiled into the `uio` binary.

- `bench/`, `bench-launcher/`: end-to-end startup and turn latency benchmarks (`make bench`, `make startup-bench`, `make performance-bench`).
- `cachecost/`: cost model for prompt cache lifetimes.
- `delayfs/`, `fs-control/`: filesystem helpers for deterministic concurrency and latency tests.
- `eval/`: reproducible task evaluation suite (`go run ./tools/eval`) that runs 16 tasks sequentially against one or two `uio` binaries and compares pass rates, token usage, cost, unexpected file edits, file re-reads, and gutter patch failures.
- `local-model/`, `local-model-server/`, `local-model-test.sh`: local OpenAI-compatible test harness for exercising `uio` against local model servers such as `oiu`.
- `notices/`: regenerates `THIRD_PARTY_NOTICES` from `go.mod` (`go run ./tools/notices`).
- `publish.sh`, `publish-tap.sh`: check, build and publish a release (`make publish`), and update the Homebrew tap (`make publish-tap`).
- `release/`, `release-notes.sh`, `notarize.sh`: release packaging, changelog generation, and macOS notarization.
- `schemainfo/`, `upgrade-fixture.sh`: SQLite schema inspection and upgrade fixture checks.
- `smoke.sh`: black-box smoke test against a compiled `uio` binary (`make smoke`).
- `tokencount/`: token counting utility for prompt and compaction measurements.
- `write-trace/`: library that counts what a process writes to disk, for `bench --write-trace`.
