# Data and recovery

uio keeps conversations for 30 days after their last new turn (`retention.inactive_days`) and keeps deleted conversations restorable for 7 days (`retention.deleted_days`). Naming, reading, attaching or forking does not extend a conversation's lifetime. Active runs, attached live shells, linked subagents and parents of surviving forks stay protected.

```sh
uio delete REF
uio restore ID new-name
uio cleanup --dry-run
uio cleanup
```

`delete` hides a conversation and releases its name; `restore` recovers it by deleted ID (or prefix) before cleanup purges it. Automatic cleanup runs at most once per day after a completed prompt, leaving large groups (over 8 MiB or 4,096 rows) and snapshot repacks for `uio cleanup`. `uio status` and `uio cleanup --dry-run` show each conversation's earliest eligibility date and protection reason.

## Undo the file changes of a run

```sh
uio diff                      # unified diff of the latest run
uio diff --all --stat         # net summary across all completed runs
uio undo --dry-run            # preview restore + stderr summary
uio undo                      # restore files before the latest run
uio redo                      # take the undo back
uio rewind                    # undo files and fork before that run
```

Undo compares private Git snapshots taken before and after each run (in Git repos and plain folders alike; requires `git` on `PATH`). Pass literal project-relative paths after `--` (for example `uio undo -- README.md docs/`) to restore part of a run, or `--run RUN_ID` from `uio history --runs` for an older run. A named run can also be restored when uio cannot read the snapshot of a later one.

- **Dry-run summary:** `uio undo --dry-run` prints a summary line on stderr naming the path count, new files that will be removed, coverage exclusions and whether crash recovery supplied the final snapshot (with the same fields in `--json`).
- **Conflicts:** if any selected file changed after the run, undo and redo keep all files and exit 11; review `uio diff` before using `--force`. Overlapping runs in the same project or crash-recovered snapshots require both `--run RUN_ID` and `--force`.
- **The model is told:** undo restores files without changing conversation history, and the next prompt tells the model which files changed back. Use `uio rewind` (or `uio fork --at EVENT_ID`) to branch history too.
- **Not restored:** ignored files that Git does not track, files larger than 10 MiB, files that you may not read, repositories inside the project (including submodules; undo and diff name them), empty folders (undo also removes a folder that is empty after it removes the files of the run), a change of only the capitals in a file name, dependency folders (`node_modules`, `vendor`, `target`, `.venv`, `build`, `dist` and similar) and hidden secret files in non-Git folders, repositories over 100,000 files, file ownership/ACLs/timestamps, hard links, Git commits (undo lists them and prints `git reset --soft`, or names the branch that the run switched away from), and changes outside the project.

## Free space now

```sh
uio cleanup --older-than 7d --dry-run
uio cleanup --older-than 7d
```

`uio cleanup` purges expired conversations, unused sandbox folders, the private caches of Go, npm and Cargo in projects that had no turn for five days (or for the age of `--older-than`, when that is shorter), expired `--edit` drafts, and orphaned request records left by purged conversations, then repacks snapshots and reclaims database pages. `--older-than AGE|DATE` (such as `12h`, `7d`, `2w`, `2026-12-01` or `0`) overrides both retention windows for one pass and limits which orphaned usage records are removed (`0` removes every unprotected conversation). If another `uio` is reading the database, space returns with the next prompt or `uio cleanup` after that reader ends.

## Remove a conversation now

```sh
uio delete --purge REF
```

`delete --purge` removes a conversation (live or deleted) and its subagents immediately, zeroes freed SQLite pages, empties the write-ahead log when no other `uio` is reading, and prunes its run snapshots. It cannot be undone. The path of the project stays in a list of folders that commands could change, which protects later runs against links in them. `uio cleanup` removes it when the folder no longer exists, unless the folder is below `/Volumes`. `uio cleanup --forget-folder DIR` removes it now.

- **Forks:** a conversation with surviving forks is refused (exit 5); purge the forks first. Purging a fork leaves inherited history in its parent and names that parent.
- **Snapshot cache:** purging the last conversation of a project (with no live runs or restores) drops the project's latest snapshot cache reference too without taking a new snapshot. While other conversations remain in the project, the cache stays and the output reports when it was taken.
- **What stays:** the output lists any remaining snapshot cache, orphaned accounting rows for that project (path and counters, no text or IDs), pending WAL checkpoint, upgrade copy, or path in the list of folders that commands could change, together with the shortest command to remove the rest for that project (such as `uio cleanup`).
- **Outside uio:** purging cannot remove provider copies, shell history, terminal scrollback, files tools wrote, or filesystem backups.

## Crash recovery

Ctrl+C, SIGTERM and SIGHUP stop provider I/O and tracked tool groups before finalising the run. After `SIGKILL`, the next prompt, `undo`, `redo` or `compact` recovers the interrupted run (and takes its final snapshot) before proceeding. An unverifiable surviving process group blocks continuation and prints its PID/PGID so you can inspect it manually.

If storage fills up, free disk space and retry; never delete `uio.db` or its WAL to make room.

## Backups and restore

Database location: `~/Library/Application Support/uio/uio.db`, or `$UIO_DATA_DIR/uio.db`. Back up with SQLite's `.backup` command. Recent conversations can still be in `uio.db-wal`, so a copy of `uio.db` alone can miss them:

```sh
uio_db="$HOME/Library/Application Support/uio/uio.db"
umask 077
sqlite3 "$uio_db" ".backup '$HOME/uio-backup.db'"
sqlite3 "$HOME/uio-backup.db" 'PRAGMA integrity_check;'
```

Keep backups private (`0600`) and do not distribute `credentials.json`. To restore, stop all `uio` runs, move aside `uio.db` together with its `-wal`, `-shm` and `-journal` files, copy the backup into `uio.db` with mode `0600`, and verify with `uio status` and `uio history`.

## Upgrades

When a new uio version upgrades the database schema (supported from the schema of v0.1.0 onward), it first saves a copy as `uio.db.before-vN` (kept for 7 days until `uio cleanup` expires it) and refuses to upgrade while another `uio` process is running. To roll back within 7 days, stop all `uio` processes, delete `uio.db`, `uio.db-wal`, `uio.db-shm` and `uio.db-journal` (the last three may not exist, but an old one damages the restored database), rename `uio.db.before-vN` to `uio.db`, and reinstall the previous version. Settings files remain forwards- and backwards-compatible ([configuration](configuration.md#locations-and-precedence)).

[User documentation](README.md) | [Implementation](technical/storage.md)
