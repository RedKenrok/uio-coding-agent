# A Bash session that keeps its state

The model has the command [`bash_session`](../reference/bash-tool.md#bash_session) by default. It is not yet measured whether models use it, and whether this makes tasks cheaper or more often solved.

## Measure the effect

- Add two tasks to `tools/eval` that need the same data in several steps.
- Let `tools/eval -compare` compare two settings folders with one binary, because the setting is the only difference.
- Count how often models use `bash_session`.
- Run it with at least one large and one small model, several times for each arm. This costs money with a hosted model.

## Acceptance

The evaluation shows no lower solve rate and no higher cost per solved task than with the setting off. If it does, turn the setting off by default until the cause is known. If models do not use the command, remove it.

## Not part of this plan

- State that lasts beyond the run.
- Several named sessions.
- A live process, open files and background jobs. That belongs to [background processes](../feature_request.md#background-processes-during-a-run).
- Other languages.
