# engine

Temporal's services in our own binary. See [0001](../docs/decisions/0001-temporal-packaging.md) and
[docs/features/engine.md](../docs/features/engine.md).

| Path | What |
|---|---|
| `go.mod` | Pins `go.temporal.io/server` and the Go toolchain. Every Temporal or dependency bump is a change here |
| `cmd/workflow-engine` | Thin `main` for the engine command |
| `cmd/workflow-engine-sql` | Temporal's schema tool, built from the same version |
| `internal/cli` | The engine command: flags, configuration, the secure-by-default check, server start |
| `plugins/` | Our extensions through Temporal's public extension points (SQL plugins, authorizer) |
| `patches/` | Notes on any fork patch in use: why, upstream PR, when to drop it |

```sh
# From engine/: make engine puts the three binaries (workflow-engine, workflow-engine-sql, workflow-runtime) in the repository-root build/ directory.
../build/workflow-engine start --runtime-config ../tests/engine/runtime-sqlite.toml --allow-no-auth

# start creates the databases and schemas itself. With [database] manageSchema = false, a DBA applies them instead
# (the SQL files are embedded in the tool); after an upgrade, run update-schema again.
SQL="../build/workflow-engine-sql --plugin postgres12 --ep db.example.com -p 5432 -u workflow"
$SQL --db temporal create-database
$SQL --db temporal_visibility create-database
$SQL --db temporal setup-schema -v 0.0
$SQL --db temporal update-schema --schema-name postgresql/v12/temporal
$SQL --db temporal_visibility setup-schema -v 0.0
$SQL --db temporal_visibility update-schema --schema-name postgresql/v12/visibility
```
