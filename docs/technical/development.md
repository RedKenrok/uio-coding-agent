# Development and releases

Run commands from a source checkout. Building requires macOS 26 or later on Apple silicon, with Go and clang. Release binaries are not signed with an Apple Developer ID.

## Implementation and builds

### Technology

- **Go**, pinned to a tested release in `go.mod`. The standard library covers HTTP, TLS, JSON, signals and processes.
- **SQLite through `github.com/mattn/go-sqlite3`** and `database/sql`, with hand-written SQL and no ORM. The bundled SQLite is used for tests, benchmarks and releases. The build tag `sqlite_omit_load_extension` is always set: `uio` never loads extensions, and the tag leaves out `dlopen`. The store uses `synchronous=FULL` ([storage](storage.md#initialisation-and-compatibility) explains why).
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

- Release builds and benchmarks always use the bundled SQLite. Timings from `make dev` are not representative, because SQLite is linked dynamically there.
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

The formula requires Apple silicon (`depends_on arch: :arm64`) and macOS 26 or later (`depends_on macos: :tahoe`). It installs the binary, docs, completions, `LICENSE` and `THIRD_PARTY_NOTICES`, and has an isolated offline workflow test. Outside a tap, `brew style` also reports rules for Homebrew's own code (Sorbet sigils, a class comment and the frozen string comment), which do not apply to tap formulas. After publishing the archives and formula to your own tap, users can install it with `brew tap YOUR_TAP`, `brew trust --formula YOUR_TAP/uio` and `brew install YOUR_TAP/uio`. Nothing in these commands publishes a release or changes git history.

To test a locally built archive, run `make release` and `make package` from the checkout. In `dist`, run `shasum -a 256 -c SHA256SUMS`. Follow the [archive installation steps](../installation.md#install-without-homebrew) with the archive in a fresh directory.

### Releases

A release is made on a Mac, with one command on a clean and pushed `main`:

```sh
make publish VERSION=0.2.0
```

There is no CI: every check runs on the Mac that makes the release. `tools/publish.sh` works in this order, so nothing reaches GitHub before every check has passed:

1. It checks the version, the branch, the working tree, the tag and the write access to GitHub. The version is `X.Y.Z`, or `X.Y.Z-rc.N` for a prerelease.
2. It runs `make check`: the linter, `go vet`, `make test`, the race tests and `govulncheck`.
3. It builds the release binary with the version and the full commit ID, checks that the binary reports both, and runs `make smoke` and `make package`.
4. It runs `brew audit --strict` on the formula. It then installs and tests a copy of the formula that points to the local archive. The copy is called `uio-release-check`, is not linked, and is removed again, so an installed uio stays as it is.
5. It writes the notes with `tools/release-notes.sh`, and creates the tag and the GitHub release together. The release holds the archive, `SHA256SUMS` and `uio.rb`.
6. `tools/publish-tap.sh` commits the formula to `RedKenrok/homebrew-tap`. A final version updates `uio` and `uio-rc`. A prerelease updates only `uio-rc`, which people install by choice. `uio-rc` never moves to an older version, so a patch release leaves testers of a later candidate alone.
7. For a final version, `tools/upgrade-fixture.sh` writes the version's database to `testdata/upgrades`. Commit that file.

After a failure in steps 1 to 5, fix the cause and run the same command again. If only the tap update failed, run `make publish-tap VERSION=X.Y.Z`. For a final version, then run `sh tools/upgrade-fixture.sh vX.Y.Z vX.Y.Z`. Never delete or move a published final tag. Publish corrections in a new patch release.

The notes list the commit subjects since the previous final tag (since the previous tag of any kind for a prerelease). When `buildinfo.Schema` changed, they start with an upgrade notice that says whether the previous release still opens the database, from `store.MinimumReader` through `tools/schemainfo`. The first release, without an earlier tag, gets a fixed introduction and the warning about alpha databases instead.

The release needs Homebrew, `jq`, `golangci-lint` and the GitHub CLI, signed in with write access to both repositories. The archive has no build attestation (a proof from GitHub of where a file was built).

Nothing proposes newer versions automatically, so check the modules in `go.mod` by hand before a release (`go list -m -u all`). Run `make vulnerabilities` by hand when there has been no release for a while. When `govulncheck` reports a vulnerability in code that uio calls, or Go publishes a security release of the toolchain or of a module in `go.mod`, update it and publish a patch release. A vulnerability in a module that uio links but never calls can wait for the next release.

### Verification

`make test` first runs `make test-scripts`, which checks the script for stacked pull requests on a throwaway repository. Then it builds `bin/uio-test` separately from `bin/uio` and runs permanent unit, compiled-binary e2e and process probes with bundled SQLite. Subprocess tests use temporary `UIO_DATA_DIR` values and fake providers or local recording endpoints. Tests cover routing, leases, trust, interruption, process supervision, replay, all four provider protocols, forks, maintenance, subagents and budgets. `go test -race -tags sqlite_omit_load_extension ./...` and `go vet -tags sqlite_omit_load_extension ./...` cover races and static checks. `make vulnerabilities` runs `govulncheck` (Go's check for known vulnerabilities in the code uio actually calls).

`make check` runs all of these. `make hooks` turns on the Git hook in `.githooks/pre-commit`, which runs `make lint`, `make vet` and `make test-unit` before each commit. The hook leaves out the e2e tests, because a slow hook invites people to skip it.

**Task evaluation suite.** `tools/eval` runs 16 self-contained tasks sequentially through the compiled `uio` binary (`--new --json` with `/dev/null` stdin unless a task pipes input), covering piped failure explanation, dirty-checkout bug fixes, schema-checked JSON output, continuation after compaction, shell and Go fixes, targeted edits, two tasks whose answer is in the part of a long output that uio cuts, two tasks that need the same slow report in several steps, a check that runs longer than a minute without output, and a second prompt that needs one fact from the long output of the first. Each task builds a local Git repository at a deterministic commit and checks the result, files changed outside the task's allowed set, steps, tokens, cost, elapsed time, re-reads before an edit, patches failing on a pasted line-number gutter, and commands that ran again with the same text after their output was cut. It counts the calls to `bash` with an edit (`edit_calls`, without calls to `bash_session`, whose scripts run one after another), those with another command after the edit (`edit_calls_with_more`), and the steps that ran such a command again without another edit first (`repeated_checks`), because the commands of one call start together and a check can read the old files. It also counts how often a file is read again after an edit (`rereads_after_edit`). `Edits` in `internal/tools/bash/bashcall` recognises an edit by the program that a command starts, or by output that goes to a file. For the tasks that check the text of the answer, the result says whether that answer was right (`answer_correct`), also when an extra file fails the task. When the setup or the compaction of a task fails, the result holds the message of uio. It also counts the calls to the tool `bash_session` (`Sessions`), and the scripts that reached the session through Bash (`Fallback`). Run `go run ./tools/eval -binary ./bin/uio -compare ./bin/uio-candidate -model MODEL` to compare two builds per model and list every task whose outcome changed. With `-compare-set KEY=VALUE`, the second arm uses other settings, by default with the same binary. `-history DIRECTORY` keeps the events of every conversation as `BUILD-MODEL-TASK.json`, so that a failed task can be read afterwards. These files hold whole prompts and outputs.

**Test hooks.** The e2e suites drive the real binary through hooks that only a build with the `uio_test` build tag contains (`internal/app/testhooks_on.go`, `internal/config/testhooks_on.go`). `make test` and the e2e package's own build add the tag to the uio binary that they test. The test files themselves have no build tag, because `go test` skips a file whose tag is missing without a message. Release targets never do, and `TestReleaseBuildHasNoTestHooks` in `tools/release` fails when a file of a release build names a `UIO_TEST_` variable or links the fake tool. Kill tests select one named crash boundary with `UIO_TEST_PAUSE` and a ready file with `UIO_TEST_READY`. `app.Main` reads them once at startup into a `core.PauseFunc` that the agent loop, the store, the HTTP transport, the fake provider and compaction receive as an explicit dependency. `UIO_TEST_MODEL` chooses the model above the settings files, which the e2e fixture sets to `fake/echo`. `UIO_TEST_REQUEST` names a file that receives each request the fake provider renders. `UIO_TEST_LIMITS` lowers the fixed internal bounds with comma-separated `name=value` pairs (`input_bytes`, `tool_output_store_bytes`, `tool_output_total_bytes`, `output_files_bytes`, `instructions_bytes`, `provider_response_bytes`) so tests reach them without large inputs or long waits. The tagged build also pairs `fake/echo` with the fake tool (`internal/tools/fake`), whose child the hidden `__fake_tool` command starts. Release builds keep the `fake/echo` provider itself, because the release smoke test, the Homebrew formula test and the benchmarks run a release binary through it without an API key; there it runs Bash like any other model. The optional local Chat endpoint test uses `UIO_LOCAL_CHAT_URL` and `UIO_LOCAL_CHAT_MODEL`; normal tests do not download models.

`testdata/upgrades` holds SQLite backups written by released binaries, each with its source revision. The released line starts at schema 32 (`store.FloorSchema`), and `v0.1.0` is the first fixture. `TestMigratedSchemaMatchesFreshSchema` upgrades each fixture and compares it with a database created from `schema.sql`, and `TestReleaseFixturesUpgradeAndContinue` continues it with the fake provider. `TestAlphaDatabaseIsRefusedWithoutChange` writes a database below the floor itself and checks that it is refused without a change. `sh tools/upgrade-fixture.sh TAG VERSION_LABEL` captures another earlier executable without changing the working checkout. Keep a fixture of every published version.

To change the schema: raise `buildinfo.Schema`, change `schema.sql`, and add a `migration` for the new version to `internal/store/migrations.go` that brings a database of the previous version to the same schema. The upgrade framework (`min_reader`, the disk space check, the backup copy and its expiry, the busy refusal) is in place before any step exists, so the first upgrade after a release only has to write and test its step instead of also building and proving the framework. Prefer an additive change. Set `RaisesReader` when the release before would misread the result, such as a renamed column; split such a change over two releases where that is practical. To rename a setting, add the old name to `renamedSettings` in `internal/config/layers.go` instead of only renaming the field. Provider capture provenance stays beside the sanitised fixtures in `testdata`; credentials and authorisation headers are excluded.

Measure dependency initialisation before accepting a new dependency. No CLI framework, ORM or provider SDK is used, and `internal/core` imports neither SQL nor concrete provider implementations.

## Documentation verification and archive contents

`make test` also checks relative Markdown links and GitHub heading fragments across the checkout, excluding `.git`, `dist`, `bin` and `temp`. Markdown examples inside code fences are not navigation links. The release tests package the real documentation tree and run the same check after extraction.

`TestDocumentationMatchesCode` in `internal/doccheck` compares the names inside inline code spans with the code, so `make test` fails when the documentation drifts. It checks the pages under `docs/` and every `README.md`, except `docs/feature_request.md`, which describes work that does not exist yet.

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
