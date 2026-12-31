# NORM Backlog

Priority queue for `github.com/smashweaver/norm`. Each task’s authoritative state, scope, and verification evidence lives in `docs/tasks/TNNN-*.md`.

| Priority | Task | Wave | State | Summary |
|---|---|---|---|---|
| 1 | [T001](tasks/T001-norm-core-sqlite-and-cli.md) | Wave 1 | `Done (ee778cf)` | Pure standard-library `norm/` core compiler, native SQLite engine + hardened concurrency verifier (`engines/sqlite/`, `internal/sqlsplit/`), direct `net/http` build-time lowerer (`lowerer/`), and `cmd/norm` (`init`, `diff`, `compile`, `verify`, `version`). |
| 2 | [T002](tasks/T002-postgres-engine-and-sandbox.md) | Wave 2 | `Done (8edcf3c)` | Native PostgreSQL engine (`engines/postgres/`) — `BIGINT`/`JSONB`/`TIMESTAMPTZ` migrations, paired PostgreSQL stored functions (`ORDER BY id FOR UPDATE`, custom error-code mapping via `SQLState()` with zero driver imports, 1-round-trip verified), additive Day-2 function updates, and embedded PostgreSQL 18 verification sandbox. |
| 3 | [T003](tasks/T003-sqlite-to-postgres-transfer.md) | Wave 3 | `Done (218594c)` | Brownfield live data migration (`transfer/`, `norm transfer-data`) — read-only SQLite (`?mode=ro`) to atomic foreign-key-ordered PostgreSQL transfer with mandatory count/sum/null/type/row parity verification (hardened with locale-safe primary-key-map parity, quoted identifiers, escaped file addresses, write-ahead-log checkpointing, arbitrary-precision integer sums, and sub-microsecond timestamp tests). |
| 4 | [T004](tasks/T004-cli-version-package.md) | Post-Wave 3 | `Verified (Pending Commit)` | Extract standalone `version/` package (`0.1.0-alpha` default, `-ldflags` override, Go build-info lookup) and wire `cmd/norm version` + `README.md` so users clearly see alpha maturity. |
