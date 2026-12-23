# Release acceptance

`v0.1.0` is published as a GitHub Release and in the `RedKenrok/homebrew-tap` repository. `make publish` makes the next releases ([releases](../technical/development.md#releases)). Never move or delete a published final tag. Publish corrections as a new patch release.

## 1. Check the Homebrew installation

The release check installed and tested the formula from the local archive. Homebrew also accepts the published formula and downloads its archive with the right checksum. A real installation from the tap is still open. Follow the [installation guide](../installation.md) and check that:

- Homebrew installs the binary, the documentation, the licences and the Bash, zsh and fish completions;
- `brew test uio` passes, and `uio --version --verbose` reports `0.1.0`.

**Accepted when:** a new user can install uio with Homebrew, use it and remove it again by following the guide.

## 2. Work after the release

Stop committing directly to `main`. Work on a branch, run the local checks, and merge finished work.
