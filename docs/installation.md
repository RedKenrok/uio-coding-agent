# Installation

Install uio with Homebrew, from a release archive or from source. Then continue with [getting started](getting-started.md).

## Supported systems

uio needs **macOS 26 Tahoe or later on Apple silicon** (an M-series Mac). The [shell sandbox](permissions.md#shell-sandbox) uses the sandbox that is built into macOS. `uio doctor` checks your system.

Older macOS versions, Intel Macs, Linux and Windows are not supported.

## Install with Homebrew

```sh
brew tap RedKenrok/tap
brew trust --formula RedKenrok/tap/uio
brew install RedKenrok/tap/uio
```

Homebrew only loads formulae from a third-party tap (an extra repository of install recipes) after you trust them. `brew trust --formula` trusts only `uio`, not the whole tap.

Homebrew installs the binary, the documentation and the completions for Bash, zsh and fish. `brew upgrade uio` installs a new version. The first command after an upgrade can [upgrade the database](data-and-recovery.md#upgrades).

### Release candidates

Homebrew can also install release candidates (test versions that come before a release). They have their own formula, `uio-rc`, so `uio` never installs one. Both formulae install the same program, so remove `uio` first:

```sh
brew uninstall uio
brew tap RedKenrok/tap
brew trust --formula RedKenrok/tap/uio-rc
brew install RedKenrok/tap/uio-rc
```

`brew upgrade uio-rc` installs the next candidate, or the final release when that is newer. Your conversations and settings stay when you change formula. A candidate can [upgrade the database](data-and-recovery.md#upgrades), and an older version may not open it after that. To go back, run `brew uninstall uio-rc` and install `uio` again.

## Install without Homebrew

1. Start in an empty directory. Download the archive from the [releases page](https://github.com/RedKenrok/uio-coding-agent/releases), together with `SHA256SUMS`. The archive name ends in `darwin-arm64`.
2. Check the download with `shasum -a 256 -c --ignore-missing SHA256SUMS`. Check that the line for your archive ends in `OK`. Stop if it is missing or fails. The check finds a damaged download; it does not prove who made the file, so download from the releases page only.3. Extract it into a new folder and copy `uio` to a folder on your `PATH`, such as `~/.local/bin`:

   ```sh
   mkdir uio-release && tar -xzf uio-*.tar.gz -C uio-release
   mkdir -p "$HOME/.local/bin"
   cp uio-release/uio ~/.local/bin/
   export PATH="$HOME/.local/bin:$PATH"
   command -v uio
   uio --version --verbose
   ```

4. Check that `command -v uio` shows the file you copied. Add the export line to your shell startup file if needed in new terminals. For fish, use `fish_add_path ~/.local/bin` instead.
5. Optionally turn on [completions](#enable-completions).

The binary is not signed with an Apple Developer ID. If macOS says that it cannot check `uio` for malicious software, remove the download mark that the browser added, and run it again:

```sh
xattr -d com.apple.quarantine ~/.local/bin/uio
```

You can also allow it once in System Settings, under Privacy & Security, with "Open Anyway".

The archive also holds `LICENSE`, uio's own licence, and `THIRD_PARTY_NOTICES`, the licences of the libraries built into uio.

## Build from source

Building needs a source checkout, clang and the Go version in `go.mod`. Follow the [build steps](technical/development.md#build-targets).

## Check the installation

```sh
uio --version --verbose
uio doctor
```

`uio doctor` checks your system, the sandbox, your settings and your sign-in, and tells you what to fix.

## Enable completions

Add shell integration to your profile for completions and the `uio_prompt` status helper:

```sh
eval "$(uio init zsh)"      # ~/.zshrc
eval "$(uio init bash)"     # ~/.bashrc
uio init fish | source      # ~/.config/fish/config.fish
```

Static files also live in `completions/` of the archive. Completions stay offline and read local state only.

## Remove uio

1. Run `uio doctor` and note the actual data and settings folders. They can differ from the defaults below. If you signed in with ChatGPT, sign out first, so OpenAI revokes the sign-in: `uio logout chatgpt`.
2. Remove the program: `brew uninstall uio`, or delete the `uio` file you copied and the completion files you installed.
3. [Back up](data-and-recovery.md#backups-and-restore) anything you need before deleting data. Delete the data folder. It holds the conversations, `chatgpt-host.json` and, when uio could not use the login Keychain, `credentials.json`: `~/Library/Application Support/uio`, or the folder `UIO_DATA_DIR` names. Delete `~/Library/Caches/uio` too, which holds only links to the data folder.
4. Delete the settings folder `~/.config/uio`, which holds your settings and global skills.

Project files in `.agents/`, such as `.agents/uio.toml` and project skills, stay in each repository, because they belong to the project.


[User documentation](README.md) | [Implementation](technical/development.md)
