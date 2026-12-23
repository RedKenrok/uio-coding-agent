# Upgrade fixtures

These are SQLite `.backup` snapshots created by the released binaries built from the commits in the adjacent `.revision` files. They contain two fake-provider, tool-disabled turns, including `<`, `>` and `&` in stored replay. The pinned directory is `/`, which exists on both supported platforms. No real credentials, project files or live provider output are captured.

The released line starts at schema 32 (`store.FloorSchema`). `make publish` adds the database of the first final release as the first fixture, and every later published version adds its own. Tests upgrade each fixture, compare the result with a database created from `schema.sql`, check that stored request bytes stay the same, and continue its conversation. These snapshots are compatibility inputs, not templates generated from the current schema.

To capture another executable from a commit or tag, run from the repository root:

```sh
sh tools/upgrade-fixture.sh PREVIOUS_TAG VERSION_LABEL
```

The generator builds in a temporary archive checkout, uses isolated data and config directories, and writes the source commit beside the backup. It does not alter git history. Provider-specific prefix, reasoning and reset fixtures remain in the provider and e2e suites.
