# Getting started

Sign in, run three prompts, review and undo changes, and start a fresh conversation. [Install uio](installation.md) first.

## Sign in

Go to your repository, choose one authentication path and send a first prompt without tools. Read [privacy and data](privacy.md) before sending sensitive information.

```sh
cd /path/to/your/repo

# Option 1: ChatGPT subscription
uio login chatgpt
uio --model chatgpt/gpt-6-sol --tools=off "what can you help me do?"

# Option 2: OpenAI API key (set OPENAI_API_KEY in your shell; uio does not load .env)
uio --model openai/gpt-6-sol --tools=off "what can you help me do?"
```

To make a model the default for new conversations, run `uio settings set model chatgpt/gpt-6-sol`. See [providers and models](providers-models.md) for Anthropic, Gemini, OpenRouter and local servers.

## Three prompts

Continue in the same shell. uio keeps the model you chose and fixes the working directory on the first message.

```sh
uio "explain how this repository is tested"
uio "run the relevant tests and explain failures"
uio "summarise the findings" --output summary.md
```

The first prompt with tools in an untrusted directory asks you to trust the directory and any `.agents/uio.toml` file. Commands run in the [shell sandbox](permissions.md#shell-sandbox), which blocks network access by default. Attach files with `-f PATH` ([input and output](input-output.md)).

## Review, undo and clear

```sh
uio diff
uio undo --dry-run
uio undo
uio clear
```

`uio diff` prints the last run's patch. `uio undo --dry-run` previews what would change, `uio undo` restores files (and `uio redo` reapplies them), and `uio clear` starts a fresh conversation in this shell without deleting earlier work. Name a conversation with `uio name NAME` so you can find it later with `uio list` and `uio continue NAME`. See [undo limits](data-and-recovery.md#undo-the-file-changes-of-a-run).

## Next steps

Continue with [conversations](conversations.md), [input and output](input-output.md) and [configuration](configuration.md). [Enable completions](installation.md#enable-completions) to complete commands, flags and conversation names in your shell.

[User documentation](README.md) | [Implementation](technical/architecture.md)
