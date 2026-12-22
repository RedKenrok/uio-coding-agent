# Correctness invariants

Several properties of `uio` must never drift across changes. Each invariant below names what must stay true and the command that verifies it.

- **Prompt prefix stability.** Every JSON body sent to a model provider goes through the shared encoder with `SetEscapeHTML(false)` and stable key ordering so prompt caches stay valid across turns and versions. Verified by `go test -tags sqlite_omit_load_extension ./internal/provider/...`.
- **Secret and credential redaction.** Provider API keys, OAuth tokens, URL credentials, and `.env` secrets must never appear in error messages, tool output, or diagnostics. Verified by `go test -tags sqlite_omit_load_extension ./internal/textutil/... ./internal/provider/...`.
- **Shell sandbox confinement.** Commands must stay inside the trusted project directory, respect hidden files (such as `.env`), and obey `sandbox.network`. Verified by `go test -tags sqlite_omit_load_extension ./internal/sandbox/...`.
- **Schema upgrade compatibility.** Existing SQLite conversation stores must migrate cleanly without losing history. Verified by `go test -tags sqlite_omit_load_extension ./internal/store/...` and `sh tools/upgrade-fixture.sh`.
- **Generated completions and reference tables.** Shell completions in `completions/` and generated tables in `docs/reference/` must match the command and settings registries. Verified by `go test -tags sqlite_omit_load_extension ./internal/app -run TestGeneratedFiles`.
