---
name: release
description: Publish or retry a uio release from this Mac with `make publish`. Use only when the user explicitly asks to release or retry a release; never tag or publish on your own initiative.
---
`make publish` does the work. `docs/technical/development.md#releases` describes it in full.

## Before

1. Find the last version with `git fetch --tags && git tag --sort=-creatordate | head`. For a release candidate, propose the next `-rc.N` of the version in progress, or `-rc.1` of the next patch version when the last tag is final. Confirm the version with the user, unless the user already named it. Use `X.Y.Z`; add `-rc.N` for a prerelease, which updates only the `uio-rc` formula of the tap and skips the upgrade fixture. A security fix gets a patch release.
2. Merge the work into `main` through pull requests. Then check out `main` and run `git pull --ff-only`.
3. If `buildinfo.Schema` changed since the previous release, check that the upgrade steps exist (the `schema-change` skill).

## Release

```sh
make publish VERSION=X.Y.Z
```

Afterwards check the release page for the archive, `SHA256SUMS`, `uio.rb` and the notes. Also check the commit in `RedKenrok/homebrew-tap`. For a final version, commit the new fixture in `testdata/upgrades` on a branch, and open a pull request.

## When it fails

- Before the release exists: nothing is on GitHub. Fix the cause, commit, push, and run the same command again.
- Only the tap update failed: run `make publish-tap VERSION=X.Y.Z`, and for a final version then `sh tools/upgrade-fixture.sh vX.Y.Z vX.Y.Z`.
- A prerelease is wrong: publish the next `-rc.N`.
- Never move a tag of a published final release that users may have installed. Release a new patch version instead.
