# A Bash session that keeps its state

The model has the tool [`bash_session`](../reference/bash-tool.md#bash_session) by default. It is not yet measured whether models use it, and whether this makes tasks cheaper or more often solved.

## Measure the effect

- Run `go run ./tools/eval -model MODEL -compare-set tools.bash_session=false` with at least one large and one small model, several times. This costs money with a hosted model.
- Compare the tasks `same-data-questions` and `follow-references` first, and then the whole suite. Judge the cost per solved task, not tokens alone. The column `Sessions` counts calls to the tool. `Fallback` counts scripts that reached the session through Bash, which uio does not mention to the model.
- Record the results in the [findings](../technical/performance/findings.md#bash_session). Then remove this plan and its line in the [plan index](README.md).

## Acceptance

The evaluation shows no lower solve rate and no higher cost per solved task than with the setting off. If it does, turn the setting off by default until the cause is known. If models do not use the tool, remove it. If `Fallback` stays at 0 for several models, consider removing the command from `PATH`.

## Not part of this plan

- State that lasts beyond the run.
- Several named sessions.
- A live process, open files and background jobs. That belongs to [background processes](../feature_request.md#background-processes-during-a-run).
- Other languages.
