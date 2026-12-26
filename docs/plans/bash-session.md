# A Bash session that keeps its state

Each Bash command starts a fresh shell. Its variables, functions and working directory are gone in the next command, also while the model works on the same prompt. So the model writes results to files, or computes them again.

A new command, `bash_session`, keeps this state until the run ends:

```sh
bash_session <<'EOF'
files=$(rg -l 'retryPolicy' internal)
wc -l <<<"$files"
EOF
```

A later command of the same run can use the result:

```sh
bash_session <<'EOF'
rg -n 'retryPolicy\(' $files | head -20
EOF
```

The model loads data once, looks at a small part and decides the next step. The full data stays out of the context.

## Decisions

1. **The state lasts until the run ends.** A run is the work on one prompt. A longer life needs rules about age, forks, undo and secrets on disk. Add it later if stored runs show that models look for state from an earlier prompt.
2. **It is on by default.** The setting `tools.bash_session = false` turns it off.
3. **Two sessions never run at the same time.** The second one is refused at once, with a text that says what to do. Waiting would make the order of the scripts a matter of chance.

## Behaviour

### The command

| Call | Effect |
| --- | --- |
| `bash_session <<'EOF'` | Runs the script from standard input with the state of the session, and saves the state after it. |
| `bash_session -c 'SCRIPT'` | The same, for a short script. |
| `bash_session --list` | Prints the names and sizes of the variables, the names of the functions and the working directory. It prints no values. |
| `bash_session --reset` | Starts again with an empty state. |

The exit code is that of the script. Its output is the output of the command, so the label, the token limit and the [whole output](../reference/bash-tool.md#whole-output) work as for every command. The first script of a run prints `bash_session: started with an empty state`, because the conversation can still show scripts of an earlier run.

### What is kept

| State | Kept |
| --- | --- |
| Variables, arrays and their attributes, such as exported or read-only | yes |
| Functions | yes |
| The working directory | yes |
| Variables that the environment already had, with the same value | not written to disk, because the next command gets them again |
| Variables whose names start with `UIO_`, and those that Bash manages, such as `RANDOM` | no |
| Shell options, such as `set -e`, traps and aliases | no, so a script never stops because of an option from an earlier one |
| Open files and background jobs | no, because uio ends the process group of each command |

A variable from the environment that a script unsets is back in the next script.

### When the state is not saved

The state changes only as a whole. In these cases, the state from before the script stays, and the next call of `bash_session` says so in one line:

- uio or a signal killed the script.
- The script replaced the `EXIT` trap, or replaced the shell with `exec`.
- The state is larger than 1 MiB. The message names the largest variable and suggests a file in `$TMPDIR`.

When the process is still alive, it prints the line itself. A script that ends with an error or calls `exit` saves its state. A script with a syntax error changes nothing.

When the working directory is gone, the script starts in the directory of the run, with a line that says so.

## Design

### Saved state instead of a live process

Each call starts a new Bash, reads the state, runs the script and writes the state. No process stays alive between commands. So timeouts, output limits, cleanup and the sandbox work as they do now. A live process would also keep open files and background jobs, but it needs a new way to supervise a process across commands. That belongs to [background processes](../feature_request.md#background-processes-during-a-run).

### Bash writes values, uio chooses what to keep

The `uio` binary answers to the name `bash_session`, as it does to `apply_patch`. It runs the `bash` on `PATH` as a child with a small wrapper, and it stays the parent:

1. It takes a lock, which refuses a second session. The lock is free as soon as the process ends, also after a kill.
2. The wrapper writes the variables of the fresh shell. Then it sources the state and the script at top level, so `declare` and `return` work as expected.
3. An `EXIT` trap writes the variables, the functions and the directory, separated by NUL characters.
4. uio removes what the fresh shell had already, checks the size and moves the new state into place in one step.

A prototype showed three limits that the implementation must respect. They hold for Bash 3.2, which is the Bash of macOS:

- **`declare -p` damages control characters.** With one `\x01` in a variable, the state doubled in size with every call, up to 537 MB in the test. `printf '%q'` writes the same value exactly. So use `declare -p` for the attributes only.
- **An array assigned as a whole has the same fault.** Write each element as an assignment of its own. When a script itself makes such an array in one assignment, Bash 3.2 damages the value before uio sees it. The damage then does not grow.
- **A subshell per variable is slow.** It cost about 90 ms per call. Without subshells, a call took about 14 ms with Bash 5.3. With 1 MB of state, a call took 150 to 200 ms, and with an array of 20,000 elements 280 to 550 ms. This is the reason for the limit of 1 MiB.

One fault remains: with Bash 5.3, `exit` inside a function also saves the local variables of that function.

### Security

- The state is a script that a later command runs. A sandboxed command can write anything into it. So **only commands of the model** use it, and they run in the same sandbox. uio itself never runs or prints it.
- Hooks and checks get no session. A user's `after_edit` hook runs outside the sandbox, so with a session it would run code that a sandboxed command wrote.
- A subagent is a run of its own. It gets its own session and cannot read the one of its parent.
- The state lies in the private temporary folder of the run, which commands can write to. With the sandbox off, uio makes a private folder and removes it at the end of the run. `uio cleanup` removes what a crash left behind.
- The state can hold a secret that a script read. This is no more than a script can already write to `$TMPDIR`. Values never enter a log or an error message. Output of a script gets the same redaction as any other output.

### What the model reads

The tool declaration, the system prompt and the database schema do not change. Unless the setting is off, `bash_session` is in the list of available commands in the first message. That list is frozen with the conversation, so `BashGuidance` can derive one more line from it:

```text
bash_session <<'EOF' runs a script that keeps its variables, functions and directory for later bash_session scripts of this run. Run one at a time. Use it to load data once and look at it in steps.
```

A conversation that started without the command does not get this line. The user can start a new one with `uio clear`.

## Steps

Each step is a pull request that passes the checks in `AGENTS.md`.

### 1. The command

Add `internal/bashsession` with the wrapper, the state file and `Main`. It reads its folder from `UIO_SESSION` and refuses to run without it. Nothing sets that variable yet.

Tests, each with `/bin/bash` and with the `bash` on `PATH`:

- Text with quotes, newlines, control characters and characters outside ASCII, indexed and sparse arrays, integers, exported and read-only variables, and functions come back as they were.
- A state with a control character has the same size after ten calls.
- A value of the environment, such as a token, is not in the state. A changed `PATH` is.
- Killed scripts, a replaced `EXIT` trap, `exec`, a syntax error, `exit` in a function, a state over the limit and a missing directory behave as described above.
- Two sessions at the same time: one runs, the other is refused, and the state is that of the first.
- A fuzz test for the values of variables.

### 2. Give it to the model

- Add the setting `tools.bash_session` and its place in the command list. Run `go generate ./internal/app`.
- Extend `applypatch.Link`, which makes the links on `PATH`, with the new name, and move it out of that package. Each combination of settings needs its own folder of links.
- Set `UIO_SESSION` in `Tool.environment` for commands of the model only, and drop an inherited value, as for `UIO_OUTPUT`.
- Add the line to `BashGuidance`, and show the command by its name in the progress lines and in the JSON stream.

End-to-end tests with a scripted provider:

- A later command reads a variable, with the sandbox on and off.
- The state survives a command that reaches its timeout.
- The next prompt starts empty and says so.
- Two sessions in one call, and a session next to ordinary commands.
- A subagent, a check and a hook have no access to the session.
- With the setting off, requests have the same bytes as before, and commands do not find `bash_session`.

Documentation: the user guide for tools, the reference pages for the Bash tool and the settings, permissions, privacy, and the technical page for tools.

### 3. Measure the effect

- Add two tasks to `tools/eval` that need the same data in several steps.
- Let `tools/eval -compare` compare two settings folders with one binary, because the setting is the only difference.
- Count how often models use `bash_session`, and how often they compute the same data again without it.
- Run it with at least one large and one small model, several times for each arm. This costs money with a hosted model.

## Acceptance

- All tests of steps 1 and 2 pass, together with the checks in `AGENTS.md`.
- A call with little state takes less than 30 ms more than the same script with `bash -c`.
- No state outlives its run, apart from a crash followed by `uio cleanup`.
- The evaluation shows no lower solve rate and no higher cost per solved task than with the setting off. If it does, turn the setting off by default until the cause is known. If models do not use the command, remove it.

## Not part of this plan

- State that lasts beyond the run.
- Several named sessions.
- A live process, open files and background jobs.
- Other languages.
