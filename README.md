# uio

uio is a coding agent for your shell. Ask it to explain code, fix a bug or run tests. Each command exits when it finishes. The next command in the same shell continues the conversation.

```sh
uio "why is the authentication test failing?"
uio "fix it and run the relevant tests"
uio diff
uio "summarise the changes" > summary.md
```

## Get started

uio needs macOS 26 (Tahoe) or later on Apple silicon. Install it with Homebrew, give it an OpenAI API key and ask a question in a project you trust:

```sh
brew tap RedKenrok/tap
brew trust --formula RedKenrok/tap/uio
brew install RedKenrok/tap/uio
export OPENAI_API_KEY=...
cd your-project
uio "explain how this project is tested"
```

The first prompt with tools asks whether you trust the folder. Commands run in a [sandbox](docs/permissions.md#shell-sandbox) that keeps them to the project and blocks the network. Your prompts and the conversation go to the model provider.

- [Getting started](docs/getting-started.md) walks through a first session: other sign-in options such as ChatGPT, a first edit, and reviewing and undoing changes.
- [Installation](docs/installation.md) covers supported systems, release archives, completions and removal.

## Run models on your own Mac

[oiu](https://github.com/RedKenrok/oiu-mlx-daemon) is a local model server for Apple silicon, created alongside uio. When oiu is installed, uio [finds it automatically](docs/providers-models.md#local-oiu-discovery), so it needs no API key or endpoint settings:

```sh
uio models oiu
uio --model oiu/MODEL "explain how this project is tested"
```

uio also works with other [compatible servers](docs/custom-endpoints.md), such as Ollama and llama.cpp.

## Learn more

- [User guides](docs/README.md) cover conversations, attachments, settings, skills and subagents.
- [Command and JSON reference](docs/reference/README.md) covers scripting and automation.
- [Technical documentation](docs/technical/README.md) covers architecture, builds and tests, including [building from source](docs/technical/development.md#build-targets).
- [Plans](docs/plans/README.md) and [feature requests](docs/feature_request.md) describe future work.
- [Security policy](SECURITY.md) explains how to report a vulnerability privately.

## Licence

Copyright (C) 2026 Ron Dekker \<rondekker.nl\>

uio is free software under the [GNU Affero General Public License](LICENSE), version 3 or (at your option) any later version (`AGPL-3.0-or-later`). [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES) holds the licences of the libraries built into uio; regenerate it with `go run ./tools/notices` after a dependency changes.

Running uio on any project creates no obligation for that project's code or for uio's answers. The AGPL obligations apply only to people who distribute uio, or modify uio and offer it to others over a network.
