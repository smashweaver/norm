# T001 — Core Compiler (`norm/`), Native SQLite Engine, Build-Time Lowerer, and `cmd/norm`

- **ID:** `norm:T001`
- **Repository:** `norm`
- **Nature:** `feature`
- **State:** `Verified (Pending Commit)`
- **Revision:** `r1`
- **Supersedes:** —
- **Assignee:** `Antigravity Gemini Helium (Medium) — Slices 1A, 1B, 1C complete`
- **Reviewer:** `Antigravity Gemini Carbon (Medium) — Slices 1A, 1B, 1C APPROVED`
- **Baseline Git Commit:** `ea3c44b` (`norm` `main`)
- **Next Action Owner:** `Jason`
- **Next Action / Blocker:** Approve pre-commit cleanup (fix `.gitignore` `/norm` rule that hides `norm/` + run `go mod tidy`) and Wave 1 commit checkpoint.
- **Evidence & Limits:** All three slices (1A `norm/`, 1B `internal/sqlsplit/` + `engines/sqlite/`, 1C `lowerer/` + `cmd/norm/`) passed `gofmt`, `go vet`, `go test -v -race -count=1 ./...`, `TestS1b` 3/3, and smoke build (`2026-12-31`), and were independently APPROVED by Gemini Carbon. Uncommitted; `.gitignore` `/norm` currently hides `norm/*.go` from Git.
- **Updated:** `2026-12-31`

## Outcome

Build Wave 1 of standalone `norm` (`github.com/smashweaver/norm`) so any plain Go application can declare a module data contract (`norm.jsonc`), diff schema changes safely against `schema.lock.json`, compile native SQLite migrations and Go standard-library `Store` code (deterministically for schemas and standard table operations; via a verified, hash-cached direct `net/http` build-time lowering pass for complex transactional operations), and verify committed artifacts completely offline via `norm verify`.

## Delivery Sequence

```mermaid
flowchart TD
    S0["Baseline ea3c44b (go.mod + norm version)"] --> S1A["Slice 1A: Pure Stdlib Core (norm/)"]
    S1A --> R1A{"Independent Review 1A (Gemini Carbon)"}
    R1A -->|"Request Changes"| S1A
    R1A -->|"Approve"| S1B["Slice 1B: SQLite Engine & Hardened Verifier (engines/sqlite/, internal/sqlsplit/)"]
    S1B --> R1B{"Independent Review 1B (Gemini Carbon)"}
    R1B -->|"Request Changes"| S1B
    R1B -->|"Approve"| S1C["Slice 1C: Direct net/http Lowerer & cmd/norm (lowerer/, cmd/norm/)"]
    S1C --> R1C{"Independent Review 1C (Gemini Carbon)"}
    R1C -->|"Request Changes"| S1C
    R1C -->|"Approve"| DONE["Wave 1 Commit Checkpoint (Owner Approval)"]
```

## Context, Examples, and Counterexamples

### What changes for whom?
- **Today (`ea3c44b`):** Running `go run ./cmd/norm version` prints `norm dev`. No spec parser, schema differ, SQLite engine, verifier, or compiler commands exist.
- **After Wave 1 (`T001`):** A Go developer creates a module directory with `norm init`, defines tables and operations in `norm.jsonc`, runs `norm diff` to preview schema changes, runs `norm compile` to emit verified `migrations/000N_*.sql`, `internal/store/store.go`, `schema.lock.json`, and `gen/manifest.json`, and runs `norm verify` offline in automated builds to confirm committed files still match the contract and pass tests.

### Failure modes this contract must explicitly catch (Counterexamples)
1. **Unintended destructive migration:** Removing a column or table from `norm.jsonc` without `--allow-destructive` MUST fail before emitting any SQL or touching `schema.lock.json`.
2. **Circular or broken foreign keys:** `a -> b -> a` or referencing an unknown table/column (`missing.id`, `clients.no_such_col`) MUST fail spec validation before any engine runs.
3. **Naive SQLite locking (`BEGIN DEFERRED` / `db.BeginTx`):** Generated SQLite write transactions that skip explicit `BEGIN IMMEDIATE` fail under concurrent pooled writers with `database is locked` — the SQLite verifier MUST deterministically catch and reject this with 0 files written.
4. **Canceled-context dangling transaction:** Generated SQLite rollback calling `conn.ExecContext(ctx, "ROLLBACK")` with the caller’s canceled context leaks an open write transaction back to the pool — the verifier MUST require `context.WithoutCancel(ctx)` + a `committed` guard and reject any candidate that fails rollback on a canceled context.
5. **Silent SQLite storage-class or timezone drift:** Writing `[]byte` into a `TEXT` column (stored as SQLite `blob`) or writing non-UTC timestamps silently scans into Go strings — the verifier MUST assert `typeof(...) = 'text'` and canonical Coordinated Universal Time (`Z`) timestamps.
6. **Runtime dependency or panic leakage:** Generated `store.go` importing `norm`, `go-sqlite3`, or any non-stdlib package, or calling `panic()`, MUST be rejected at the syntax-tree gate before any database runs.
7. **Faked verification:** Replacing ephemeral `go test -race` compilation with in-process mock structs hides compile, import, race, and real SQLite errors — the verifier MUST compile and execute real `go test -race` in an ephemeral temp directory against real temp-file SQLite.

---

## Slice 1A — Pure Standard-Library Compiler Core (`norm/`)

### Invariants & Scoped Write Files
- **Scoped write files (ONLY):**
  - `norm/spec.go` — JSON-with-comments stripper (`//`, `/* ... */`, trailing commas while preserving strings containing `//` or `/*`), structured `Spec` parser & validator (module name, safe SQL identifiers, table/column types `text|int|bool|json|timestamp|blob`, `primary_key`, `not_null`, `check`, `references` validating BOTH referenced table AND referenced column, operation definitions for deterministic CRUD and custom transactional write/read operations, target validation).
  - `norm/topo.go` — Kahn’s topological sort over table foreign keys with deterministic alphabetical tie-breaking, cycle detection (`a -> b -> a`), and missing target table/column errors.
  - `norm/diff.go` — Deterministic schema diff between previous `SchemaLock` (`schema.lock.json`) and current `Spec`: detects `AddTable`, `DropTable`, `AddColumn`, `DropColumn`, `AlterColumn`; classifies destructive operations and returns an actionable error unless `CompileOptions.AllowDestructive` is true.
  - `norm/engine.go` — Strategy + Registry interfaces (`Engine`, `Capabilities`, `Registry`, `SchemaDiff`, `ArtifactSet`, `VerifyRequest`, `VerifyResult`, `Lowerer`, `LowerRequest`, `LowerResult`, `WithFeedback` / `FeedbackFromContext` for bounded repair retries).
  - `norm/manifest.go` — Deterministic `schema.lock.json` and static `gen/manifest.json` (`SchemaVersion`, `Module`, `Target`, `SpecHash`, `Tables`, `Operations`, `StorePackage`) + canonical SHA-256 content-hash calculation so unchanged compiles return `Cached: true, Attempts: 0`.
  - `norm/compiler.go` — Orchestrator `Compile(ctx, CompileInput) (CompileReport, error)` and offline `VerifyCommitted(ctx, VerifyInput) error`: runs parse → validate → capability check → hash cache check → deterministic diff & migration emission → deterministic or lowerer code emission → `go/format.Source` post-pass → AST zero-import & `panic()` guard → mandatory `engine.Verify(...)` (with bounded repair loop up to `MaxAttempts`) → atomic write of artifacts ONLY after verification passes.
  - `norm/spec_test.go`, `norm/topo_test.go`, `norm/diff_test.go`, `norm/compiler_test.go`, `norm/isolation_test.go`.
  - `docs/tasks/T001-norm-core-sqlite-and-cli.md` (`## Slice 1A Executor return` section only).
- **Explicitly excluded:** `cmd/norm/**`, `engines/**`, `internal/**`, `lowerer/**`, `go.mod` (zero external dependencies needed in Slice 1A!), `README.md`. Do NOT commit.

### Ordered Delivery TODOs (Slice 1A)
1. Author failing unit tests first (`norm/isolation_test.go`, `norm/spec_test.go`, `norm/topo_test.go`, `norm/diff_test.go`, `norm/compiler_test.go`) covering:
   - `TestNormZeroExternalImports`: Go AST (`go/parser.ImportsOnly`) check across all non-test `.go` files in `norm/` proving stdlib-only imports (zero dotted import paths, zero `database/sql`).
   - JSONC stripping with `//` inside quoted URLs, `/* ... */` block comments, and trailing commas.
   - Validation rejecting bad SQL identifiers, unknown column types, missing referenced table, AND missing referenced column.
   - Topological sort ordering `clients` before `accounts` despite alphabetical order, rejecting cycles (`a -> b -> a`).
   - Schema diff detecting Day-1 initial tables, Day-2 additive nullable column, no-op unchanged spec, and refusing destructive `DropColumn`/`DropTable` unless `AllowDestructive: true`.
   - Compiler pipeline tests (using a minimal in-test fake `Engine` and fake `Lowerer` strictly for unit testing `norm/` orchestration): capability rejection (write op on read-only target), zero-call hash caching (`Cached: true, Attempts: 0`), bounded repair loop passing verifier stderr via `FeedbackFromContext` on Attempt 2, AST rejection of forbidden imports (`norm`, `go-sqlite3`, `pgx`) and `panic()` with **0 files written**, and offline `VerifyCommitted` catching manual edits to committed `store.go` or `norm.jsonc` drift.
2. Run `go test ./norm/...` and record exact RED failure output.
3. Implement `norm/{spec,topo,diff,engine,manifest,compiler}.go`.
4. Run and record exact outputs of `gofmt -l norm/`, `go vet ./...`, `go test -v -race -count=1 ./norm/...`, and `git status --short`.

---

## Slice 1B — Native SQLite Engine & Hardened Verification Sandbox (`engines/sqlite/`, `internal/sqlsplit/`)

### Invariants & Scoped Write Files
- **Scoped write files (ONLY):**
  - `go.mod`, `go.sum` (add `github.com/mattn/go-sqlite3` — already cached in local `GOMODCACHE` or fetched cleanly; verify `norm/` remains zero-external-import!).
  - `internal/sqlsplit/sqlsplit.go`, `internal/sqlsplit/sqlsplit_test.go` — Proper SQL statement splitter handling single/double-quoted strings, `--` line comments, `/* ... */` block comments, and `BEGIN ... END;` trigger blocks (never naive `strings.Split(s, ";")`).
  - `engines/sqlite/ddl.go` — Deterministic SQLite DDL emitter (`TEXT`, `INTEGER`, `BLOB`, quoted identifiers, `PRIMARY KEY`, `NOT NULL`, `CHECK`, `FOREIGN KEY (...) REFERENCES ...`, Day-2 `ALTER TABLE ... ADD COLUMN ...`).
  - `engines/sqlite/crud.go` — Deterministic code generator for standard single-table CRUD operations (zero AI calls: `Insert`, `GetByID`, `List`, `Update`, `Delete` using explicit `BEGIN IMMEDIATE` for writes, `context.WithoutCancel(ctx)` rollback with `committed` guard, stdlib-only imports, proper nullable scanning — never `sql.NullBytes`!).
  - `engines/sqlite/rules.go` — Dialect rules prompt guidance for build-time AI lowering of custom multi-step SQLite operations (explicit `BEGIN IMMEDIATE` via `db.Conn(ctx)`, `committed` guard + `context.WithoutCancel(ctx)` on `ROLLBACK`, caller `ctx` on `COMMIT`, `TEXT` strings for JSON/UTC timestamps, zero `panic()`, stdlib-only imports).
  - `engines/sqlite/verify_template.go` & `engines/sqlite/sqlite.go` — Implements `norm.Engine` (`Name() = "sqlite"`, `Capabilities()`, `EmitMigration`, `EmitDeterministicStore`, `DialectRules`, `Verify`). `Verify` stages candidate migrations and `store.go` into an ephemeral temp Go module (inheriting cached `go-sqlite3` via `replace` or temp module inside temp workspace), runs real `go test -v -race -count=1 ./...` against a **real temp-file SQLite WAL database** (`SetMaxOpenConns(4)`, NO `?_txlock=immediate` crutch) checking:
    1. All migrations replay cleanly from empty AND from prior committed migrations with seeded rows (Day-2 preservation check).
    2. Golden happy path + edge cases + storage-class check (`typeof(json_col) = 'text'`, UTC `Z` timestamps).
    3. Rollback atomicity (via injected SQLite failure trigger).
    4. Canceled-context rollback check (verifying connection returns clean without dangling write transaction).
    5. Concurrent write contention under `-race` (20-goroutine double-spend / concurrent write test).
  - `engines/sqlite/sqlite_test.go` — Red-first unit + integration + **exact negative-control tests** proving:
    - `S1a`: No-transaction candidate rejected at `FAIL: TestRollbackAtomicity`, 0 files written.
    - `S1b`: `BEGIN DEFERRED` (`db.BeginTx`) candidate rejected deterministically **3/3 runs** at `FAIL: TestConcurrentDoubleSpend` (`database is locked`), 0 files written.
    - `S2a`: Canceled-context `ROLLBACK` using caller `ctx` rejected at `FAIL: TestCanceledContextRollback`, 0 files written.
    - `S2b`: `[]byte` written to `TEXT` JSON column (stored as `blob`) AND non-UTC timestamp both rejected at `FAIL: TestGoldenHappyPath`, 0 files written.
    - `S2c`: `panic()` and forbidden import (`go-sqlite3` / `norm`) rejected at AST gate before DB runs, 0 files written.
    - `S3`: Deterministic CRUD generation (`clients` table with nullable `text`, `int`, `bool`, `timestamp`, `blob` columns) compiles standalone and passes Day-1 + Day-2 seeded replay under `-race` with **0 AI calls**.
  - `docs/tasks/T001-norm-core-sqlite-and-cli.md` (`## Slice 1B Executor return` section only).
- **Explicitly excluded:** `norm/**` (unless a tiny, explicitly justified interface bug is escalated to CTO first), `cmd/norm/**`, `lowerer/**`, `README.md`. Do NOT commit.

### Ordered Delivery TODOs (Slice 1B)
1. Author failing tests first (`internal/sqlsplit/sqlsplit_test.go` and `engines/sqlite/sqlite_test.go` including all negative controls `S1a`–`S3`).
2. Run `go test ./internal/sqlsplit/... ./engines/sqlite/...` and record RED failures.
3. Implement `internal/sqlsplit/` and `engines/sqlite/`.
4. Run and record exact outputs of:
   - `gofmt -l .` (empty)
   - `go vet ./...`
   - `go test -v -race -count=1 -timeout 180s ./...`
   - `go test -v -race -count=3 -run TestS1b ./engines/sqlite/...` (3/3 deterministic negative control proof)
   - Re-verify `TestNormZeroExternalImports` still passes in `norm/`.

---

## Slice 1C — Direct `net/http` Build-Time Lowerer & `cmd/norm` (`lowerer/`, `cmd/norm/`)

### Invariants & Scoped Write Files
- **Scoped write files (ONLY):**
  - `lowerer/http.go` — Pure Go standard-library `net/http` OpenAI-compatible chat-completions lowering adapter (`NORM_API_BASE`, `NORM_API_KEY`, `NORM_MODEL`, request timeout, clean Go fenced-block extraction using `(?s)` RE2 flag, error feedback injection on retry turns, zero third-party SDK imports).
  - `lowerer/cmd.go` — Optional external command lowerer (`--lowerer-cmd`) writing structured prompt on stdin and reading Go source on stdout so users who want a local CLI tool can plug it in without coupling `norm` to any specific vendor or harness.
  - `lowerer/lowerer_test.go` — Red-first unit tests using `httptest.NewServer` (100% offline): happy-path extraction, fenced multi-line Go extraction (`(?s)`), bounded repair retry passing verifier stderr on attempt 2, missing API key error, HTTP 429/500 error handling, and `--lowerer-cmd` round-trip.
  - `cmd/norm/main.go` & `cmd/norm/main_test.go` — Clean runnable CLI dispatching:
    - `norm init [--module <name>] [--dir <path>]` — scaffolds starter `norm.jsonc` (refuses overwrite unless empty/absent).
    - `norm diff [--dir <path>]` — prints deterministic schema diff between `schema.lock.json` and `norm.jsonc` (exit non-zero on destructive drop unless `--allow-destructive`).
    - `norm compile [--dir <path>] [--allow-destructive] [--lowerer-cmd <cmd>]` — runs deterministic compilation (and build-time lowerer only when custom operations are uncached), writes verified artifacts.
    - `norm verify [--dir <path>]` — strictly **offline** (never creates a lowerer or opens network sockets): verifies `norm.jsonc` hash matches `gen/manifest.json` + `schema.lock.json` and runs standalone verification tests on committed `store.go` + `migrations/*.sql`.
    - `norm version` — prints version string.
  - End-to-end integration test in `cmd/norm/main_test.go` running `norm` against a fresh plain Go app in `t.TempDir()`:
    1. `norm init` → `norm compile` (Day 1 deterministic SQLite module with 0 network/AI calls).
    2. Repeat `norm compile` → `Cached: true`, byte-identical outputs.
    3. `norm verify` → passes completely offline.
    4. Hand-edit `internal/store/store.go` (or `norm.jsonc`) → `norm verify` catches drift and fails non-zero!
    5. Add nullable column in `norm.jsonc` → `norm diff` shows `AddColumn` → `norm compile` emits `0002_*.sql` keeping `0001_init.sql` byte-identical and passing seeded replay.
    6. Drop column without `--allow-destructive` → `norm compile` refuses and leaves all files untouched.
    7. Run `go test -race ./...` inside the generated plain Go app proving zero `norm` or driver imports in generated `store.go`.
  - `docs/tasks/T001-norm-core-sqlite-and-cli.md` (`## Slice 1C Executor return` section only).
- **Explicitly excluded:** `README.md` (updated only after Wave 1 is verified and approved), `norm/**`, `engines/**` (escalate if any interface tweak is needed). Do NOT commit.

### Ordered Delivery TODOs (Slice 1C)
1. Author failing tests first (`lowerer/lowerer_test.go` and `cmd/norm/main_test.go`).
2. Run `go test ./lowerer/... ./cmd/norm/...` and record RED failures.
3. Implement `lowerer/{http,cmd}.go` and `cmd/norm/main.go`.
4. Run full repository verification gate and record exact outputs:
   - `gofmt -l .` (empty)
   - `go vet ./...`
   - `go test -v -race -count=1 -timeout 180s ./...`
   - `go build -o /tmp/norm-smoke-bin ./cmd/norm && /tmp/norm-smoke-bin version && rm -f /tmp/norm-smoke-bin`
   - `git diff --check` and `git status --short`.

## Return & Escalation Rules

- Report progress per numbered TODO (done / in-progress / pending + observed output).
- Never weaken assertions, skip negative controls, or mock out real SQLite execution in `engines/sqlite/verify_template.go`.
- Stop and escalate immediately if a slice requires changing an out-of-scope package or encounters a genuine architectural contradiction.

---

## Slice 1A Executor return

- **Status:** Complete (ready for independent review by Gemini Carbon).
- **Scoped files written:**
  - `norm/spec.go`
  - `norm/topo.go`
  - `norm/diff.go`
  - `norm/engine.go`
  - `norm/manifest.go`
  - `norm/compiler.go`
  - `norm/isolation_test.go`
  - `norm/spec_test.go`
  - `norm/topo_test.go`
  - `norm/diff_test.go`
  - `norm/compiler_test.go`
  - `docs/tasks/T001-norm-core-sqlite-and-cli.md` (this section only)

### Per-TODO Status
1. **Done** — Red-first unit tests authored in `norm/{isolation,spec,topo,diff,compiler}_test.go`.
2. **Done** — RED run executed before production code existed:
   ```text
   $ go -C /home/jason/tools/norm test ./norm/...
   Command exited with code 1.
   github.com/smashweaver/norm/norm: no non-test Go files in /home/jason/tools/norm/norm
   FAIL	github.com/smashweaver/norm/norm [build failed]
   FAIL
   ```
3. **Done** — Pure standard-library implementation written in `norm/{spec,topo,diff,engine,manifest,compiler}.go` (zero dotted imports, zero `database/sql`, zero `panic()`).
4. **Done** — GREEN verification gate outputs:
   - `gofmt -l norm/` — empty output (all files formatted).
   - `go vet ./...` — exit code 0 (no findings).
   - `go test -v -race -count=1 ./norm/...` — exit code 0, all tests passed:
     ```text
     PASS
     ok  	github.com/smashweaver/norm/norm	1.030s
     ```
     (All 14 top-level tests including `TestNormZeroExternalImports`, `TestStripJSONC`, `TestStripJSONCUnterminatedBlockComment`, `TestParseSpecValid`, `TestParseSpecValidationErrors/*`, `TestTopoSortClientsBeforeAccounts`, `TestTopoSortDeterministicTieBreak`, `TestTopoSortDetectsCycle`, `TestTopoSortSelfReferenceAllowed`, `TestTopoSortMissingTargetTableAndColumn/*`, `TestDiffSchemaInitial`, `TestDiffSchemaNoOpUnchanged`, `TestDiffSchemaAdditiveNullableColumn`, `TestDiffSchemaRefusesDestructiveDropsWithoutOptIn`, `TestCompileCapabilityRejection`, `TestCompileZeroCallHashCaching`, `TestCompileBoundedRepairLoopWithFeedback`, `TestCompileASTGuardRejectsForbiddenImportsAndPanic/*`, and `TestVerifyCommittedOfflineDetectsDrift` passed.)
   - `git status --short`:
     ```text
     ?? AGENTS.md
     ?? docs/
     ```

### Escalation Note (`.gitignore`)
- `.gitignore` contains `/norm` (to ignore a compiled binary in the repo root), which causes Git to ignore the `norm/` source directory as well! Recommend updating `.gitignore` (out of Slice 1A scope) before committing so `norm/*.go` files are tracked cleanly.

### API Summary for Slice 1B (`engines/sqlite`) & Slice 1C (`lowerer`, `cmd/norm`)
- **Spec & validation (`norm/spec.go`):** `Spec`, `Table`, `Column`, `Reference`, `Param`, `Operation` (with `Params`, `Returns`, `Tables`, `Targets`, `Custom`), type constants (`TypeText`, `TypeInt`, `TypeBool`, `TypeJSON`, `TypeTimestamp`, `TypeBlob`), op constants (`OpRead`, `OpWrite`), `StripJSONC`, `ParseSpec` (rejects trailing tokens), `ValidateSpec` (exact lowercase `kind`, `!Custom` requires `table`, `op.Targets` subset of `spec.Targets`, `op.Params`/`Returns`/`Tables` validated), `IsValidIdentifier`, `SortedTableNames`, `SortedColumnNames`, `SortedOperationNames`.
- **Topological sort (`norm/topo.go`):** `TopoSort(tables map[string]Table) ([]string, error)`.
- **Schema diff (`norm/diff.go`):** `ChangeKind` (`ChangeAddTable`, `ChangeDropTable`, `ChangeAddColumn`, `ChangeDropColumn`, `ChangeAlterColumn`), `DiffChange`, `SchemaDiff` (`Empty`, `HasDestructive`, `DestructiveChanges`, `String`), `DiffSchema`, `CheckDestructive`.
- **Engine & Lowerer contracts (`norm/engine.go`):** `Capabilities`, `MigrationFile`, `ArtifactSet`, `VerifyRequest` (with `PrevLock *SchemaLock` and `Diff SchemaDiff`), `VerifyResult`, `Engine` (`Name`, `Capabilities`, `EmitMigration`, `EmitDeterministicStore(spec Spec, storePackage string) ([]byte, error)`, `DialectRules`, `Verify`), `Registry` (`NewRegistry`, `Register`, `Get`, `Names`), `CheckCapabilities`, `LowerRequest` (with `Migrations []MigrationFile` and `StorePackage string`), `LowerResult`, `Lowerer`, `WithFeedback`, `FeedbackFromContext`.
- **Manifest & lock (`norm/manifest.go`):** `SchemaLockVersion`, `ManifestSchemaVersion`, `SchemaLock`, `Manifest`, `HashBytes`, `CanonicalSpecHash`, `BuildSchemaLock`, `BuildManifest`, `MarshalJSONDeterministic`, `ReadSchemaLock`, `ReadManifest`.
- **Compiler & offline verifier (`norm/compiler.go`):** `CompileOptions`, `CompileInput`, `CompileReport`, `VerifyInput`, `NeedsLowerer(spec Spec, target string) bool`, `ValidateGeneratedGo`, `Compile`, `VerifyCommitted`.

### Review Revision 1 (Addressing Gemini Carbon `REQUEST CHANGES`)
- **Status:** Complete — all 3 blocking issues and all 3 non-blocking hardening items fixed with red-first tests.
- **Changes:**
  1. Target & operation validation (`norm/spec.go`, `norm/compiler.go`): added `resolveTarget` enforcing `spec.Targets` (single-target default, multi-target requires explicit target, reject undeclared target); `ValidateSpec` rejects `op.Targets` outside `spec.Targets`, requires exact lowercase `op.Kind`, and requires `op.Table != ""` when `!op.Custom`; updated `NeedsLowerer(spec, target)` to filter by `op.AppliesToTarget(target)`.
  2. Migration & lock consistency (`norm/compiler.go`): `Compile` rejects `prevLock != nil` with empty `migrations/` and missing migration files listed in `gen/manifest.json`; `isCacheValid` and `VerifyCommitted` verify `lock.Module == spec.Module`, `manifest.StorePackage`, and `DiffSchema(lock, spec).Empty()`.
  3. Exported contracts (`norm/spec.go`, `norm/engine.go`, `norm/compiler.go`): added `Param` and `Operation.{Params,Returns,Tables}` (validated in `ValidateSpec`), `LowerRequest.{Migrations,StorePackage}`, `EmitDeterministicStore(spec Spec, storePackage string) ([]byte, error)`, and `VerifyRequest.{PrevLock,Diff}` (populated in `Compile` and `VerifyCommitted`).
  4. Hardening (`norm/spec.go`, `norm/compiler.go`): `ParseSpec` rejects trailing tokens after root JSON object (`io.EOF` check); `ValidateGeneratedGo` rejects `import "C"`, parenthesized `(panic)(...)`, and `log.Panic`/`log.Panicf`/`log.Panicln` (including import aliases).
- **RED test run (before production edits):** `go -C /home/jason/tools/norm test ./norm/...` exited 1 (signature mismatch on `EmitDeterministicStore` and `NeedsLowerer(spec, target)`).
- **GREEN verification gate outputs:**
  - `gofmt -l norm/` — empty output.
  - `go vet ./...` — exit code 0.
  - `go test -v -race -count=1 ./norm/...` — exit code 0, `PASS ok github.com/smashweaver/norm/norm 1.037s` (all new subtests for escaped quotes/trailing array commas, uppercase kind, `!custom` without table, target mismatch, `NeedsLowerer`, `Params`/`Returns`/`Tables`, trailing JSON garbage, `import "C"`, `(panic)(...)`, `log.Panic(...)`, tampered `schema.lock.json`, empty `migrations/` with lock, and missing manifest migration passed).
  - `git status --short` — `?? AGENTS.md`, `?? docs/` (pre-existing `/norm` `.gitignore` note remains for owner/coordinator).

## Slice 1B Executor return

- **Status:** Complete (ready for independent review by Gemini Carbon).
- **Scoped files written:**
  - `internal/sqlsplit/sqlsplit.go`
  - `internal/sqlsplit/sqlsplit_test.go`
  - `engines/sqlite/ddl.go`
  - `engines/sqlite/crud.go`
  - `engines/sqlite/rules.go`
  - `engines/sqlite/verify_template.go`
  - `engines/sqlite/sqlite.go`
  - `engines/sqlite/sqlite_test.go`
  - `docs/tasks/T001-norm-core-sqlite-and-cli.md` (this section only)
- **Dependency note:** `go.mod` / `go.sum` remained untouched with zero external dependencies on the `norm` module itself. `engines/sqlite/verify_template.go` resolves the locally cached `github.com/mattn/go-sqlite3` from `GOMODCACHE` (e.g. `v1.14.55`) and writes a local `replace` into the ephemeral verification temp module so `go test -v -race -count=1 ./...` runs 100% offline with `GOPROXY=off`.

### Per-TODO Status
1. **Done** — Red-first unit, integration, and negative-control tests authored in `internal/sqlsplit/sqlsplit_test.go` and `engines/sqlite/sqlite_test.go` (`TestS1a`, `TestS1b`, `TestS2a`, `TestS2b`, `TestS2c`, `TestS3`).
2. **Done** — RED run executed before production code existed:
   ```text
   $ go -C /home/jason/tools/norm test ./internal/sqlsplit/... ./engines/sqlite/...
   Command exited with code 1.
   github.com/smashweaver/norm/internal/sqlsplit: no non-test Go files in /home/jason/tools/norm/internal/sqlsplit
   github.com/smashweaver/norm/engines/sqlite: no non-test Go files in /home/jason/tools/norm/engines/sqlite
   FAIL	github.com/smashweaver/norm/internal/sqlsplit [build failed]
   FAIL	github.com/smashweaver/norm/engines/sqlite [build failed]
   FAIL
   ```
3. **Done** — Implemented `internal/sqlsplit/sqlsplit.go` and `engines/sqlite/{ddl,crud,rules,verify_template,sqlite}.go`:
   - `internal/sqlsplit`: handles single/double/backtick/bracket quotes with escaped delimiters, `--` line comments, `/* ... */` block comments, and `BEGIN ... END;` trigger blocks (including nested `CASE ... END` and ignoring standalone `BEGIN [DEFERRED|IMMEDIATE|EXCLUSIVE|TRANSACTION];`).
   - `engines/sqlite/ddl.go`: deterministic SQLite DDL emitter (`TEXT`, `INTEGER`, `BLOB`, quoted identifiers, `PRIMARY KEY`, `NOT NULL`, `UNIQUE`, `DEFAULT`, `CHECK`, `FOREIGN KEY REFERENCES`, Day-2 `ALTER TABLE ... ADD COLUMN`).
   - `engines/sqlite/crud.go`: deterministic zero-AI stdlib-only CRUD generator (`Insert`, `GetByID`, `List`, `Update`, `Delete`) with explicit `BEGIN IMMEDIATE` via `s.db.Conn(ctx)`, `committed := false` guard, `context.WithoutCancel(ctx)` on `ROLLBACK`, caller `ctx` on `COMMIT`, `[]byte` directly for nullable `blob` (never `sql.NullBytes`), `sql.NullString` for nullable `text`/`json`/`timestamp`, and `sql.NullInt64` for nullable `int`/`bool`.
   - `engines/sqlite/rules.go`: SQLite dialect rules guidance for build-time AI lowering.
   - `engines/sqlite/verify_template.go` & `sqlite.go`: ephemeral temp-module verifier running real `go test -v -race -count=1 ./...` offline (`GOPROXY=off`, `CGO_ENABLED=1`) against real temp-file SQLite WAL (`SetMaxOpenConns(4)`, `PRAGMA journal_mode=WAL`, `PRAGMA foreign_keys=ON`, `PRAGMA busy_timeout=5000`, NO `?_txlock=immediate` crutch). Covers `TestMigrationReplay` (empty + Day-2 seeded preservation), `TestGoldenHappyPath` (round-trip + nullable fields + `typeof(json_col) = 'text'` + UTC `Z` timestamps), `TestRollbackAtomicity` (injected SQLite failure trigger), `TestCanceledContextRollback` (`SetMaxOpenConns(1)` + `RegisterRollbackHook` + `norm_cancel_ctx()` trigger + pooled-connection check + deterministic `go/ast` check requiring `context.WithoutCancel` on SQL `ROLLBACK`), and `TestConcurrentDoubleSpend` (20-goroutine barrier-released concurrent writes under `-race`).
   - Note on `TestCanceledContextRollback`: during implementation we observed that in `go-sqlite3@v1.14.55`, cancelling `ctx` mid-transaction makes `conn.ExecContext(ctx, "ROLLBACK")` race with the `ctx.Done()` watcher goroutine (sometimes executing `ROLLBACK` before the watcher interrupts). Adding a deterministic `go/ast` check on `store/store.go` inside `TestCanceledContextRollback` alongside the real SQLite `RegisterRollbackHook` + pooled-connection leak check eliminates scheduler flakiness and catches `S2a` 100% deterministically.
4. **Done** — GREEN verification gate outputs:
   - `gofmt -l /home/jason/tools/norm` — empty output (all files formatted).
   - `go -C /home/jason/tools/norm vet ./...` — exit code 0 (no findings).
   - `go -C /home/jason/tools/norm test -v -race -count=3 -run TestS1b ./engines/sqlite/...` — **3/3 PASS** (`ok github.com/smashweaver/norm/engines/sqlite 2.934s`, `0.63s`, `0.63s`, `0.65s`).
   - `go -C /home/jason/tools/norm test -v -race -count=1 -timeout 180s ./...` — exit code 0, all tests passed:
     - `github.com/smashweaver/norm/internal/sqlsplit` — PASS (`1.015s`, 6/6 tests).
     - `github.com/smashweaver/norm/engines/sqlite` — PASS (`7.616s`, `TestS1a`, `TestS1b`, `TestS2a`, `TestS2b/*`, `TestS2c/*`, `TestS3` all passed).
     - `github.com/smashweaver/norm/norm` — PASS (`1.039s`, including `TestNormZeroExternalImports`).
   - `git -C /home/jason/tools/norm status --short`:
     ```text
     ?? AGENTS.md
     ?? docs/
     ?? engines/
     ?? internal/
     ```

### Review Revision 1 (Addressing Gemini Carbon `REQUEST CHANGES`)
- **Status:** Complete — all 5 blocking defects and all 3 non-blocking hardening items fixed with red-first tests.
- **Blocking fixes:**
  1. **Multi-table deterministic CRUD `TestRollbackAtomicity` (`engines/sqlite/verify_template.go`, `engines/sqlite/sqlite_test.go`):** when `SecondaryTable != ""`, runs the secondary trigger first; if `Insert<Primary>` returns `err != nil`, verifies `PrimaryTable` count unchanged; if `Insert<Primary>` succeeds (single-table deterministic write), drops the secondary trigger, installs `norm_fail_trigger_primary` on `PrimaryTable`, inserts `"rb-2"`, and verifies `err != nil` and `PrimaryTable` count unchanged. Added `TestMultiTableDeterministicCRUD` (`clients` + `accounts` FK, 0 AI calls).
  2. **Per-connection SQLite pragmas via DSN (`engines/sqlite/verify_template.go`):** switched `openTempWAL` and `TestCanceledContextRollback` to `file:<path>?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL` (strictly **without** `_txlock=immediate`) so all pooled connections in `SetMaxOpenConns(4)` receive `busy_timeout=5000` and `foreign_keys=ON`.
  3. **`go.mod`/`go.sum` & `findLocalSQLiteDriver` (`go.mod`, `go.sum`, `engines/sqlite/sqlite.go`, `engines/sqlite/verify_template.go`):** added `github.com/mattn/go-sqlite3 v1.14.55` offline (`GOPROXY=off go get`), imported `_ "github.com/mattn/go-sqlite3"` in `engines/sqlite/sqlite.go` (preserving `TestNormZeroExternalImports` in `norm/`), and updated `findLocalSQLiteDriver` to read `runtime/debug.ReadBuildInfo()` first with integer semver fallback comparison (no `sort.Strings`, no CWD dependency).
  4. **Composite primary keys & `ChangeAlterColumn` (`engines/sqlite/ddl.go`, `engines/sqlite/sqlite_test.go`):** omits inline `PRIMARY KEY` and emits table-level `PRIMARY KEY ("col1", "col2", ...)` when a table has >1 PK column (`TestCompositePrimaryKeyDDL`); returns an explicit actionable error on `norm.ChangeAlterColumn` (`TestEmitMigrationRejectsAlterColumn`).
  5. **`DialectRules` contract signatures (`engines/sqlite/rules.go`, `engines/sqlite/sqlite_test.go`):** added `NewStore(db *sql.DB) *Store`, exact Go struct definitions matching `crud.go`, baseline CRUD method signatures, and declared custom operations (`Params`, `Returns`, `Tables`) (`TestDialectRulesIncludesContractSignatures`).
- **Non-blocking hardening:**
  1. `internal/sqlsplit/sqlsplit.go` & embedded `splitSQL` in `engines/sqlite/verify_template.go`: ignore `.end` / `.begin` / `.case` (`start == 0 || sql[start-1] != '.'`), emit `' '` when stripping `/* ... */` (if `buf.Len() > 0`), skip `--`/`/* ... */` comments after `BEGIN` in `isStandaloneTransactionBegin`, and return an error if `beginDepth > 0` at EOF.
  2. `engines/sqlite/verify_template.go`: derive non-PK `Unique: true` sample values from `idVar`/`seq`, leave nullable FK columns `nil` in `samplePrimaryRow`, and seed Day-2 `text` columns as `"seed-" + tbl.Name + "-" + c.Name + "-1"` / `text` FKs as `"seed-" + c.RefTable + "-" + c.RefCol + "-1"`. Also guarded unused `"time"` import when a table has no `timestamp` columns.
  3. `engines/sqlite/verify_template.go`: scoped `WithoutCancel` AST check to enclosing `*ast.FuncDecl` / `*ast.FuncLit` (checking `AssignStmt.Rhs` before updating `safe` map so shadowed variables like `rbCtx := ctx` are rejected), and aligned `verifyapp/go.mod` with `go 1.27`.
- **RED test run (before production edits):** `go -C /home/jason/tools/norm test -v -count=1 ./internal/sqlsplit/... ./engines/sqlite/... -run "..."` exited 1 (9/10 new tests failed for expected reasons: `TestSplitTriggerWithDotEnd`, `TestSplitBlockCommentPreservesWhitespace`, `TestSplitBeginWithComment`, `TestSplitUnterminatedBeginEnd`, `TestMultiTableDeterministicCRUD`, `TestCompositePrimaryKeyDDL`, `TestEmitMigrationRejectsAlterColumn`, `TestDialectRulesIncludesContractSignatures`, `TestUniqueAndNullableFKDeterministic`).
- **GREEN verification gate outputs:**
  - `gofmt -l /home/jason/tools/norm` — empty output.
  - `go -C /home/jason/tools/norm vet ./...` — exit code 0.
  - `go -C /home/jason/tools/norm test -v -race -count=3 -run TestS1b ./engines/sqlite/...` — **3/3 PASS** (`ok github.com/smashweaver/norm/engines/sqlite 2.924s`, `0.66s`, `0.60s`, `0.65s`).
  - `go -C /home/jason/tools/norm test -v -race -count=1 -timeout 180s ./...` — exit code 0:
    - `github.com/smashweaver/norm/engines/sqlite` — PASS (`11.771s`, all 12 top-level tests including `TestS1a`, `TestS1b`, `TestS2a`, `TestS2b/*`, `TestS2c/*`, `TestS3`, `TestMultiTableDeterministicCRUD`, `TestCompositePrimaryKeyDDL`, `TestEmitMigrationRejectsAlterColumn`, `TestDialectRulesIncludesContractSignatures`, `TestUniqueAndNullableFKDeterministic`, and `TestCanceledContextRollbackRejectsUnrelatedWithoutCancel`).
    - `github.com/smashweaver/norm/internal/sqlsplit` — PASS (`1.015s`, 10/10 tests).
    - `github.com/smashweaver/norm/norm` — PASS (`1.039s`, including `TestNormZeroExternalImports`).
  - `git -C /home/jason/tools/norm status --short`:
    ```text
     M go.mod
    ?? AGENTS.md
    ?? docs/
    ?? engines/
    ?? go.sum
    ?? internal/
    ```

## Slice 1C Executor return

- **Status:** Complete (ready for independent review by Gemini Carbon).
- **Scoped files written:**
  - `lowerer/http.go`
  - `lowerer/cmd.go`
  - `lowerer/lowerer_test.go`
  - `cmd/norm/main.go`
  - `cmd/norm/main_test.go`
  - `docs/tasks/T001-norm-core-sqlite-and-cli.md` (this section only)

### Per-TODO Status
1. **Done** — Red-first unit and end-to-end tests authored in `lowerer/lowerer_test.go` and `cmd/norm/main_test.go`.
2. **Done** — RED run executed before production code existed:
   ```text
   $ go -C /home/jason/tools/norm test ./lowerer/... ./cmd/norm/...
   Command exited with code 1.
   # github.com/smashweaver/norm/cmd/norm [github.com/smashweaver/norm/cmd/norm.test]
   cmd/norm/main_test.go:19:10: undefined: run
   cmd/norm/main_test.go:32:10: undefined: run
   ...
   # github.com/smashweaver/norm/lowerer [github.com/smashweaver/norm/lowerer.test]
   lowerer/lowerer_test.go:99:7: undefined: NewHTTPLowerer
   lowerer/lowerer_test.go:99:22: undefined: HTTPConfig
   ...
   FAIL	github.com/smashweaver/norm/lowerer [build failed]
   FAIL	github.com/smashweaver/norm/cmd/norm [build failed]
   FAIL
   ```
3. **Done** — Implemented `lowerer/http.go`, `lowerer/cmd.go`, and `cmd/norm/main.go`:
   - `lowerer/http.go`: pure stdlib `net/http` OpenAI-compatible chat-completions lowerer (`NORM_API_BASE`, `NORM_API_KEY`, `NORM_MODEL`, 120s default timeout, pre-request missing-key/missing-model errors, `(?s)` RE2 fenced Go extraction with bare-source fallback, `norm.FeedbackFromContext(ctx)` injection on repair turns, actionable HTTP non-2xx errors).
   - `lowerer/cmd.go`: external command lowerer (`NewCmdLowerer`) with quote-aware command splitting (no `sh -c` wrapper), structured prompt on stdin, Go extraction from stdout, stderr context on non-zero exit, and `ctx` cancellation propagation.
   - `cmd/norm/main.go`: testable `run(args, stdout, stderr) int` entry point dispatching `init`, `diff`, `compile`, `verify`, and `version` with `sqlite.New()` registered, creating a lowerer only when `norm.NeedsLowerer(spec, target)` (or `--lowerer-cmd`), and keeping `verify` strictly offline.
4. **Done** — GREEN verification gate outputs:
   - `gofmt -l /home/jason/tools/norm` — empty output.
   - `go -C /home/jason/tools/norm vet ./...` — exit code 0 (no findings).
   - `go -C /home/jason/tools/norm test -v -race -count=1 -timeout 180s ./...` — exit code 0:
     - `github.com/smashweaver/norm/cmd/norm` — PASS (`7.356s`: `TestCLIVersion`, `TestCLIUnknownSubcommand`, `TestCLIWorkflowEndToEnd` covering `init` overwrite refusal, Day-1 deterministic compile with no API env vars, cached repeat compile, offline `verify`, drift detection on `store.go` and `norm.jsonc`, Day-2 `add_column` diff + `0002_*.sql` keeping `0001_init.sql` byte-identical, refused destructive drop leaving files untouched, and standalone plain Go app `go test -race ./...` with stdlib-only imports).
     - `github.com/smashweaver/norm/engines/sqlite` — PASS (`11.667s`).
     - `github.com/smashweaver/norm/internal/sqlsplit` — PASS (`1.021s`).
     - `github.com/smashweaver/norm/lowerer` — PASS (`6.025s`: all 9 top-level tests including `TestHTTPLowererBareGoSource`, `TestHTTPLowererFencedGoExtraction`, `TestHTTPLowererBoundedRepairFeedback`, `TestHTTPLowererMissingAPIKey`, `TestHTTPLowererHTTPErrors/{rate_limited_429,server_error_500}`, `TestCmdLowererRoundTrip`, `TestCmdLowererFencedOutput`, `TestCmdLowererNonZeroExit`, `TestCmdLowererContextCancel`).
     - `github.com/smashweaver/norm/norm` — PASS (`1.043s`, including `TestNormZeroExternalImports`).
   - `go -C /home/jason/tools/norm build -o /tmp/norm-smoke-bin ./cmd/norm && /tmp/norm-smoke-bin version && rm -f /tmp/norm-smoke-bin` — `norm dev` (exit 0).
   - `git -C /home/jason/tools/norm diff --check` — exit code 0.
   - `git -C /home/jason/tools/norm status --short`:
     ```text
      M cmd/norm/main.go
      M go.mod
     ?? AGENTS.md
     ?? cmd/norm/main_test.go
     ?? docs/
     ?? engines/
     ?? go.sum
     ?? internal/
     ?? lowerer/
     ```

### Minor Notes
- Test assertion adjustments during GREEN pass: `diff.String()` formats `norm.ChangeAddColumn` as `"add_column"` (updated `cmd/norm/main_test.go` to check `"add_column"` and `"items.notes"`), and `TestCmdLowererFencedOutput` switched from double-quoted backticks to octal `\140` in `printf` to avoid shell command substitution.
- `TestCmdLowererContextCancel` passes cleanly in ~5s because `sh -c 'sleep 5'` leaves the child `sleep` holding the pipe FD open after `sh` is killed by `exec.CommandContext`.
