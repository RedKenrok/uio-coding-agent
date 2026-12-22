# Contributing to uio

Thank you for your interest in contributing to uio.

## Licence and Developer Certificate of Origin (DCO)

uio is licensed under `AGPL-3.0-or-later` (see [LICENSE](LICENSE)). All contributions are accepted under the same licence.

Every commit in a pull request must include a `Signed-off-by` trailer matching the commit author name and email, certifying compliance with the [Developer Certificate of Origin 1.1](https://developercertificate.org/):

```text
Signed-off-by: Your Name <you@example.com>
```

Git adds this line automatically when you commit with `git commit -s`. By signing off a commit, you certify that you created the contribution or have the right to submit it under `AGPL-3.0-or-later`, and that you understand the contribution and commit metadata are public and redistributed with the project. The maintainer checks the trailers before merging. Pull requests with commits missing a matching `Signed-off-by` trailer are not merged.

## Build and test checks

CI runs only on `main`, so a pull request starts no checks. Run these checks locally before opening one:

```sh
gofmt -l .
go vet -tags sqlite_omit_load_extension ./...
golangci-lint run ./...
make test
```

Additional checks when relevant:

- After changing commands, flags or scalar settings, run `go generate ./internal/app` so shell completions, `man/uio.1` and generated reference tables stay in sync.
- After changing `.github/workflows/*.yml`, run `go run github.com/rhysd/actionlint/cmd/actionlint@latest .github/workflows/*.yml`.
- After changing dependencies, run `go run ./tools/notices` to update [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES).

## Code and documentation conventions

- Keep code identifiers, comments, messages and CLI help text in American English. Keep user, reference and technical documentation in British English. Contract values such as `cancelled` keep their established spelling.
- Explain why in comments rather than restating what the code does. Do not include change history, dates or author names in comments.
- Do not use em-dashes or en-dashes in code or documentation.
- Never write raw prompt text, tool output or credentials to logs or error messages outside the local store; pass diagnostic text through `textutil.Redact` or `textutil.RedactSecrets`.
- Update living documentation alongside behaviour changes: [docs/README.md](docs/README.md) for user guides, [docs/reference/README.md](docs/reference/README.md) for public contracts, and [docs/technical/README.md](docs/technical/README.md) for internals. Remove completed items from `docs/plans/`.
