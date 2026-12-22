# Release acceptance

The first public release is `v0.1.0`. Pushing a version tag runs the [release workflow](../technical/development.md#releases): it runs CI, publishes the archive, `SHA256SUMS` and `uio.rb` as a GitHub Release, checks the formula with Homebrew, updates the `RedKenrok/homebrew-tap` repository and opens a pull request with the version's upgrade fixture. Check each step from an account with repository access.

### 1. Prepare GitHub

- Set the `HOMEBREW_TAP_TOKEN` secret, which the [tap job](../technical/development.md#releases) needs.
- Confirm which versions will receive security fixes after alpha and update the [security policy](../../SECURITY.md).

**Accepted when:** the secret is set, and a security report can be filed privately from the repository page.

### 2. Run CI

Review the changes and push the source to `main` when explicitly authorised. The push runs `.github/workflows/ci.yml` on a `macos-26` runner: the test suite, race tests, vet, lint, the release smoke test, packaging, and `govulncheck` in a job of its own. Require every job to pass. This is also the first run of the sandbox attack tests on macOS 26. So far they ran only on macOS 27.2.1.

**Accepted when:** the reviewed source has a passing remote run.

### 3. Verify the published release candidate

The schema line starts at `store.FloorSchema` without alpha upgrade steps ([storage](../technical/storage.md)), so the first release's database is the oldest one that later versions upgrade.

Push `v0.1.0-rc.1` first. Check that:

- the prerelease holds one archive, `SHA256SUMS`, `uio.rb` and notes, and the tap is unchanged;
- the notes describe what uio is and what this first version does, and explain how to back up and remove databases below schema 32, and point to the archive without offering Homebrew;
- the archive passes `shasum -a 256 -c SHA256SUMS`, and `gh attestation verify` once the repository is public;
- `uio --version --verbose` from the archive reports the tag's version and commit, on macOS 26 as well as on the newest macOS.

Complete the clean-installation checks below on the candidate before publishing a final release.

### 4. Exercise the candidate on clean installations

Use real repositories and an appropriate account or API key. Confirm that help makes Bash's filesystem and network permissions clear, trust appears on the first tool-enabled message, and `--no-tools` executes nothing.

Run explain, diagnose, edit/test and redirected-summary tasks. Continue after changing directories and after a checkout that changes committed file content. Interrupt a running tool, then continue; verify recovery, clean redirected output, readable history and no surviving tracked helper processes. Try two parallel named conversations and a delegated investigation. All of this runs with the [shell sandbox](../permissions.md#shell-sandbox) on, its default; check that `uio doctor` reports it active and that the delegated investigation works inside it. Record task outcomes, corrections, wall time and reported token usage.

Verify browser sign-in, a token refresh and logout with an eligible ChatGPT account before the final release. Offline protocol tests do not establish that the live service works.

Also check that an unattended invocation never waits for the terminal and never uses another project's history, and that recovery keeps unrelated work in the acceptance fixtures and reports what it cannot resolve.

**Accepted when:** a clean installation completes the basic workflow and recovers an interrupted run without assistance. Record any failures as concrete fixes before declaring release acceptance complete.

### 5. Publish v0.1.0

Before tagging the final version, check that the release candidate database opens in the final build. The README and the guides already describe uio as released, so a release candidate needs no Homebrew route: its testers install from the archive.

Then push `v0.1.0`. Check that:

- the formula check passes, and the tap holds `Formula/uio.rb`;
- `brew install RedKenrok/tap/uio` installs the binary, documentation, licences and the Bash, zsh and fish completions;
- the fixture pull request adds the `v0.1.0` database as the first upgrade fixture, and `make test` passes on its branch;
- the [installation guide](../installation.md) works as written: install with Homebrew, install from an archive with the checksum check and the Gatekeeper step for a browser download, and remove uio again.

Also check the failure paths once: running the workflow by hand with the existing tag updates the tap again without a new build, and a tag on a commit that is not on `main` publishes nothing.

**Accepted when:** a new user can install the published release with Homebrew or from an archive, verify its checksum, run `uio --version --verbose` and `uio --help` without developer assistance, and remove it again by following the guide.

### 6. Work after the release

Stop committing directly to `main`. Work on a branch, run the local checks, and merge finished work, so that CI runs once per merge.
