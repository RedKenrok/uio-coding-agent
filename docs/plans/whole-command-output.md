# Whole command output

uio keeps the output of a command in a file when the model does not see all of it, and the result names that file ([whole output](../reference/bash-tool.md#whole-output)). It is not yet measured whether models use the files, and whether this makes tasks cheaper or more often solved.

## Measure the effect

- Run `tools/eval -compare` with at least one large and one small model, several times for each arm. The baseline is a build from before the files. This costs money with a hosted model.
- Compare the tasks `long-log-cause` and `large-json-two-parts` first, and then the whole suite. Judge the cost per solved task, not tokens alone. The column `Repeats` counts commands that ran again because their output was cut.
- Record the results in the [findings](../technical/performance/findings.md#whole-output-files). Then remove this plan and its line in the [plan index](README.md).

## Acceptance

The evaluation shows no lower solve rate and no higher cost per solved task. If it does, keep the files out of a release until the cause is known.

## Not part of this plan

- Keeping files for later prompts. Consider it when stored runs show that later prompts look for files that are gone.
- A setting to turn the files off or to change the limit.
- Whole binary output.
