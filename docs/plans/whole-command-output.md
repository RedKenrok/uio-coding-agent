# Whole command output

uio keeps the output of a command in a file when the model does not see all of it, and the result names that file ([whole output](../reference/bash-tool.md#whole-output)). It is not yet measured whether models use the files, and whether this makes tasks cheaper or more often solved.

## Measure the effect

- Add two tasks to `tools/eval`: a failing test whose cause is in the middle of a long log, and a question about a large JSON output that needs two different parts of it.
- Add a count of commands that run again with the same text after their output was cut. `analyzeHistoryEvents` already reads the calls and results that this needs.
- Run `tools/eval -compare` with at least one large and one small model, several times for each arm. The baseline is a build from before the files. Judge cost per solved task, not tokens alone.
- Measure a command with small output and one with 16 MiB of output with `tools/bench`. Record the results in the [findings](../technical/performance/findings.md).

## Acceptance

The evaluation shows no lower solve rate and no higher cost per solved task. If it does, keep the files out of a release until the cause is known.

## Not part of this plan

- Keeping files for later prompts. Consider it when stored runs show that later prompts look for files that are gone.
- A setting to turn the files off or to change the limit.
- Whole binary output.
