# uio documentation

uio is a coding agent CLI with durable conversations that follow your shell session. Each invocation is a short-lived process; Bash commands run in a [sandbox](permissions.md#shell-sandbox) that keeps them to the project.

## Using uio

For your first session, read [getting started](getting-started.md), [conversations](conversations.md), then [input and output](input-output.md). Read [permissions](permissions.md) before enabling tools in unfamiliar code.

- [Installation](installation.md): check the supported systems, install, upgrade or remove uio, and enable completions.
- [Getting started](getting-started.md): sign in, try a first task, and review and undo changes.
- [Conversations](conversations.md): name, search, revisit, inspect, clear, retry or fork work, check the context and compare models.
- [Input and output](input-output.md): attach files, images and PDFs, pipe input, edit prompts, enforce JSON schemas and read costs.
- [Providers and models](providers-models.md): sign in, list models and choose an effort.
- [Configuration](configuration.md): inspect and edit defaults and project settings.
- [Custom endpoints](custom-endpoints.md): connect a local or hosted compatible server.
- [Project guidance](project-guidance.md): write project instructions and skills.
- [Tools and subagents](tools-and-subagents.md): set execution limits, run commands in parallel and delegate work.
- [Privacy and data](privacy.md): check what the provider receives and remove local data.
- [Permissions](permissions.md): understand trust and command access.
- [Compaction](compaction.md): handle long tasks that fill the context window.
- [Data and recovery](data-and-recovery.md): see or undo the file changes of a run, and delete, restore, collect and back up work.
- [Troubleshooting](troubleshooting.md): diagnose failures and lost continuity.

## Reference, implementation and future work

- [Reference contracts](reference/README.md): exact command syntax, settings and JSON.
- [Technical documentation](technical/README.md): architecture, storage, providers and development.
- [Implementation plans](plans/README.md): unfinished work and acceptance criteria.
- [Feature requests](feature_request.md): proposed features and open questions.
