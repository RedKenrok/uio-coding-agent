---
name: schema-change
description: Change the SQLite schema of uio or rename a setting without breaking existing databases and settings files. Use whenever you edit internal/store/schema.sql, raise buildinfo.Schema, or rename or remove a setting.
---
Users keep their database and settings across versions, so every change needs an upgrade path.

## Database schema

1. Raise `Schema` in `internal/buildinfo/buildinfo.go` by one.
2. Change `internal/store/schema.sql`. It stays the full current schema, from which new databases are created.
3. Add a `migration` for the new version to `migrations` in `internal/store/migrations.go`. Its `Apply` brings a database of the previous version to exactly the new schema. It runs inside the open write transaction and must not commit.
4. Prefer an additive change: a new table, a new column with a default, or a new index. The previous release can still read the result.
5. Set `RaisesReader: true` when the previous release would misread the result, such as after a renamed column or rewritten data. Then the previous release refuses the database instead of damaging it. Where practical, split such a change over two releases: first add, later remove.
6. Run `make test`. `TestMigratedSchemaMatchesFreshSchema` upgrades the floor fixture in `testdata/upgrades` with every step and compares the result with `schema.sql`. `TestReleaseFixturesUpgradeAndContinue` continues the fixture of every published version.
7. Update the documentation. The doc check in `make test` fails when a page states an old schema version. Describe the change in `docs/technical/storage.md`.

Never change or remove a published step, and never edit the fixtures in `testdata/upgrades`: each is a database written by a real earlier release. The release workflow adds the fixture of each new final version by itself. `store.FloorSchema` only rises when support for old databases is dropped on purpose.

## Settings

- To rename a setting, add the old name to `renamedSettings` in `internal/config/layers.go`, so existing settings files keep working. Do not only rename the field.
- Set `keepsValue` to `true` when the value means the same under the new name. Set it to `false` when the new key counts in other units, as for `limits.tool_output_model_bytes`: the old value is then dropped and the default applies.
- Remove an entry only in a release whose notes say so, at least three releases after the rename.
- Unknown keys are removed with a warning, so a removed setting needs no step.
- Update `docs/reference/settings.md`.
