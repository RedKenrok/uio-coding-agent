# Permissions

Bash commands run inside the [shell sandbox](#shell-sandbox) by default: they can change the project, cannot read the rest of your home directory, and have no network access unless you allow it. Provider API keys (`api_key_env`) are never passed to commands, with or without the sandbox.

```sh
uio trust list
uio trust remove /absolute/path/to/project
uio --tools=off "explain this code"
```

The first prompt with tools in an untrusted directory asks on `/dev/tty` to trust the directory and its descendants. If the folder is not a Git root, the prompt warns how many nested Git repositories sit below it. The prompt lists each instruction file with its estimated tokens (or `none`), and each skill with its path and estimated tokens, below a heading with their number and total tokens. The total is left out when a skill cannot be read or is over 1 MiB. Any `.agents/uio.toml` file requires its own confirmation, even with `--tools=off`, and asks again whenever its content changes. Declining or having no terminal exits 6; pass `--trust` in scripts when you choose to trust upfront. Trust uses resolved paths; `uio trust remove DIR` also revokes project settings trust below `DIR`.

With `sandbox.enabled = false`, the first tool-enabled run prints a one-time warning on stderr and commands run with your OS permissions. An agent can never grant trust; see [invocation constraints](reference/commands.md#invocation-constraints) and [undo](data-and-recovery.md#undo-the-file-changes-of-a-run).

## Shell sandbox

```sh
uio --network "update dependencies"               # allowlisted registries via proxy
uio --network=on "reach an arbitrary host"        # full network
uio settings set sandbox.write_paths ~/code/shared
uio doctor
```

On the first prompt of a conversation, `--network` also counts for the prompts after it. On a later prompt it counts once ([how long a flag counts](configuration.md#how-long-a-flag-counts)).

uio does not run commands when the project is your home folder, a folder above it, or `/`, because your keys and private files would then be part of the project. Start uio in a subfolder instead. A Git repository in your home folder, such as one for dotfiles, does not count as the project of the folders below it.

macOS itself enforces the sandbox. When the sandbox cannot start, tool calls are refused until you disable the sandbox at your own risk (`uio settings set sandbox.enabled false`) or use `--tools=off` ([supported systems](installation.md#supported-systems)).

With the sandbox enabled, commands:

- **Read and write** the project (the Git worktree, or the working directory outside Git), a private per-project `HOME`, and a private per-run `TMPDIR` (deleted when the run ends).
- **Read only** the [whole output](reference/bash-tool.md#whole-output) of earlier commands of the same run, system folders, the programs and downloaded packages of common toolchains (parts of `~/.cargo`, `~/go`, `~/.npm`, `~/.m2`, `~/.gradle`, `~/.nuget`, known build caches in `~/.cache` and `~/Library/Caches`, and similar), plus global skills in `~/.config/uio/skills`. The credentials and settings in those folders, such as `~/.m2/settings.xml` and `~/.gradle/gradle.properties`, stay out of reach. If a build needs another file there, add it to `sandbox.read_paths`. Unreadable `PATH` folders are dropped. `uio doctor` lists them, and warns only when a command that it checks is lost. Usually you can ignore a dropped folder, because apps add folders that the model does not need. Otherwise add the folder to `sandbox.read_paths`.
- **Cannot read** the rest of your home folder (`~/.ssh`, `~/.aws`, `~/.config`), uio's data and settings folders (no setting opens them), the environment of your other processes, or [secret files in the project](#secret-files).
- **Cannot change** [files that run code later](#protected-files), such as Git hooks, editor tasks and the settings of coding agents.
- **Receive a short environment** (filtered `PATH`, locale, Git identity, toolchain variables and `sandbox.pass_env`), no network by default, Unix sockets only inside `TMPDIR` and the private folder that commands get in the temporary folder of macOS, no signalling of your other processes, and no access to your terminal windows. A program that opens a terminal of its own, such as `script`, works.

### Secret files

Commands cannot read, change or move these files in the project:

- `.env` and `.env.*`, except `.env.example`, `.env.sample`, `.env.template` and `.env.dist`;
- the patterns of `sandbox.hidden_files`;
- `credentials.json`, `.netrc`, `.pypirc`, `id_rsa`, `id_ed25519`, `*.pem`, `*.key`, `*.p12` and `*.pfx`, when Git does not track the file as it is now. Outside Git, all of them are hidden.

A key that is part of the repository stays readable, because tests often use such keys. After you change a tracked file, it counts as untracked until you add it to Git again. A `.pem` file with only public certificates stays readable too. uio makes this list at the first command of a run, so a command can use a key that it creates during that run. To let commands use an existing key, such as a certificate for local development, add its full path to `sandbox.read_paths`.

uio does not look for these key files in folders with installed packages or build output, such as `node_modules` and `.venv`. It also does not hide `.npmrc`, because npm must read it. Keep the token itself out of a project's `.npmrc`, and refer to a variable instead (`${NPM_TOKEN}`).

uio leaves the same files out of the snapshots for `uio undo`, so undo cannot restore them.

### Protected files

Some files start programs outside the sandbox when you open a folder, use Git or start another tool. Commands can read these files but not change them:

- Git hooks and configuration, including the folder that `core.hooksPath` names, files that the configuration includes, `.husky`, and the `.git` file of a submodule or linked work tree;
- `.envrc` and shell startup files such as `.zshrc`;
- tasks and settings of VS Code, JetBrains IDEs, Zed, Vim and Neovim;
- settings, hooks and MCP servers (programs that give an agent extra tools) of Claude Code, Codex, Cursor and Gemini CLI;
- `.agents/uio.toml`.

This also holds in nested folders and nested repositories that exist when the run starts. In the project root, commands also cannot create `.git`, `.vscode`, `.idea`, `.agents` and similar folders while they are missing. Create the folder yourself once; after that, only the files listed above stay read-only.

Two settings change the list. Patterns follow the rules of `sandbox.hidden_files`:

```sh
uio settings add sandbox.protected_paths "deploy/*.sh"   # commands may not change these either
uio settings add sandbox.editable_paths .husky           # commands may change these after all
```

A project can add to `sandbox.protected_paths`, but it cannot remove what you protect. Only your own settings file can set `sandbox.editable_paths`. That setting never opens Git's own hooks and configuration, shell startup files or uio's settings.

Commands can write the state of a rebase, because they cannot rebase otherwise. uio warns you when a run leaves a rebase, cherry-pick or bisect open. Check its remaining steps before you continue it, because a step can run a command.

uio also warns you before the first command when Git cannot read its configuration, for example after a typing error in `.git/config`. uio then does not know the folder that `core.hooksPath` names, so commands could change the hooks in it.

### What the sandbox cannot protect

- **Ordinary project files.** Commands can change every ordinary project file, such as a `Makefile`, a script in `package.json`, `.pre-commit-config.yaml` or a dev container file. A new nested repository can also hold hooks of its own. Review the diff before you run project code outside the sandbox.
- **Files with more than one name.** A hard link is a second name for the same file. When a file in the project is a hard link to a file elsewhere, a command that changes it changes both. Package managers such as pnpm can link the files in `node_modules` to one store for all projects. Set `package-import-method=copy` in pnpm to give each project its own copy.
- **Data sent to allowed hosts.** In the `proxy` mode, a command can put data in a request to an allowed host, or upload it with an account of its own. macOS might also contact a server that a certificate names, outside the proxy. Keep the network `off` for code you do not trust.
- **Names and sizes of files.** Commands cannot read files outside the allowed folders, but they can see whether a path exists, and its size and dates.
- **Processes that continue in the background.** uio stops a command together with its process group, which is the set of processes that the command started. A command that leaves its process group on purpose, for example as a background service, can continue after the run. It stays inside the sandbox.

### Loosening sandbox settings

- `sandbox.network`: `off` (default), `proxy` or `on`. `proxy` allows ports 80 and 443 to built-in package registries (Go, npm, PyPI, crates.io, RubyGems, Maven Central, Packagist, NuGet, Hex, pub.dev, GitHub archive/release hosts) plus `sandbox.allowed_domains` (such as `*.example.com`), blocking loopback, private networks, `100.64.0.0/10` and cloud metadata endpoints. Bare `--network` enables `proxy`; `--network=on` enables `on`. Commands can listen on a local port only with `on`. So test suites that start a local server need it.
- `sandbox.allow_localhost_ports`: TCP ports on `127.0.0.1` and `::1` (such as `[5432, 6379]`) reachable while `sandbox.network` is `off` or `proxy`. With `off`, programs that verify certificates through macOS, such as Go programs, cannot make a TLS connection to such a port unless they load their own certificate list.
- `sandbox.read_paths` and `sandbox.write_paths`: extra absolute or `~/` paths commands may read or write. Add a folder rather than a single file when a program saves by replacing the file ([details](reference/settings.md#additional-setting-leaves)).
- `sandbox.hidden_files`: extra case-insensitive `*`/`?` patterns hidden from commands (such as `*.pem` or `config/secrets.yml`). A project's list is added to yours.
- `sandbox.pass_env`: extra host variable names or `PREFIX_*` wildcards to pass through. Provider keys are never passed; credential-like names (`TOKEN`, `SECRET`, `PASSWORD`, `KEY`, `PAT`) require their exact name in your own settings file or a flag. A project file can repeat such a name, but cannot add one. uio adds its own values to a forwarded `GOFLAGS`, `GOPROXY`, `MAVEN_OPTS` and `NO_PROXY`.

uio reads the settings files again for every prompt, so a stricter or looser sandbox also reaches the conversations that you already have. A changed `.agents/uio.toml` asks for trust again before its values apply. The model hears about the change in the next message. A `sandbox.*` value that a flag chose when the conversation started stays, also when a file becomes stricter ([how long a flag counts](configuration.md#how-long-a-flag-counts)). A project `.agents/uio.toml` cannot set `providers.*` or `sandbox.editable_paths`, and the trust prompt lists every loosened sandbox setting, [check](tools-and-subagents.md#check-commands-after-the-model-finishes) and [hook](tools-and-subagents.md#hooks).

### Git, builds and secret redaction

- **Go builds offline:** uio sets `GOPROXY` to your read-only module cache first so cached modules work offline. A `GOPROXY` that `sandbox.pass_env` forwards comes after the cache. While the network is off, uio also sets `GOSUMDB=off`, even when you forward another value, because Go cannot reach the checksum database.
- **Go build cache:** with Go 1.24 or later, commands also use the results in your own Go build cache, which they can read but not change. Test results are not shared, so a test that passed outside the sandbox runs again inside it. New results go to the private `HOME`, where uio removes the ones that no build used for five days. To build without your cache, run `GOCACHEPROG= go build`. uio uses a `GOCACHE` outside the default place only when commands can read it, for example through `sandbox.read_paths`.
- **npm and Cargo offline:** before the first command of a run, uio copies your downloaded packages (`~/.npm/_cacache` and `~/.cargo/registry`) to the private `HOME`. It does this only when the project has a `package-lock.json`, an `npm-shrinkwrap.json` or the manifest of a Cargo package. So `npm ci` and `cargo build` work without network when you downloaded the packages before. Commands can change the copy, but not your own downloads. Later runs add only what is new. Nothing is copied for Cargo when `CARGO_HOME` is set, or for npm when `sandbox.pass_env` forwards `npm_config_cache`. Packages of Cargo from a Git repository are not copied. While the network is off, both tools do not try to reach it, and `npm install` does not look for vulnerabilities. With `sandbox.allow_localhost_ports`, they do try, because a port can lead to a registry of your own.
- **Version managers:** the programs of Rustup, Volta, asdf and mise look for the real toolchain below `HOME`. So uio points them to your own folder, which commands can read but not change. A command cannot install another toolchain version there.
- **Maven, Gradle and Node:** Maven and Gradle use the private `HOME`. Your own downloaded packages are a second, read-only source. Offline builds with Maven need version 3.9 or later. Maven does not read your `~/.m2/settings.xml`; to use it, add the file to `sandbox.read_paths` and pass its full path with `mvn -s`. Gradle needs local network sockets, so it works only with `sandbox.network` set to `on`. In the `proxy` mode, Maven and Node 24 or later use the proxy by themselves; other Java programs do not.
- **Subagents:** a `uio` command inside the sandbox delegates outside the sandbox. The subagent gets the sandbox settings of the run that started it, including the flags of that run, and can only choose less network. uio refuses `--trust`, `--output` (redirect the output instead), a project outside the folders that the run can change, broader network modes, and `--set` for every key outside a short list of harmless ones, such as `limits.max_steps`.
- **Git metadata:** `.git` is mostly read-only, so `git config`, `git remote add`, `git worktree add` and `git submodule` are blocked. Normal work such as commits, branches and rebases still works. Git also works in a linked work tree and in a submodule: commands can read their Git folder, although it lies outside the project. The first `git checkout BRANCH` of a branch that exists only on the remote creates the branch and then fails, because Git cannot write the tracking branch to `.git/config`. The second attempt works. `git branch -D` can warn that it cannot clean up `.git/config`. Check `git status` for unexpected nested submodules after a run.
- **Secret redaction:** before storing or sending tool output, uio redacts provider keys, including a key from `api_key_command` and the ChatGPT tokens of the run, `.env` values and credential-like environment values (at least 8 characters, including their URL-encoded and base64-encoded forms) to `[redacted NAME]`, and also redacts PEM private key blocks and well-known API token prefixes (OpenAI, Anthropic, Google, GitHub and AWS). uio does not run the `api_key_command` of providers that the run does not use, so it cannot recognise their keys. Attaching a hidden file explicitly with `-f` warns and still sends it.

For details of the macOS sandbox (Seatbelt), see [tools and supervision](technical/tools-and-supervision.md) and [data and recovery](data-and-recovery.md).

[User documentation](README.md) | [Implementation](technical/tools-and-supervision.md)
