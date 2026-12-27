`uio` is a coding agent CLI without a TUI, written in Go for macOS 26 and later on Apple silicon. Each invocation is a short-lived process; the conversation is stored in SQLite and follows the user's shell session.

These living documentation indexes describe the application:
- `docs/README.md`: user guides for available behaviour and workflows.
- `docs/reference/README.md`: exact commands, settings and JSON contracts.
- `docs/technical/README.md`: implementation, builds and measurement evidence.
- `docs/feature_request.md`: ideas and open questions that still need a design.
Update user guides for visible behaviour, reference pages for public contracts, and technical pages for internals.

Rules:
- Work on a branch from `origin/main` after `git fetch`, and open a pull request. Do not push to `main` unless explicitly asked. The maintainer merges. Sign off every commit with `git commit -s`. Use the `stacked-prs` skill when a pull request builds on another one, or has a conflict.
- When a change alters text that the model reads (the system prompt, the first message or a tool declaration), show the full new text and its size in bytes and estimated tokens in the pull request.
- Never write raw prompt text, tool output or credentials to logs or error messages outside the local store; always pass diagnostic text through `textutil.Redact` or `textutil.RedactSecrets`.
- Do not create a tag or publish a release unless explicitly asked. Releases follow `docs/technical/development.md#releases`.
- Releases are made on a Mac with `make publish`. GitHub runs no checks.
- After changing commands, flags or scalar settings, run `go generate ./internal/app` so completions, the manual page and generated reference tables stay in sync.
- After changing dependencies, run `go run ./tools/notices`.
- After every code change, run `gofmt -l .`, `go vet -tags sqlite_omit_load_extension ./...`, `golangci-lint run ./...` and `make test`. Fix what they report in code you touched before reporting the work as done, and state any remaining failures with their output.
