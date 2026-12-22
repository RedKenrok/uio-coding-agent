# Development and releases

Run commands from a source checkout. Building requires macOS 26 or later on Apple silicon, with Go and clang. Release binaries are not signed with an Apple Developer ID.

## Implementation and builds

### Technology

- **Go**, pinned to a tested release in `go.mod`. The standard library covers HTTP, TLS, JSON, signals and processes.
- **SQLite through `github.com/mattn/go-sqlite3`** and `database/sql`, with hand-written SQL and no ORM. The bundled SQLite is used for tests, CI, benchmarks and releases. The build tag `sqlite_omit_load_extension` is always set: `uio` never loads extensions, and the tag leaves out `dlopen`. The store uses `synchronous=FULL` ([storage](storage.md#initialisation-and-compatibility) explains why).
- **Image scaling through `golang.org/x/image`**, from the Go project: `x/image/draw` for the `CatmullRom` filter that [shrinks images](storage.md#images), and `x/image/webp` to decode WebP, which the standard library cannot. The standard library reads PNG, JPEG and GIF and writes PNG and JPEG.
- **Process inspection through `golang.org/x/sys/unix`**, never `ps`. The [architecture page](architecture.md#process-inspection) lists the calls. A process identity is boot ID, PID and kernel start time. Executable names detect shells but are not part of the routing key.
- **Providers over raw HTTPS with SSE**, no SDKs, because `uio` stores and replays exact request segments. Model IDs and protocol details are verified against current official documentation and captured fixtures when each adapter is built, then pinned in a capability record. Nothing depends on a model name remembered from training data.
- **JSON:** `encoding/json`, with `json.RawMessage` for stored replay segments. Everything that reaches a provider goes through one shared encoder helper with `SetEscapeHTML(false)`. The default escapes `<`, `>` and `&`, and a mix of escaped and unescaped output across code paths or versions would silently change the request prefix.
- **Signals:** `signal.NotifyContext` for `SIGINT`, `SIGTERM` and `SIGHUP`. Its context is passed into every HTTP request and tool run, so Ctrl+C cancels whatever is in progress.
- **Tool processes:** a short-lived supervisor per tool call, which is the same binary started in an internal mode ([tool supervision](tools-and-supervision.md)). The supervisor is started with `SysProcAttr{Setpgid: true}` so it leads a new process group; `bash -c` runs inside that group; `unix.Kill(-pgid, ...)` stops the whole group. One shared writer for stdout and stderr gives a single merged stream in write order.
- **CLI parsing:** a small hand-written parser for the grammar in [command grammar](../reference/commands.md) (exact subcommand words, one quoted prompt or everything after `--`, strict arity). No CLI framework. The flags live in `internal/cli`; the commands that accept them, their help, agent policy and handlers live in one table in `internal/app/table.go`.
- **UUIDs:** `github.com/google/uuid` (`uuid.NewRandom`) for the ChatGPT host ID, which OpenAI accepts as a UUID URN.
- **Configuration:** TOML through `github.com/pelletier/go-toml/v2`, chosen after measuring startup cost. Skill frontmatter uses `go.yaml.in/yaml/v3` at its pinned version, accepted after isolated startup and size measurements. `github.com/creack/pty` is used only in tests for controlling-terminal scenarios.

### Generated files

The shell completions in `completions/`, the manual page in `man/uio.1`, and the generated sections in [commands](../reference/commands.md#command-list) and [settings](../reference/settings.md#built-in-scalar-and-limit-defaults) are generated from the command table, the embedded help files in `internal/app/help/`, the flag list and the settings registry. After changing any of them, run:

```sh
go generate ./internal/app
```

This runs `TestGeneratedFiles` in `internal/app` with `-update`, which rewrites the completion files and replaces each generated section from its heading to the next heading. Without `-update` the same test fails when a committed file differs, so `make test` catches drift. Edit the table or registry, not the generated text.

### Build targets

For a local build, install the Go version in `go.mod` and clang. Run `go build -tags sqlite_omit_load_extension -o bin/uio ./cmd/uio` from the checkout. This uses the bundled SQLite. Then [check the installation](../installation.md#check-the-installation).

cgo is required for SQLite, so uio is built on a Mac with the system clang. `darwin/arm64` is the only target. A release build passes `-mmacosx-version-min=26.0` to clang, so the binary records macOS 26 as the oldest system it runs on.

Development build (`make dev`), linked against the SQLite that ships with macOS so the amalgamation is never compiled:

```bash
go build -tags "libsqlite3 sqlite_omit_load_extension" -o bin/uio ./cmd/uio
```

Rules for the development shortcut:

- Release builds, CI and benchmarks always use the bundled SQLite. Timings from `make dev` are not representative, because SQLite is linked dynamically there.
- Use only SQLite features older than the macOS system version. The schema needs WAL, partial indexes, triggers, `AUTOINCREMENT` and incremental vacuum, all many years old. CI runs the bundled SQLite and catches anything newer.
- `uio --version --verbose` prints the linked SQLite version. If Homebrew's SQLite is installed, the driver's cgo flags may link it instead of the system copy; either is fine for development.

The Go build cache keeps both variants separately, so switching between `make dev` and `make release` costs nothing after the first build. The Makefile implements `dev`, `test`, `lint`, `release`, `bench`, `startup-bench`, `performance-bench`, `smoke`, `package` and `sign-release`. `make release` builds `dist/uio-darwin-arm64`. Release builds carry version and source-revision metadata; tracked uncommitted changes add `-dirty`.

### Packaging

Go is pinned in `go.mod`. Packaging uses Go's standard library.

```sh
make test
make release
make smoke UIO_BINARY=dist/uio-darwin-arm64
make package
```

`make package` puts the release binary in one archive, `uio-VERSION-darwin-arm64.tar.gz`, and writes `dist/SHA256SUMS`. The archive has deterministic metadata and includes `LICENSE`, `THIRD_PARTY_NOTICES`, docs and completions. `THIRD_PARTY_NOTICES` holds the licence of the Go toolchain and of every module that `go list -deps` finds in the release build, with its build tags. `go run ./tools/notices` writes it, and `TestNoticesAreCurrent` fails when a dependency changed without it. Rebuild with the exact intended version before packaging; the linker records that version and the source revision for diagnostics. Uncommitted changes are not identified by the revision alone.

`make package` also writes the Homebrew formula `dist/uio.rb`. `RELEASE_BASE_URL` defaults to the GitHub release of the version, `https://github.com/RedKenrok/uio-coding-agent/releases/download/vVERSION`; set it to package for another host:

```sh
make package VERSION=0.1.0
ruby -c dist/uio.rb
brew style dist/uio.rb
```

The formula requires Apple silicon (`depends_on arch: :arm64`) and macOS 26 or later (`depends_on macos: :tahoe`). It installs the binary, docs, completions, `LICENSE` and `THIRD_PARTY_NOTICES`, and has an isolated offline workflow test. Outside a tap, `brew style` also reports rules for Homebrew's own code (Sorbet sigils, a class comment and the frozen string comment), which do not apply to tap formulas. After publishing the archives and formula to your own tap, users can install it with `brew install YOUR_TAP/uio`. Nothing in these commands publishes a release or changes git history.

To test a locally built archive, run `make release` and `make package` from the checkout. In `dist`, run `shasum -a 256 -c SHA256SUMS`. Follow the [archive installation steps](../installation.md#install-without-homebrew) with the archive in a fresh directory.

### Releases

Releases come from `.github/workflows/release.yml`. To cut one, tag a commit on `main` and push the tag:

```sh
git tag v0.2.0
git push origin v0.2.0
```

The workflow checks that the tag is a version (`vMAJOR.MINOR.PATCH`, with an optional `-SUFFIX` for a prerelease) and that the commit is on `main`. It then runs `ci.yml` through its `workflow_call` trigger with the version, so the release binary passes the checks and records the version. CI embeds the full commit ID and checks it and the version. The publish job takes the tested binary, runs `make package`, and writes the notes with `tools/release-notes.sh`. The notes list the commit subjects since the previous final tag (since the previous tag of any kind for a prerelease). When `buildinfo.Schema` changed, they start with an upgrade notice that says whether the previous release still opens the database, from `store.MinimumReader` through `tools/schemainfo`. The first release, without an earlier tag, gets a fixed introduction and the warning about alpha databases instead. `gh release create --verify-tag` publishes the archive, `SHA256SUMS` and `uio.rb`, as a prerelease when the version has a suffix. On a public repository, `actions/attest-build-provenance` also records which workflow and commit built the archive.

After publishing, a macOS runner installs `uio.rb` from a local tap made with `brew tap-new`, and runs `brew audit --strict`, `brew install`, `brew test` and `uio --version`, so the check uses exactly the published archive. For a final version, the tap job then commits the formula to `RedKenrok/homebrew-tap` as `Formula/uio.rb`, and the fixture job runs `tools/upgrade-fixture.sh` and opens a pull request that adds the version's database to `testdata/upgrades`. CI runs only on `main`, so run `make test` on that branch before merging it. The formula and tap jobs need a public repository, because Homebrew downloads the archive without credentials.

The tap job needs the `HOMEBREW_TAP_TOKEN` secret: a fine-grained token with write access to the contents of `RedKenrok/homebrew-tap` only. No other job gets it, and the repository needs no other secret.

When only the formula check, the tap update or the fixture failed, run the workflow by hand (`workflow_dispatch`) with the tag; it repeats those three jobs from the published `uio.rb` without a new build. The tap job keeps a newer installed formula when retrying an older release. If publication failed, check whether a release exists before retrying. If nothing was published, fix the cause on main and confirm the tag recovery steps with the maintainer. Never delete or move a published final tag. Publish corrections in a new patch release.

Every action in the workflows is pinned to a full commit SHA with its version in a comment, because a tag such as `v4` can be moved to other code, and the release workflow can write to the repository and the tap. Nothing proposes newer versions automatically, so check the actions and the modules in `go.mod` by hand before a release (`go list -m -u all`). The `vulnerabilities` job runs on every push to `main` and in the release workflow, where a vulnerability stops the release. No run is scheduled, so run `govulncheck` by hand when `main` has not changed for a while. When `govulncheck` reports one in code that uio calls, or Go publishes a security release of the toolchain or of a module in `go.mod`, update it and tag a patch release. A vulnerability in a module that uio links but never calls can wait for the next release.

```sh
go run github.com/rhysd/actionlint/cmd/actionlint@latest .github/workflows/*.yml
```

checks both workflows, including their shell steps, before a change is pushed. GitHub runs shell steps with `pipefail`, so a step does not end a pipe with `grep -q`: it can stop the command before it early, which then counts as a failure of the pipe.

### Verification

`make test` builds `bin/uio-test` separately from `bin/uio` and runs permanent unit, compiled-binary e2e and process probes with bundled SQLite. Subprocess tests use temporary `UIO_DATA_DIR` values and fake providers or local recording endpoints. Tests cover routing, leases, trust, interruption, process supervision, replay, all four provider protocols, forks, maintenance, subagents and budgets. `go test -race -tags sqlite_omit_load_extension ./...` and `go vet -tags sqlite_omit_load_extension ./...` cover races and static checks. CI's `vulnerabilities` job runs `govulncheck` (Go's check for known vulnerabilities in the code uio actually calls) on its own, so a newly published vulnerability is not mistaken for a failed test; run it locally with `go run golang.org/x/vuln/cmd/govulncheck@latest -tags sqlite_omit_load_extension ./...`.

`.github/workflows/ci.yml` makes the same checks in every run, on a `macos-26` runner with Apple silicon: `make test`, lint, the format check, vet, race tests, the version check, the smoke test and the packaging of an unsigned candidate. It runs on a push to `main`, for a release (`workflow_call`) and by hand (`workflow_dispatch`). A new push cancels the older run. Other branches and pull requests run nothing, so run the [local checks](../../CONTRIBUTING.md#build-and-test-checks) before merging them.

**Task evaluation suite.** `tools/eval` runs 10 self-contained tasks sequentially through the compiled `uio` binary (`--new --json` with `/dev/null` stdin unless a task pipes input), covering piped failure explanation, dirty-checkout bug fixes, schema-checked JSON output, continuation after compaction, shell and Go fixes, and targeted edits. Each task builds a local Git repository at a deterministic commit and checks the result, files changed outside the task's allowed set, steps, tokens, cost, elapsed time, re-reads before an edit and patches failing on a pasted line-number gutter. Run `go run ./tools/eval -binary ./bin/uio -compare ./bin/uio-candidate -model MODEL` to compare two builds per model and list every task whose outcome changed.

**Test hooks.** The e2e suites drive the real binary through hooks that only a build with the `uio_test` build tag contains (`internal/app/testhooks_on.go`, `internal/config/testhooks_on.go`). `make test` and the e2e package's own build add the tag; release targets never do, and `TestReleaseBuildHasNoTestHooks` in `tools/release` fails when a file of a release build names a `UIO_TEST_` variable or links the fake tool. Kill tests select one named crash boundary with `UIO_TEST_PAUSE` and a ready file with `UIO_TEST_READY`. `app.Main` reads them once at startup into a `core.PauseFunc` that the agent loop, the store, the HTTP transport, the fake provider and compaction receive as an explicit dependency. `UIO_TEST_MODEL` chooses the model above the settings files, which the e2e fixture sets to `fake/echo`. `UIO_TEST_REQUEST` names a file that receives each request the fake provider renders. `UIO_TEST_LIMITS` lowers the fixed internal bounds with comma-separated `name=value` pairs (`input_bytes`, `tool_output_store_bytes`, `tool_output_total_bytes`, `instructions_bytes`, `provider_response_bytes`) so tests reach them without large inputs or long waits. The tagged build also pairs `fake/echo` with the fake tool (`internal/tools/fake`), whose child the hidden `__fake_tool` command starts. Release builds keep the `fake/echo` provider itself, because the release smoke test, the Homebrew formula test and the benchmarks run a release binary through it without an API key; there it runs Bash like any other model. The optional local Chat endpoint test uses `UIO_LOCAL_CHAT_URL` and `UIO_LOCAL_CHAT_MODEL`; normal tests do not download models.

`testdata/upgrades` holds SQLite backups written by released binaries, each with its source revision. The released line starts at schema 32 (`store.FloorSchema`), so the folder is empty until the first release adds its database. `TestMigratedSchemaMatchesFreshSchema` upgrades each fixture and compares it with a database created from `schema.sql`, and `TestReleaseFixturesUpgradeAndContinue` continues it with the fake provider. `TestAlphaDatabaseIsRefusedWithoutChange` writes a database below the floor itself and checks that it is refused without a change. `sh tools/upgrade-fixture.sh TAG VERSION_LABEL` captures another earlier executable without changing the working checkout. Keep a fixture of every published version.

To change the schema: raise `buildinfo.Schema`, change `schema.sql`, and add a `migration` for the new version to `internal/store/migrations.go` that brings a database of the previous version to the same schema. The upgrade framework (`min_reader`, the disk space check, the backup copy and its expiry, the busy refusal) is in place before any step exists, so the first upgrade after a release only has to write and test its step instead of also building and proving the framework. Prefer an additive change. Set `RaisesReader` when the release before would misread the result, such as a renamed column; split such a change over two releases where that is practical. To rename a setting, add the old name to `renamedSettings` in `internal/config/layers.go` instead of only renaming the field. Provider capture provenance stays beside the sanitised fixtures in `testdata`; credentials and authorisation headers are excluded.

Measure dependency initialisation before accepting a new dependency. No CLI framework, ORM or provider SDK is used, and `internal/core` imports neither SQL nor concrete provider implementations.

## Documentation verification and archive contents

`make test` also checks relative Markdown links and GitHub heading fragments across the checkout, excluding `.git`, `dist`, `bin` and `temp`. Markdown examples inside code fences are not navigation links. The release tests package the real documentation tree and run the same check after extraction.

`TestDocumentationMatchesCode` in `internal/doccheck` compares the names inside inline code spans with the code, so `make test` fails when the documentation drifts. It checks the pages under `docs/` and every `README.md`, except plans and `docs/feature_request.md`, which describe work that does not exist yet.

- A database schema, tool schema or renderer version stated in prose must equal the constant in `internal/buildinfo`.
- A package-qualified Go name such as `core.Loop.Run` must exist. The test parses the module with `go/parser`, so it needs no build or network. A method of a package's main type may drop the type, as in `store.Usage` for `store.Store.Usage`. Packages outside the module, such as `json`, are not checked.
- A Go file name, a type and member pair such as `Footer.Line`, or an unexported name such as `makePlan` must exist in some package of the module.
- A path that starts with `internal/`, `e2e/`, `tools/`, `cmd/`, `completions/` or `testdata/` must exist.
- A setting key must be in the settings registry. Upper-case segments such as `NAME` and `*` stand for any segment.
- A `uio` command line must use a command from the generated command list and flags from `cli.Flags`.
- No page may define two headings with the same base GitHub fragment slug.
- Every concrete `uio settings set` example in inline code or fenced shell blocks must pass `config.EncodeValues` and `config.EditMany` validation.

`docs/technical/performance/findings.md` records measurements of the code as it was, so the identifier and path checks skip it. Its version statements are still checked. A short exception list in the test covers JSON Schema keywords that look like Go names and one deliberately refused prompt example.

Archives retain all Markdown under `docs/`, including performance evidence, because the contributor index links to it. Linked local evidence, fixture READMEs and assets are included transitively so an extracted archive has the same navigation. This wider inclusion keeps the full contributor path usable. Private `temp/` measurement artifacts are described as paths rather than included in releases.

[Technical index](README.md) | [User documentation](../README.md)
