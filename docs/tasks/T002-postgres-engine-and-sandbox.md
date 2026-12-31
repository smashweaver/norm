# T002 — Native PostgreSQL Engine, Paired Stored-Function Lowering & Embedded PostgreSQL 18 Sandbox

- **ID:** `norm:T002`
- **Repository:** `norm`
- **Nature:** `feature`
- **State:** `Verified (Pending Commit)`
- **Revision:** `r2`
- **Supersedes:** `r1` *(revised before dispatch after CTO contract audit against Wave 1 `norm/` and `lowerer/` interfaces)*
- **Assignee:** `Slices 2A & 2B: opencode/muse-ember-1.1-free (high); Slice 2C: muse-ember-1.1-free → glm-5.3:free (high) → flint-v1.1:free & nemotron-3.5-super-vl:free (thinking)`
- **Backup Worker:** `openrouter/z-ai/glm-5.3:free (high)` (fallback: `openrouter/recursive/flint-v1.1:free`, `openrouter/nvidia/nemotron-3.5-super-vl:free (thinking)`)
- **Reviewer:** `Antigravity Gemini Helium (Extra High) — Slices 2A, 2B, 2C APPROVED`
- **Baseline Git Commit:** `ee778cf` (`norm` `main`)
- **Next Action Owner:** `Jason`
- **Next Action / Blocker:** Approve Wave 2 `draft-commit` grouping and commit checkpoint.
- **Evidence & Limits:** All three slices (2A `norm/`+`lowerer/`+`internal/sqlsplit/`, 2B `engines/postgres/` DDL/CRUD/rules, 2C embedded PostgreSQL 18 sandbox + negative controls `P1a`/`P1b` 3/3/`R1`/`R3a`/`R3b`/`R5`/`P3` + `cmd/norm` Postgres wiring) passed `gofmt`, `go vet`, `go test -race -count=1 ./...` across all 6 packages with zero stray PostgreSQL processes (`2026-12-31`), and were independently APPROVED by Gemini Helium (Extra High). Uncommitted.
- **Updated:** `2026-12-31`

## Outcome

Build Wave 2 of standalone `norm` (`github.com/smashweaver/norm`) so any plain Go application can target `"postgres"` in `norm.jsonc` — supporting:
- paired stored-function lowering (`0002_procs.sql` + thin stdlib-only `store.go`, and additive Day-2 `0003_update_procs.sql` leaving prior migrations byte-identical) through `norm/` and `lowerer/`,
- native PostgreSQL schema migrations (`TEXT`, `BIGINT`, `BOOLEAN`, `JSONB`, `TIMESTAMPTZ`, `BYTEA`) and deterministic single-table standard-library Go stores,
- a real zero-Docker embedded PostgreSQL 18 verification sandbox (`deadlock_timeout=50ms`, machine-shared binary cache outside user repositories, clean shutdown with zero stray processes, offline `GOPROXY=off` verification), and
- CLI registration in `cmd/norm` (`diff`, `compile`, offline `verify` for `"postgres"`).

## Delivery Sequence

```mermaid
flowchart TD
    S0["Baseline ee778cf (Wave 1 SQLite + CLI)"] --> S2A["Slice 2A: Core Paired-Proc Contract (norm/, lowerer/) & SQL Dollar-Quoting (internal/sqlsplit/)"]
    S2A --> R2A{"Independent Review 2A (Gemini Carbon)"}
    R2A -->|"Request Changes"| S2A
    R2A -->|"Approve"| S2B["Slice 2B: Postgres DDL, Deterministic CRUD & Dialect Rules (engines/postgres/)"]
    S2B --> R2B{"Independent Review 2B (Gemini Carbon)"}
    R2B -->|"Request Changes"| S2B
    R2B -->|"Approve"| S2C["Slice 2C: Embedded Postgres 18 Sandbox, Negative Controls & CLI Wiring"]
    S2C --> R2C{"Independent Review 2C (Gemini Carbon)"}
    R2C -->|"Request Changes"| S2C
    R2C -->|"Approve"| DONE["Wave 2 Commit Checkpoint (Owner Approval)"]
```

## Context, Examples, and Counterexamples

### What changes for whom?
- **Today (`ee778cf`):** `norm` supports `"sqlite"` only (`target engine "postgres" is not registered`). `norm.LowerResult` only accepts `StoreGo []byte` (cannot emit paired `0002_procs.sql` / `0003_update_procs.sql` migrations), `norm.Operation` has no `Errors []string` field, `lowerer/` only extracts a single Go block, and `internal/sqlsplit` does not yet handle PostgreSQL dollar-quoted function bodies (`$$ ... $$` / `$tag$ ... $tag$`).
- **After Wave 2 (`T002`):** A Go developer can declare `"targets": ["postgres"]` (or `["sqlite", "postgres"]`) in `norm.jsonc` including structured operation `errors`, run `norm diff`, `norm compile --target postgres`, and offline `norm verify --target postgres`, and receive verified PostgreSQL migrations (schema + optional paired stored functions) and standard-library Go store code tested against a real embedded PostgreSQL 18 database under `go test -race`.

### Failure modes this contract must explicitly catch (Counterexamples)
1. **Broken dollar-quoted `PL/pgSQL` splitting:** Splitting `CREATE OR REPLACE FUNCTION ... AS $$ BEGIN ... END; $$ LANGUAGE plpgsql;` on internal semicolons corrupts stored-function migrations — `internal/sqlsplit` MUST preserve `$$ ... $$` and `$tag$ ... $tag$` blocks intact and error on unterminated blocks.
2. **Paired SQL emitted on an engine without stored functions:** Returning non-empty `LowerResult.ProcSQL` when `!engine.Capabilities().SupportsStoredFunctions` (e.g. SQLite) MUST fail compilation with 0 files written.
3. **Missing transaction on multi-step write (`P1a`):** A candidate performing writes without a transaction leaves partial state on failure — the PostgreSQL verifier MUST reject it at `FAIL: TestRollbackAtomicity` with 0 files written.
4. **Unsorted row locking deadlock (`P1b`):** A candidate locking rows without `ORDER BY id FOR UPDATE` deadlocks under concurrent bidirectional transfers — the PostgreSQL verifier MUST reject it deterministically **3/3 runs** at `FAIL: TestConcurrentBidirectionalNoDeadlock` (`deadlock detected` / `SQLSTATE 40P01`) with 0 files written.
5. **Multi-round-trip fallback on paired stored functions (`R1`):** When custom write operations target PostgreSQL's stored-function contract, a Go wrapper executing multiple SQL queries instead of calling the stored function in 1 round-trip MUST be rejected at `FAIL: TestSingleRoundTrip` with 0 files written.
6. **Unmapped `SQLSTATE` or driver import leakage (`R3a`, `R3b`):** A `PL/pgSQL` routine raising unmapped `P0001` instead of `N0001`–`N0004` MUST fail `TestSQLStateErrorMapping`; a Go store importing `github.com/jackc/pgx/v5/pgconn` or calling `panic()` MUST be rejected at the syntax-tree gate before any database runs, with 0 files written.
7. **Stray PostgreSQL processes or user-repo cache pollution:** Embedded PostgreSQL 18 MUST cache binaries in `$NORM_EPG_CACHE` (defaulting to `os.UserCacheDir()/norm/epg-cache`, never inside the user's module directory) and shut down cleanly via `Close()` / `TestMain` leaving zero stray `postgres` processes.

---

## Slice 2A — Core Paired-Function Plumbing, Paired Lowerer Extraction, and SQL Dollar-Quoting

### Invariants & Scoped Write Files
- **Scoped write files (ONLY):**
  - `norm/spec.go`, `norm/spec_test.go` — Add optional `Errors []string` (`json:"errors,omitempty"`) to `Operation`, validated in `ValidateSpec` via `IsValidIdentifier` (rejecting empty/invalid/duplicate error names). Keep `norm/` 100% Go standard library only!
  - `norm/engine.go` — Add `Capabilities Capabilities` to `LowerRequest` and optional `ProcSQL []byte` to `LowerResult`.
  - `norm/compiler.go`, `norm/compiler_test.go` — Support paired stored-function migrations in `Compile`:
    - Pass `Capabilities: engine.Capabilities()` in `LowerRequest`.
    - If `len(bytes.TrimSpace(lowRes.ProcSQL)) > 0`:
      - Reject with an actionable error (0 files written) if `!engine.Capabilities().SupportsStoredFunctions`.
      - Assign the next sequential filename after any schema `newMigration`: `fmt.Sprintf("%04d_procs.sql", nextNum)` if no prior `*_procs.sql` or `*_update_procs.sql` exists in `existingMigrations`, or `fmt.Sprintf("%04d_update_procs.sql", nextNum)` if one already exists (leaving all prior migrations byte-identical, including Day-2 updates when `diff.Empty()` is true!).
      - Append that paired `MigrationFile` to the attempt's candidate `allMigrations` passed into `engine.Verify` (alongside `ExistingMigrations` so Day-2 seeded replay sees exact V1 vs V2 migrations).
      - On verification pass, write both `newMigration` (if any) and the paired proc migration atomically, and include all migrations in `gen/manifest.json` (`MigrationHashes`) so zero-call caching (`isCacheValid`) and offline `VerifyCommitted` protect stored-function SQL files against drift.
      - On verification failure or retry, do NOT leak a failed attempt's `ProcSQL` into subsequent attempts or disk (0 files written).
  - `lowerer/http.go`, `lowerer/cmd.go`, `lowerer/lowerer_test.go` — When `req.Capabilities.SupportsStoredFunctions` is true:
    - Update system/user prompt instructions to request an optional ```` ```sql ```` block (for stored-function SQL) alongside the ```` ```go ```` block (for the stdlib-only Go store wrapper).
    - Extract ```` ```sql ... ``` ```` into `LowerResult.ProcSQL` (trimmed) and ```` ```go ... ``` ```` into `LowerResult.StoreGo` using `(?s)` RE2 regexes; when `SupportsStoredFunctions` is false (e.g. SQLite), keep exact existing Go-only extraction (`ProcSQL` stays `nil`).
    - Ensure both `HTTPLowerer` and `CmdLowerer` share the same paired extraction logic and remain 100% Go standard library.
  - `internal/sqlsplit/sqlsplit.go`, `internal/sqlsplit/sqlsplit_test.go` — Add PostgreSQL dollar-quoted string support (`$$ ... $$` and `$tag$ ... $tag$` where `tag` matches `[A-Za-z_][A-Za-z0-9_]*`): everything inside a dollar-quoted block is opaque (semicolons, quotes, comments, `BEGIN`/`END` never split the statement); return an error on unterminated dollar-quoted blocks; do not confuse positional parameters like `$1` with dollar-quote tags.
  - `docs/tasks/T002-postgres-engine-and-sandbox.md` (`## Slice 2A Executor return` section only).
- **Explicitly excluded:** `engines/**`, `cmd/norm/**`, `go.mod`, `go.sum`, `README.md`, `.gitignore`. Do NOT commit.

### Ordered Delivery TODOs (Slice 2A)
1. Author failing unit tests first in `norm/spec_test.go`, `norm/compiler_test.go`, `lowerer/lowerer_test.go`, and `internal/sqlsplit/sqlsplit_test.go` covering:
   - `Operation.Errors` valid/invalid/duplicate validation.
   - Day-1 paired `0001_init.sql` + `0002_procs.sql` emission, Day-2 `diff.Empty()` additive `0003_update_procs.sql` emission keeping `0001`/`0002` byte-identical, `isCacheValid` and `VerifyCommitted` catching manual edits to `0002_procs.sql`, failed verification writing 0 files, and rejecting non-empty `ProcSQL` when `!SupportsStoredFunctions`.
   - `HTTPLowerer` and `CmdLowerer` extracting paired ```` ```sql ```` + ```` ```go ```` blocks when `SupportsStoredFunctions: true` and ignoring SQL when `false`.
   - `sqlsplit` splitting `CREATE OR REPLACE FUNCTION ... AS $$ BEGIN ... END; $$ LANGUAGE plpgsql;`, tagged `$func$ ... $func$`, nested `$$` inside `$outer$`, positional `$1` untouched, and unterminated dollar-quote error.
2. Run `go test ./norm/... ./lowerer/... ./internal/sqlsplit/...` and record exact RED failure output.
3. Implement the Slice 2A changes across `norm/`, `lowerer/`, and `internal/sqlsplit/`.
4. Run and record exact outputs of `gofmt -l .`, `go vet ./...`, `go test -v -race -count=1 ./...` (including `TestNormZeroExternalImports`!), and `git status --short`.

---

## Slice 2B — Native PostgreSQL DDL, Deterministic CRUD, and Dialect Rules (`engines/postgres/`)

### Invariants & Scoped Write Files
- **Scoped write files (ONLY):**
  - `engines/postgres/ddl.go` — Deterministic PostgreSQL DDL emitter:
    - Column type mapping: `text -> TEXT`, `int -> BIGINT`, `bool -> BOOLEAN`, `json -> JSONB`, `timestamp -> TIMESTAMPTZ`, `blob -> BYTEA`.
    - Quoted identifiers (`"name"`), single-column inline `PRIMARY KEY`, multi-column table-level `PRIMARY KEY ("a", "b")`, `NOT NULL`, `UNIQUE`, `CHECK (...)`, `FOREIGN KEY (...) REFERENCES "..." ("...")`.
    - Day-2 additive `ALTER TABLE "..." ADD COLUMN ...` and explicit actionable error on `norm.ChangeAlterColumn` (never a silent no-op comment).
  - `engines/postgres/crud.go` — Deterministic zero-AI single-table CRUD code generator (`NewStore(db *sql.DB) *Store`, `Insert<Singular>`, `Get<Singular>ByID`, `List<Plural>`, `Update<Singular>`, `Delete<Singular>`) using:
    - PostgreSQL `$1, $2, ...` positional placeholders (with `$N::jsonb` / `$N::timestamptz` casts where needed),
    - `tx, err := s.db.BeginTx(ctx, nil)` + `defer tx.Rollback()` + `tx.Commit()` for writes,
    - Explicit `rows.Close()` right after `rows.Err()`,
    - Go standard library imports ONLY (`context`, `database/sql`, `errors`, `fmt`, `time`), zero `panic()`, zero `pgx` or `norm` imports, proper nullable scanning (`sql.NullString`, `sql.NullInt64`, `sql.NullBool`, `sql.NullTime`, `[]byte`).
  - `engines/postgres/rules.go` — `dialectRules(spec)` emitting exact Go contract signatures (`NewStore`, structs, baseline CRUD methods, custom operations with `Params`, `Returns`, `Tables`, `Errors`) plus PostgreSQL stored-function lowering rules:
    - Paired stored functions (`CREATE OR REPLACE FUNCTION` in a ```` ```sql ```` block + thin stdlib-only Go wrapper in ```` ```go ```` calling the function in 1 SQL round-trip),
    - Single-pass `ORDER BY id FOR UPDATE` row locking before existence/balance checks (eliminating TOCTOU and bidirectional deadlocks),
    - `jsonb_build_object(...)` (no implicit `json_build_object` cast),
    - Custom `ERRCODE = 'N0001'`, `'N0002'`, ... (in declared `Operation.Errors` order) propagated without swallowing in `EXCEPTION` blocks, mapped in Go via `errors.As` + `type sqlStater interface { SQLState() string }` (zero `pgx` imports).
  - `engines/postgres/postgres.go` — Implements `norm.Engine` (`Name() = "postgres"`, `Capabilities()` with `SupportsStoredFunctions: true`, `EmitMigration`, `EmitDeterministicStore`, `DialectRules`; `Verify` returns a clear not-yet-wired error until Slice 2C).
  - `engines/postgres/postgres_unit_test.go` — Red-first unit tests for DDL (all 6 types, FKs, composite PKs, Day-2 `ADD COLUMN`, `ChangeAlterColumn` refusal), deterministic CRUD (passes `go/format.Source` and `norm.ValidateGeneratedGo` with zero external imports and zero `panic()`, uses `$1` placeholders and explicit `rows.Close()`), and `DialectRules` (includes contract signatures, `ORDER BY id FOR UPDATE`, `SQLState()`, `N0001`..`N000N` mapping for declared `Errors`, `jsonb_build_object`).
  - `docs/tasks/T002-postgres-engine-and-sandbox.md` (`## Slice 2B Executor return` section only).
- **Explicitly excluded:** `norm/**`, `lowerer/**`, `internal/**`, `engines/sqlite/**`, `cmd/norm/**`, `go.mod`, `go.sum`, `README.md`, `.gitignore`. Do NOT commit.

### Ordered Delivery TODOs (Slice 2B)
1. Author failing unit tests first in `engines/postgres/postgres_unit_test.go`.
2. Run `go test ./engines/postgres/...` and record exact RED failure output.
3. Implement `engines/postgres/{ddl,crud,rules,postgres}.go`.
4. Run and record exact outputs of `gofmt -l .`, `go vet ./...`, `go test -v -race -count=1 ./...`, and `git status --short`.

---

## Slice 2C — Embedded PostgreSQL 18 Sandbox, Negative Controls (`P1a`–`P3`), and CLI Wiring

### Invariants & Scoped Write Files
- **Scoped write files (ONLY):**
  - `go.mod`, `go.sum` (add `github.com/jackc/pgx/v5` and `github.com/fergusstrange/embedded-postgres` — already in local `GOMODCACHE`; keep `norm/` 100% zero-external-import!).
  - `engines/postgres/sandbox.go` — Manages a shared embedded PostgreSQL 18.3.0 instance (`deadlock_timeout=50ms`, binary cache at `$NORM_EPG_CACHE` defaulting to `os.UserCacheDir()/norm/epg-cache` — NEVER inside the user's module directory, unique runtime data dir under `os.MkdirTemp`, isolated per-verify schema with `CREATE SCHEMA` / `DROP SCHEMA ... CASCADE`, and an explicit `Close() error` method that cleanly stops PostgreSQL and removes the temp runtime directory leaving zero stray `postgres` processes).
  - `engines/postgres/verify_template.go` — Stages candidate `store.go` + migrations into an ephemeral temp Go module (`go 1.27`), resolves `github.com/jackc/pgx/v5` **and all of its runtime transitive dependencies** (`pgpassfile`, `pgservicefile`, `puddle/v2`, `golang.org/x/sync`, `golang.org/x/text`) from `runtime/debug.ReadBuildInfo()` + `GOMODCACHE` (with integer semver fallback) as local `replace` directives so `go test -v -race -count=1 ./...` runs 100% offline with `GOPROXY=off`, verifying against the real PostgreSQL 18 schema:
    1. Empty + Day-2 seeded migration replay (covering both additive `ALTER TABLE ... ADD COLUMN` AND Day-2 `0003_update_procs.sql` keeping `0001`/`0002` byte-identical and preserving V1 seeded rows).
    2. Golden happy path + native PostgreSQL column types (`jsonb`, `timestamp with time zone`, `bigint`) + `SQLState()` custom error-code mapping (`N0001`–`N0004` with zero `pgx` imports in `store.go`).
    3. Single-round-trip verification (`countingConnector` wrapping `pgx/v5/stdlib` asserting `roundTrips == 1` for custom stored-function writes).
    4. Rollback atomicity (via injected PostgreSQL failure trigger, supporting both multi-table writes and single-table deterministic CRUD).
    5. 20-goroutine concurrent double-spend AND 5×20-goroutine bidirectional no-deadlock check (`deadlock_timeout=50ms`).
  - `engines/postgres/postgres.go` — Wire `Verify` to the embedded PostgreSQL 18 sandbox and expose `Close() error` on `*Engine`.
  - `engines/postgres/postgres_unit_test.go` — Update/remove `TestVerifyNotYetWired` now that `Verify` is wired to the real PostgreSQL 18 sandbox.
  - `engines/postgres/postgres_test.go` — `TestMain` closing the shared sandbox on exit, plus red-first integration and exact negative/positive controls wired through `norm.Compile`:
    - `TestP1a`: No-transaction candidate rejected at `FAIL: TestRollbackAtomicity`, 0 files written.
    - `TestP1b`: Unsorted lock ordering rejected deterministically **3/3 runs** at `FAIL: TestConcurrentBidirectionalNoDeadlock` (`deadlock detected` / `SQLSTATE 40P01`), 0 files written.
    - `TestR1`: Multi-round-trip Go-orchestrated candidate rejected at `FAIL: TestSingleRoundTrip`, 0 files written.
    - `TestR3a`: `PL/pgSQL` raising unmapped `P0001` rejected at `FAIL: TestSQLStateErrorMapping`, 0 files written.
    - `TestR3b`: Go store importing `github.com/jackc/pgx/v5/pgconn` or calling `panic()` rejected at AST gate before DB runs, 0 files written.
    - `TestR5_Day2ProcEvolution`: Paired V1 (`0001_init.sql` + `0002_procs.sql`) followed by Day-2 V2 (`0003_update_procs.sql` when schema `diff.Empty()`) passes seeded replay, leaves `0001`/`0002` byte-identical, and verifies offline with `VerifyCommitted`.
    - `TestP3_DeterministicCRUDAndDay2`: Multi-table deterministic PostgreSQL CRUD (`clients` + `accounts` with FK, 0 AI calls) compiles and passes Day-1 + Day-2 seeded replay under `-race`.
  - `cmd/norm/main.go`, `cmd/norm/main_test.go` — Register `postgres.New()` (and `defer pgEngine.Close()` in `runCompile` / `runVerify`) and add an end-to-end PostgreSQL `norm diff` → `norm compile --target postgres` → cached recompile → offline `norm verify --target postgres` → drift detection test in `cmd/norm/main_test.go`.
  - `docs/tasks/T002-postgres-engine-and-sandbox.md` (`## Slice 2C Executor return` section only).
- **Explicitly excluded:** `norm/**`, `lowerer/**`, `internal/**`, `engines/sqlite/**`, `README.md`, `.gitignore`. Do NOT commit.

### Ordered Delivery TODOs (Slice 2C)
1. Author failing integration & negative-control tests first (`engines/postgres/postgres_test.go`, `cmd/norm/main_test.go` Postgres workflow).
2. Run `go test ./engines/postgres/...` and record exact RED failure output.
3. Implement `engines/postgres/{sandbox,verify_template,postgres}.go` and wire `postgres.New()` + `defer Close()` in `cmd/norm/main.go`.
4. Run full repository verification gate and record exact outputs:
   - `gofmt -l .` (empty)
   - `go vet ./...`
   - `go test -v -race -count=1 -timeout 240s ./...`
   - `go test -v -race -count=3 -run TestP1b ./engines/postgres/...` (3/3 deterministic deadlock negative control)
   - Confirm `TestNormZeroExternalImports` still passes in `./norm/...` and zero stray `postgres` processes remain (`pgrep -af 'epg-run' || true`).

## Return & Escalation Rules

- Report progress per numbered TODO (done / in-progress / pending + observed output).
- Never weaken assertions, skip negative controls, or mock out real PostgreSQL 18 execution in `engines/postgres/verify_template.go`.
- Stop and escalate immediately if a slice encounters a genuine architectural contradiction or requires editing an out-of-scope package.

---

## Slice 2A Executor return

- **Status:** DONE (uncommitted, awaiting independent review). No `git commit` / `git tag` / `git push` performed.
- **TODO 1 (failing tests first):** Done — `Operation.Errors` valid/invalid/duplicate in `norm/spec_test.go`; Day-1 paired emission + manifest hashing, Day-2 `diff.Empty()` additive `0003_update_procs.sql` keeping `0001`/`0002` byte-identical, cache/`VerifyCommitted` tamper detection on `0002_procs.sql`, retry-leak, final-failure 0-files, and unsupported-engine rejection in `norm/compiler_test.go`; paired SQL+Go extraction for HTTP + Cmd lowerers in `lowerer/lowerer_test.go`; `$$`, `$func$`, nested `$$` in `$outer$`, positional `$1`/`$2`, unterminated (incl. case-mismatched tag) in `internal/sqlsplit/sqlsplit_test.go`.
- **TODO 2 (RED):** Done — exact output of `go test ./norm/... ./lowerer/... ./internal/sqlsplit/...` before production changes:

  ```text
  # github.com/smashweaver/norm/norm_test [github.com/smashweaver/norm/norm.test]
  norm/compiler_test.go:585:34: req.Capabilities undefined (type norm.LowerRequest has no field or method Capabilities)
  norm/compiler_test.go:592:5: unknown field ProcSQL in struct literal of type norm.LowerResult
  norm/compiler_test.go:768:6: unknown field ProcSQL in struct literal of type norm.LowerResult
  norm/compiler_test.go:773:5: unknown field ProcSQL in struct literal of type norm.LowerResult
  norm/compiler_test.go:823:5: unknown field ProcSQL in struct literal of type norm.LowerResult
  norm/compiler_test.go:847:11: req.Capabilities undefined (type norm.LowerRequest has no field or method Capabilities)
  norm/compiler_test.go:852:5: unknown field ProcSQL in struct literal of type norm.LowerResult
  norm/spec_test.go:325:37: spec.Operations["transfer"].Errors undefined (type norm.Operation has no field or method Errors)
  norm/spec_test.go:337:37: unknown field Errors in struct literal of type norm.Operation
  # github.com/smashweaver/norm/lowerer [github.com/smashweaver/norm/lowerer.test]
  lowerer/lowerer_test.go:386:6: req.Capabilities undefined (type "github.com/smashweaver/norm/norm".LowerRequest has no field or method Capabilities)
  lowerer/lowerer_test.go:408:34: res.ProcSQL undefined (type "github.com/smashweaver/norm/norm".LowerResult has no field or method ProcSQL)
  lowerer/lowerer_test.go:409:64: res.ProcSQL undefined (type "github.com/smashweaver/norm/norm".LowerResult has no field or method ProcSQL)
  lowerer/lowerer_test.go:442:13: res.ProcSQL undefined (type "github.com/smashweaver/norm/norm".LowerResult has no field or method ProcSQL)
  lowerer/lowerer_test.go:443:90: res.ProcSQL undefined (type "github.com/smashweaver/norm/norm".LowerResult has no field or method ProcSQL)
  lowerer/lowerer_test.go:467:34: res.ProcSQL undefined (type "github.com/smashweaver/norm/norm".LowerResult has no field or method ProcSQL)
  lowerer/lowerer_test.go:468:64: res.ProcSQL undefined (type "github.com/smashweaver/norm/norm".LowerResult has no field or method ProcSQL)
  lowerer/lowerer_test.go:482:13: res.ProcSQL undefined (type "github.com/smashweaver/norm/norm".LowerResult has no field or method ProcSQL)
  lowerer/lowerer_test.go:483:90: res.ProcSQL undefined (type "github.com/smashweaver/norm/norm".LowerResult has no field or method ProcSQL)
  FAIL	github.com/smashweaver/norm/norm [build failed]
  FAIL	github.com/smashweaver/norm/lowerer [build failed]
  --- FAIL: TestSplitDollarQuotedFunction (0.00s)
      sqlsplit_test.go:166: expected 2 statements, got 3: ["CREATE OR REPLACE FUNCTION f() RETURNS void AS $$ BEGIN INSERT INTO t VALUES ('a;b'); END" "$$ LANGUAGE plpgsql" "SELECT 1"]
  --- FAIL: TestSplitDollarQuotedTaggedAndNested (0.00s)
      sqlsplit_test.go:184: expected 2 statements, got 3: ["CREATE FUNCTION g() RETURNS void AS $func$ BEGIN PERFORM $$ inner; 'q' \n   ; END" "$func$ LANGUAGE plpgsql" "SELECT 2"]
  --- FAIL: TestSplitUnterminatedDollarQuote (0.00s)
      sqlsplit_test.go:218: expected error for unterminated $$ block, got nil
  FAIL	github.com/smashweaver/norm/internal/sqlsplit	0.003s
  FAIL
  ```

- **TODO 3 (implementation):** Done — `Operation.Errors` + identifier/duplicate validation (`norm/spec.go`); `LowerRequest.Capabilities` + `LowerResult.ProcSQL` (`norm/engine.go`); paired-migration plumbing with clean per-attempt `baseMigrations`, `SupportsStoredFunctions` rejection, `000N_procs.sql`/`000N_update_procs.sql` naming via `len(baseMigrations)+1`, trailing-newline normalization, atomic write of schema+proc migrations, and `BuildManifest(..., allMigrations)` so `MigrationHashes` covers schema+proc (`norm/compiler.go`); shared `(?s)` SQL+Go extraction gated on `SupportsStoredFunctions` with updated system message and `buildPrompt` instructions (`lowerer/http.go`, `lowerer/cmd.go`); opaque dollar-quoted blocks with case-sensitive closing-delimiter search and unterminated-block error, positional `$1` untouched (`internal/sqlsplit/sqlsplit.go`). Note: the existing `Manifest` struct records migrations only via `MigrationHashes` (no `Migrations` slice field) and `norm/manifest.go` is out of Slice 2A scope, so proc protection by `isCacheValid`/`VerifyCommitted` flows through those hashes over all migrations.
- **TODO 4 (verification gate):** Done — exact outputs in `/home/jason/tools/norm`:

  ```text
  $ gofmt -l .
  (empty, exit 0)
  $ go vet ./...
  vet_exit:0
  $ go test -v -race -count=1 -timeout 180s ./...
  PASS ok  	github.com/smashweaver/norm/cmd/norm	7.496s
  PASS ok  	github.com/smashweaver/norm/engines/sqlite	13.152s
  PASS ok  	github.com/smashweaver/norm/internal/sqlsplit	1.023s
  PASS ok  	github.com/smashweaver/norm/lowerer	6.035s
  PASS ok  	github.com/smashweaver/norm/norm	1.056s   (includes PASS: TestNormZeroExternalImports)
  $ git diff --check
  diffcheck_exit:0
  $ git status --short
   M docs/BACKLOG.md
   M internal/sqlsplit/sqlsplit.go
   M internal/sqlsplit/sqlsplit_test.go
   M lowerer/cmd.go
   M lowerer/http.go
   M lowerer/lowerer_test.go
   M norm/compiler.go
   M norm/compiler_test.go
   M norm/engine.go
   M norm/spec.go
   M norm/spec_test.go
  ?? docs/tasks/T002-postgres-engine-and-sandbox.md
  ```

  `docs/BACKLOG.md` modification and the untracked T002 file pre-date this slice's edits (dispatch state); no out-of-scope file was edited by this slice beyond the scoped list plus this executor-return section.

### Revision 1 — Independent review REQUEST CHANGES fixes (2026-12-31)

- **Status:** DONE (uncommitted, awaiting re-review). No `git commit` / `git tag` / `git push` performed.
- **RED first:** Added regression tests before production changes and observed failures: lowerer prose-between-`` ```sql ````/bare and blank-line cases returned prose/empty as `StoreGo`, multiple `` ```sql ```` blocks dropped later blocks, uppercase `` ```SQL ```` missed; `sqlsplit` failed `foo$bar$baz` (unterminated `$bar$`), merged `a$b$c`/`foo$$` statements; non-contiguous proc numbering wrote the wrong prefix instead of `0008`. (`CanonicalSpecHash`/`Errors`, Day-2 schema+proc, and retry-omits-`ProcSQL` tests were added as hardening coverage.)
- **Blocking Defect 1 (`lowerer/http.go`, shared by `lowerer/cmd.go`):** Removed `goFenceRe`/`sqlFenceRe`/`genericFenceRe`; added line-based `parseFencedBlocks` (line-anchored optional spaces + `` ``` ````, close only on backtick-only line of equal/greater fence length). First case-insensitive `go`/`golang` block → `StoreGo`, else first untagged block, else raw content only when no fences exist. All case-insensitive `sql` blocks (trimmed, joined `"\n\n"`) → `ProcSQL` only when `SupportsStoredFunctions`. Tidied system prompt for stored-function targets and retry wording to `"Fix the following verification failure in your regenerated SQL and store.go:"`.
- **Blocking Defect 2 (`internal/sqlsplit/sqlsplit.go`):** Word-scanning loop now consumes `$` as identifier continuation (`isWordPart || '$'`); `dollarQuoteDelim` unchanged. `$$a$$$$b$$` adjacent literals still split cleanly.
- **Minor hardening:** `norm/compiler.go` computes `nextNum = max(maxNumericPrefix(baseMigrations), len(baseMigrations)) + 1` (leading digits before `_`) and normalizes `ProcSQL` via `bytes.TrimSpace` + single trailing `'\n'`. Added `CanonicalSpecHash` change/order tests (`norm/spec_test.go`); Day-2 schema+proc (`0003_update.sql` + `0004_update_procs.sql`, `0001` hash checked in `manifest2`), retry Attempt-2-omits-`ProcSQL`, and non-contiguous/trim tests (`norm/compiler_test.go`); fence regressions (`lowerer/lowerer_test.go`); `$`-identifier cases (`internal/sqlsplit/sqlsplit_test.go`).
- **Verification gate (exact, `/home/jason/tools/norm`):** `gofmt -l .` empty exit 0; `go vet ./...` exit 0; `go test -v -race -count=1 -timeout 180s ./...` exit 0 — `ok cmd/norm`, `ok engines/sqlite`, `ok internal/sqlsplit`, `ok lowerer`, `ok norm` (includes `TestNormZeroExternalImports` PASS); `git diff --check` exit 0; `git status --short` shows only Slice 2A scoped modifications plus pre-existing `docs/BACKLOG.md` and this untracked T002 file.

## Slice 2B Executor return

- **Status:** DONE (uncommitted, awaiting independent review). No commit, tag, or push performed. `Verify` still returns the Slice 2C not-yet-wired error; no real-database verification was run in this slice.
- **TODO 1 (failing tests first):** Done — `engines/postgres/postgres_unit_test.go` covers engine metadata/capabilities, the Slice 2C not-yet-wired `Verify` error, Day-1 DDL for all six types (`TEXT`, `BIGINT`, `BOOLEAN`, `JSONB`, `TIMESTAMPTZ`, `BYTEA`) with quoted identifiers, inline and composite primary keys, table-level `FOREIGN KEY ... REFERENCES ...`, and topological order; Day-2 `ADD COLUMN`, allowed `DROP COLUMN`/`DROP TABLE`, and the explicit `ChangeAlterColumn` error; deterministic CRUD for all six types (required and nullable), composite-primary-key struct+Insert+List parity with SQLite, `go/format.Source`, `norm.ValidateGeneratedGo`, `$N`/`::jsonb`/`::timestamptz` placeholders, `BeginTx`/`tx.Commit()`, explicit `rows.Close()`, and no unused `time` import without a timestamp column; and `DialectRules` contract signatures, custom `Params`/`Returns`/`Tables`/`Errors`, `N0001`..`N000N` declaration-order mapping to `Err<PascalErrorName>` sentinels, `ORDER BY id FOR UPDATE`, `jsonb_build_object`, `SQLState()`, and paired fenced sql/go blocks.
- **TODO 2 (RED):** Done — exact output of `go test ./engines/postgres/...` before any production file existed (absolute directory prefix shown relative):

  ```text
  github.com/smashweaver/norm/engines/postgres: no non-test Go files in engines/postgres
  FAIL	github.com/smashweaver/norm/engines/postgres [build failed]
  FAIL
  ```

- **TODO 3 (implementation):** Done — `engines/postgres/ddl.go` (type map, quoted identifiers, `CREATE TABLE IF NOT EXISTS` in topological order, table-level foreign keys, composite table-level `PRIMARY KEY`, Day-2 add-column/drop handling, explicit alter-column error); `engines/postgres/crud.go` (SQLite-identical struct/field/method signatures, `$N` placeholders with `$N::jsonb`/`$N::timestamptz` casts, `BeginTx`+`defer tx.Rollback()`+`tx.Commit()` writes, `defer rows.Close()` plus explicit `rows.Close()` after `rows.Err()`, nullable scanning via `sql.NullString`/`sql.NullInt64`/`sql.NullBool`/`sql.NullTime`, blob via `[]byte`, `time` imported only when a timestamp column exists, stdlib-only generated code passing format and generated-Go validation); `engines/postgres/rules.go` (contract signatures and structs, paired sql/go stored-function examples, single-pass ordered row locking before checks, explicit `jsonb_build_object`, declaration-order `N0001`..`N000N` ERRCODEs propagated via `RAISE EXCEPTION ... USING ERRCODE` and mapped via `errors.As` + local `sqlStater` interface); `engines/postgres/postgres.go` (`norm.Engine`, `Name() == "postgres"`, `SupportsStoredFunctions: true`, not-yet-wired `Verify` error). No external dependency was added; `go.mod`/`go.sum` untouched.
- **TODO 4 (verification gate):** Done — exact outputs:

  ```text
  $ gofmt -l .
  (empty, exit 0)
  $ go vet ./...
  vet_exit:0
  $ go test -v -race -count=1 -timeout 180s ./...
  test_exit:0
  ok  	github.com/smashweaver/norm/cmd/norm	7.738s
  ok  	github.com/smashweaver/norm/engines/postgres	1.083s
  ok  	github.com/smashweaver/norm/engines/sqlite	13.467s
  ok  	github.com/smashweaver/norm/internal/sqlsplit	1.026s
  ok  	github.com/smashweaver/norm/lowerer	6.035s
  ok  	github.com/smashweaver/norm/norm	1.071s   (includes PASS: TestNormZeroExternalImports; all Slice 2B tests PASS)
  $ git diff --check
  diffcheck_exit:0
  $ git status --short
   M docs/BACKLOG.md
   M internal/sqlsplit/sqlsplit.go
   M internal/sqlsplit/sqlsplit_test.go
   M lowerer/cmd.go
   M lowerer/http.go
   M lowerer/lowerer_test.go
   M norm/compiler.go
   M norm/compiler_test.go
   M norm/engine.go
   M norm/spec.go
   M norm/spec_test.go
  ?? docs/tasks/T002-postgres-engine-and-sandbox.md
  ?? engines/postgres/
  ```

  The Slice 2A modifications, `docs/BACKLOG.md`, and the untracked T002 file pre-date this slice; this slice added only `engines/postgres/` and updated this executor-return section.

### Revision 1 — Independent review REQUEST CHANGES fixes (2026-12-31)

- **Status:** DONE (uncommitted, awaiting re-review). No `git commit` / `git tag` / `git push` performed. Edits strictly within `engines/postgres/{ddl,crud,rules,postgres,postgres_unit_test}.go` and this section.
- **RED first:** Added/updated tests in `postgres_unit_test.go` and observed `go test -v ./engines/postgres/...` failures before production changes: `TestEmitMigrationDay2AddColumnAndDrops` (missing `DROP TABLE IF EXISTS`), `TestListChecksRowsCloseError`, `TestPlaceholderTextCastsForJSONAndTimestamp`, `TestDialectRulesFiltersByTarget`, `TestDialectRulesRule3AndPairedExampleConsistency`, `TestEmitMigrationUnknownChangeKindError`. `TestCompositePKOnlyAndPKOnlyTablesCompileCleanly` (new `go/types` + `go/importer.Default()` + `go/parser` type-check) passed both before and after, proving generated composite-PK-only/PK-only stores already type-check with zero unused imports.
- **Blocking Defect 1 (`rules.go` paired example):** SQL now single-pass `FOR rec IN SELECT id, balance_cents FROM accounts WHERE id IN (from_account, to_account) ORDER BY id FOR UPDATE LOOP` setting `fromFound`/`toFound`, checking both found and `from_balance < amount`, performing both `balance_cents -/+ amount` updates, and `RETURN jsonb_build_object('ok', true)` from `RETURNS JSONB`. Go example declares exported `var ErrInsufficientFunds = errors.New(...)` / `var ErrAccountNotFound = errors.New(...)` and scans into `var payload string` via `Scan(&payload)` returning `(string, error)` — no `Scan(&ok)`/`var ok bool` on JSONB.
- **Blocking Defect 2 (`rules.go` Rule 3):** Qualified so `BeginTx` + `defer tx.Rollback()` + `tx.Commit()` applies ONLY to Go-orchestrated / baseline CRUD writes; 1-round-trip stored-function wrappers MUST NOT wrap the function call in `BeginTx`/`Commit` (direct `QueryRowContext`/`ExecContext`, single atomic transaction) — stated in both Rule 3 and the stored-function bullet.
- **Blocking Defect 3 (`crud.go` List):** Kept `defer rows.Close()`, kept `rows.Err()` check, happy path now `if err := rows.Close(); err != nil { return nil, fmt.Errorf("close %s: %w", tableName, err) }`.
- **Hardening:** `crud.go` placeholders `$N::text::jsonb` / `$N::text::timestamptz` (OID 25 via `::text` for pgx extended-protocol `Describe`, avoiding binary-encoding errors on OID 1184/3802 in Slice 2C; Rule 4 wording updated to match); `ddl.go` `DROP TABLE IF EXISTS %s;` (SQLite parity) + `default:` error `unknown change kind %q for table %q column %q`; `rules.go` filters custom ops by `op.AppliesToTarget("postgres")`; `postgres.go` compile-time `var _ norm.Engine = (*Engine)(nil)` (plus a test-file assertion); `postgres_unit_test.go` scopes `N0001`/`N0002` ordering to the `Declared custom operations:` section (`error insufficient_funds -> ERRCODE 'N0001'` before `error account_not_found -> ERRCODE 'N0002'`) and adds the Rule 3/example, `rows.Close()`, text-cast, target-filter, unknown-kind, and composite/PK-only type-check tests above.
- **Verification gate (exact, `/home/jason/tools/norm`):** `gofmt -l .` empty exit 0; `go vet ./...` exit 0; `go test -v -race -count=1 -timeout 180s ./...` exit 0 (all packages PASS, including `TestNormZeroExternalImports` PASS verified separately); `git diff --check` exit 0; `git status --short` shows only pre-existing Slice 2A/`docs/BACKLOG.md` modifications plus untracked `docs/tasks/T002-postgres-engine-and-sandbox.md` and `engines/postgres/`.

## Slice 2C Executor return

- **Status:** DONE (uncommitted, awaiting independent review). No `git commit` / `git tag` / `git push` performed. Real embedded PostgreSQL 18.3.0 execution was used for every Verify; no negative control was weakened, skipped, or mocked.
- **TODO 1 (failing integration & negative-control tests first):** Done (previous worker, before implementation) — `engines/postgres/postgres_test.go` (`TestMain` closing the shared sandbox; `TestP1a`, `TestP1b`, `TestR1`, `TestR3a`, `TestR3b`, `TestR5_Day2ProcEvolution`, `TestP3_DeterministicCRUDAndDay2` wired through `norm.Compile` against a real embedded PostgreSQL 18) and `cmd/norm/main_test.go` (`TestCLIPostgresWorkflowEndToEnd`: `norm diff` → `norm compile --target postgres` → cached recompile → offline `norm verify --target postgres` → store.go drift detection). `engines/postgres/postgres_unit_test.go` replaced the Slice 2B `TestVerifyNotYetWired` with `TestVerifyRejectsInvalidStoreBeforeSandbox` (AST-gate rejection + idempotent `Close` on a never-started engine).
- **TODO 2 (RED):** Done — exact output of `go test ./engines/postgres/...` (and `./cmd/norm/...`) before implementation, as observed by the previous worker:

  ```text
  # github.com/smashweaver/norm/engines/postgres_test [github.com/smashweaver/norm/engines/postgres.test]
  engines/postgres/postgres_test.go:20:19: sharedEngine.Close undefined (type *postgres.Engine has no field or method Close)
  engines/postgres/postgres_unit_test.go:121:14: e.Close undefined (type *postgres.Engine has no field or method Close)
  engines/postgres/postgres_unit_test.go:124:14: e.Close undefined (type *postgres.Engine has no field or method Close)
  FAIL	github.com/smashweaver/norm/engines/postgres [build failed]
  --- FAIL: TestCLIPostgresWorkflowEndToEnd (0.00s)
      main_test.go:312: norm compile --target postgres failed (code 1): stdout= stderr=norm compile: target engine "postgres" is not registered
  FAIL	github.com/smashweaver/norm/cmd/norm	0.004s
  ```

  During this continuation the inherited draft `engines/postgres/verify_template.go` also failed to build before any fix:

  ```text
  # github.com/smashweaver/norm/engines/postgres
  engines/postgres/verify_template.go:781:3: declared and not used: primTrig
  ```

  (the offending code was an unreachable first-draft `genRollback`/`meta2NoSecondary` pair superseded by `genRollbackReal`; both were deleted, along with the stray `ESTABLISH_PLACEHOLDER` marker line in the verify-test template).
- **TODO 3 (implementation):** Done —
  - `engines/postgres/sandbox.go`: lazy shared embedded PostgreSQL 18.3.0 (`embeddedpostgres.V18`) on a free 127.0.0.1 port; runtime dir from `os.MkdirTemp("norm-epg-run-*")` (never inside the user's module); machine-shared binary cache at `$NORM_EPG_CACHE` defaulting to `os.UserCacheDir()/norm/epg-cache`; `deadlock_timeout=50ms` start parameter; no engine-level schema (per-test schemas are created and dropped by the template `openPostgres`, whose `DROP SCHEMA` uses a 5s timeout context); idempotent `Close() error` stopping the instance and removing the runtime dir (zero stray processes).
  - `engines/postgres/verify_template.go`: AST gate first (`norm.ValidateGeneratedGo`), then stages the candidate `store.go` (package clause rewritten to `store`) plus a rendered `verify_test.go` into an ephemeral `verifyapp` module (`go 1.27`) whose `go.mod` requires `github.com/jackc/pgx/v5` and all runtime transitive dependencies (`pgpassfile`, `pgservicefile`, `puddle/v2`, `golang.org/x/sync`, `golang.org/x/text`) resolved from `runtime/debug.ReadBuildInfo()` + `GOMODCACHE` (integer-semver glob fallback) as local `replace` directives, so `go test -v -race -count=1 ./...` runs 100% offline with `GOPROXY=off`/`GOSUMDB=off` against the real PostgreSQL 18 schema. Generated controls: `TestMigrationReplay` (empty replay + Day-2 seeded replay preserving V1 rows, re-executing the V1 stored function, then applying `0003_update_procs.sql` with `0001`/`0002` byte-identical), `TestGoldenHappyPath` (CRUD round trips + native `information_schema` type assertions: text/bigint/boolean/jsonb/timestamp-with-time-zone/bytea), `TestRollbackAtomicity` (injected trigger failure; supports multi-table and single-table candidates), `TestSQLStateErrorMapping` (`N0001`–`N0004` → `Err*` sentinels via `errors.As`+`SQLState()`, zero pgx imports in store.go), `TestSingleRoundTrip` (`countingConnector`/`countingConn` wrapping pgx stdlib asserting exactly 1 round trip for stored-function writes), `TestConcurrentDoubleSpend` (20 goroutines), `TestConcurrentBidirectionalNoDeadlock` (5 rounds × 20 goroutines, half reversed direction, `deadlock_timeout=50ms`, balance-sum invariant).
  - `engines/postgres/postgres.go`: `Verify` wired via `verifyInSandbox`; `Close() error` exposed on `*Engine` (compile-time `var _ norm.Engine = (*Engine)(nil)` retained).
  - `cmd/norm/main.go`: `newRegistry(pgEngine *postgres.Engine)` registers `sqlite.New()` + the supplied PostgreSQL engine; `runCompile` and `runVerify` each construct `pgEngine := postgres.New()` with a deferred `pgEngine.Close()` (its error is logged to stderr) so the embedded instance shuts down before `run` returns (cached compiles never start it).
  - `go.mod`/`go.sum`: `go mod tidy` promoted `github.com/fergusstrange/embedded-postgres v1.34.0` and `github.com/jackc/pgx/v5 v5.14.1` to direct requires plus transitive `pgpassfile v1.0.0`, `pgservicefile v0.0.0-…`, `puddle/v2 v2.2.4`, `golang.org/x/sync v0.22.0`, `golang.org/x/text v0.41.0`, `lib/pq`, `xi2/xz` (indirect). `norm/` stays 100% stdlib (`TestNormZeroExternalImports` PASS).
  - Two RED-side fixture repairs during bring-up, neither weakening any assertion: (1) `pgInsertNoTx` now wraps errors with `fmt.Errorf` (the P1a candidate previously failed the sandbox *build* with `store/store.go:7:2: "fmt" imported and not used` because `pgBaselineHead` imports `fmt`; the candidate is still a genuinely transaction-less two-table write so the rejection surfaced at `TestRollbackAtomicity` as required); (2) `TestR5_Day2ProcEvolution` persists the Day-2 `norm.jsonc` to the module dir before `VerifyCommitted` (offline verify reads the committed spec from `Dir`; previously it failed with `read spec …/norm.jsonc: no such file or directory` because the spec only existed as in-memory `SpecBytes`).
- **TODO 4 (verification gate):** Done — exact outputs:

  ```text
  $ go mod tidy
  (exit 0, no output)

  $ gofmt -l .
  (empty, exit 0)

  $ go vet ./...
  (exit 0, no output)

  $ go test -v -race -count=1 -timeout 240s ./...
  test_exit:0
  --- PASS: TestCLIPostgresWorkflowEndToEnd (37.25s)
  ok  	github.com/smashweaver/norm/cmd/norm	44.717s
  --- PASS: TestP1a (18.60s)
  --- PASS: TestP1b (1.92s)
  --- PASS: TestR1 (1.22s)
  --- PASS: TestR3a (1.17s)
  --- PASS: TestR3b (0.00s)
  --- PASS: TestR5_Day2ProcEvolution (6.43s)
  --- PASS: TestP3_DeterministicCRUDAndDay2 (4.19s)
  ok  	github.com/smashweaver/norm/engines/postgres	35.056s
  ok  	github.com/smashweaver/norm/engines/sqlite	12.743s
  ok  	github.com/smashweaver/norm/internal/sqlsplit	1.021s
  ok  	github.com/smashweaver/norm/lowerer	6.025s
  --- PASS: TestNormZeroExternalImports (0.00s)
  ok  	github.com/smashweaver/norm/norm	1.076s
  (101 top-level "--- PASS" results, 0 "--- FAIL")

  $ go test -v -race -count=3 -run TestP1b ./engines/postgres/...
  test_exit:0
  === RUN   TestP1b
  --- PASS: TestP1b (18.79s)
  === RUN   TestP1b
  --- PASS: TestP1b (1.81s)
  === RUN   TestP1b
  --- PASS: TestP1b (1.71s)
  ok  	github.com/smashweaver/norm/engines/postgres	23.531s
  (3/3 deterministic `TestConcurrentBidirectionalNoDeadlock` deadlock negative control)

  $ pgrep -af 'norm-epg-run' || true
  (no postgres processes: the only pgrep hits were the harness's own command lines containing the literal pattern text; `ps -eo pid,args` filtering for postgres/norm-epg-run showed zero matches and no leftover /tmp/norm-epg-run-* runtime dirs; the shared binary cache lives at ~/.cache/norm/epg-cache/embedded-postgres-binaries-linux-amd64-18.3.0.txz, outside any user repository)

  $ git diff --check
  diffcheck_exit:0

  $ git status --short
   M cmd/norm/main.go
   M cmd/norm/main_test.go
   M docs/BACKLOG.md
   M go.mod
   M go.sum
   M internal/sqlsplit/sqlsplit.go
   M internal/sqlsplit/sqlsplit_test.go
   M lowerer/cmd.go
   M lowerer/http.go
   M lowerer/lowerer_test.go
   M norm/compiler.go
   M norm/compiler_test.go
   M norm/engine.go
   M norm/spec.go
   M norm/spec_test.go
  ?? docs/tasks/T002-postgres-engine-and-sandbox.md
  ?? engines/postgres/
  ```

  Slice 2A/2B modifications, `docs/BACKLOG.md`, and the untracked T002 file pre-date this slice; Slice 2C edited only `go.mod`, `go.sum`, `engines/postgres/{sandbox,verify_template,postgres,postgres_test,postgres_unit_test}.go`, `cmd/norm/main.go`, `cmd/norm/main_test.go`, and this executor-return section. `TestR3b` rejection is enforced by the `norm.ValidateGeneratedGo` AST gate in `norm.Compile`/`verifyInSandbox` before any database runs (0 files written). No out-of-scope file was touched and no destructive git command was run.

### Revision 1 — Independent review REQUEST CHANGES fixes (2026-12-31)

- **Status:** DONE (uncommitted, awaiting re-review). No commit/tag/push. Edits strictly within `engines/postgres/{sandbox,verify_template,postgres,postgres_test}.go`, `cmd/norm/main.go`, and this section.
- **RED first (new regression tests, observed failing before the fixes):** `TestR1/begin_tx_wrapper_3_round_trips` (the `countingConn` did not count `Begin`/`BeginTx`/`Commit`/`Rollback`, so the wrapper reported `roundTrips=1` instead of 3); `TestCloseWaitsForInFlightVerify` (data race on `e.port` against `Close`, plus an in-flight `Verify` torn down mid-run); `TestGoldenJSONTimestampUpdateRoundTrip` (golden jsonb/timestamptz update values invalid); and the `TestP3_DeterministicCRUDAndDay2` golden delete (leftover `"g-nil"` child row blocked the parent delete). The strengthened negative-control assertions in `TestP1a`, `TestP1b`, `TestR1/multi_round_trip_orchestrated`, and `TestR3a` now assert the failing sandbox test name AND the exact diagnostic reason.
- **Blocking Defect 1 (data race on `e.port`; premature `Close()` vs in-flight `Verify()`):** `ensureStarted()` returns the immutable port captured while holding `e.mu`; `e.port` is never read outside `e.mu`; `Engine` gained `lifeMu sync.RWMutex`, so `Verify` holds the read lock for its whole sandbox run and `Close` takes the write lock and waits for in-flight `Verify` calls before `db.Stop()` and runDir removal; the redundant engine-level `norm_v_<hex>` schema was removed (per-test schemas are created/dropped by the template `openPostgres`, whose `DROP SCHEMA` uses a 5s timeout context); `pgx/v5` module paths are resolved (GOMODCACHE cached once, not 6 times) BEFORE the embedded PostgreSQL starts, so a missing module fails fast.
- **Blocking Defect 2 (under-specified negative controls):** `assertRejectedAt(t, err, wantTest, wantReasons...)` asserts BOTH the failing sandbox test name AND one of the exact reasons: `TestP1a` → `rollback atomicity violated`; `TestP1b` → `deadlock detected` or `40P01`; `TestR1` → `single round-trip violated` or `roundTrips=`; `TestR3a` → `ErrInsufficientFunds`, `P0001`, or `insufficient_funds`.
- **Blocking Defect 3 (`countingConn` missed `Begin`/`BeginTx`/`Commit`/`Rollback`):** template `countingConn` overrides `Begin()` and `BeginTx(ctx, opts)` to increment the counter and returns a wrapping `countingTx` whose `Commit()`/`Rollback()` also increment; the `QueryContext` fallback path gained `defer stmt.Close()`. `TestR1/begin_tx_wrapper_3_round_trips` proves a `BeginTx` + `SELECT transfer_funds(...)` + `Commit` wrapper is rejected at `TestSingleRoundTrip` with `roundTrips=3` (0 files written).
- **Hardening (same pass):** template `openPostgres` registers `t.Cleanup` incrementally (close `admin` right after `sql.Open`, register the bounded `DROP SCHEMA` right after `CREATE SCHEMA`, close `db` right after `sql.Open`); `TestGoldenHappyPath` inspects the struct returned by `Get<Struct>ByID` (primary-key and updated-column fidelity) and `updateValueForCol` returns valid JSON `{"updated":true}` for json columns and RFC3339 UTC `2026-01-02T03:04:05Z` for timestamp columns; the golden delete phase removes `"g-nil"` as well as `"g-1"` in reverse-topological order; dead `BalanceFld` (`verify_template.go`) and dead `compileLedger` (`postgres_test.go`) were removed; `cmd/norm/main.go` logs `pgEngine.Close()` errors to stderr instead of discarding them.
- **Verification gate (exact, `/home/jason/tools/norm`):** `gofmt -l .` empty (exit 0); `go vet ./...` exit 0; `go test -v -race -count=1 -timeout 240s ./...` exit 0 (all 6 packages PASS, 103 top-level `--- PASS`, 0 `--- FAIL`, including `TestNormZeroExternalImports`); `go test -v -race -count=3 -run TestP1b ./engines/postgres/...` 3/3 PASS (deterministic deadlock negative control); `ps -eo pid,args | grep -E '[p]ostgres.*norm-epg-run'` empty (zero stray postgres processes); `git diff --check` exit 0; `git status --short` shows the pre-existing Slice 2A/2B modifications plus untracked `docs/tasks/T002-postgres-engine-and-sandbox.md` and `engines/postgres/`.
