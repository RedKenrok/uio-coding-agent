# Security

uio runs commands that a model writes, inside a sandbox. A way around that sandbox, or a credential that reaches the wrong place, must reach the maintainer privately before it becomes public.

## Supported versions

During the alpha, only the latest release gets security fixes.

## Report a vulnerability

Use the "Report a vulnerability" button on the repository's Security tab, which opens a private report. Do not open a public issue for a vulnerability.

A report should contain:

- the output of `uio --version --verbose`;
- the platform and its version;
- the output of `uio doctor`, with paths you do not want to share removed;
- the steps that show the problem, as small as possible.

## What counts as a vulnerability

- A command that escapes the [shell sandbox](docs/permissions.md#shell-sandbox), for example by reading files outside the project, writing a protected path, or reading a hidden file such as `.env` where the sandbox should hide it.
- A command that reaches a network that `sandbox.network` does not allow.
- A credential, such as a provider key or the ChatGPT sign-in, that reaches the model or a command.
- Tools that run in a directory without the trust question being answered.

The [permissions guide](docs/permissions.md) lists the limits that uio already documents, such as a command that leaves its process group. A documented limit is not a vulnerability, but a report that one is worse than documented is welcome.
