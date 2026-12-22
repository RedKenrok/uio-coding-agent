## Summary

Describe what changed and why.

## Checklist

- [ ] Every commit includes a `Signed-off-by: Name <email>` trailer matching the commit author (`git commit -s`), certifying the [Developer Certificate of Origin](https://developercertificate.org/) under `AGPL-3.0-or-later` (see [CONTRIBUTING.md](../CONTRIBUTING.md)).
- [ ] `gofmt -l .` produces no output.
- [ ] `go vet -tags sqlite_omit_load_extension ./...` passes.
- [ ] `golangci-lint run ./...` passes.
- [ ] `make test` passes.
- [ ] `go generate ./internal/app` was run if commands, flags or scalar settings changed.
- [ ] Relevant documentation in `docs/` was updated.
