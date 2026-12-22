---
name: release
description: Cut, follow or retry a uio release by pushing a version tag. Use only when the user explicitly asks to release, tag or retry a release; never tag or publish on your own initiative.
---
The release workflow `.github/workflows/release.yml` does the work. `docs/technical/development.md#releases` describes it in full.

## Before the tag

1. Confirm the version with the user. Use `vMAJOR.MINOR.PATCH`; add `-rc.N` for a prerelease, which skips the tap and the upgrade fixture. A security fix gets a patch release.
2. Check that `main` is clean and pushed (`git status`, `git fetch`, `git status -sb`), and that CI passed on its last commit: `gh run list --branch main --workflow ci.yml --limit 1`.
3. Dry run the packaging locally, so a packaging error does not cost a tag:

   ```sh
   make release VERSION=X.Y.Z
   make smoke UIO_BINARY=dist/uio-darwin-arm64
   make package VERSION=X.Y.Z
   (cd dist && shasum -a 256 -c SHA256SUMS)
   ```

4. If `buildinfo.Schema` changed since the previous release, check that the upgrade steps exist (the `schema-change` skill).

## Release

```sh
git tag vX.Y.Z main
git push origin vX.Y.Z
gh run watch "$(gh run list --workflow Release --limit 1 --json databaseId --jq '.[0].databaseId')"
```

Afterwards check the release page for the archive, `SHA256SUMS`, `uio.rb` and the notes. For a final version, also check the commit in `RedKenrok/homebrew-tap` and the pull request that adds the upgrade fixture. CI runs only on `main`, so run `make test` on that branch before merging.

## When a job fails

- Only the formula check, the tap update or the fixture failed: fix the cause, then run `gh workflow run release.yml -f tag=vX.Y.Z`. This repeats those three jobs from the published release without a new build.
- The build, CI or the publish step failed, or the release is wrong: ask the user before deleting anything. Then run `gh release delete vX.Y.Z --cleanup-tag` (when a release exists) or `git push origin :refs/tags/vX.Y.Z`, and `git tag -d vX.Y.Z`. Fix the cause on `main`, and tag again.
- Never move a tag of a published final release that users may have installed. Release a new patch version instead.
