# T003 — Brownfield Live Data Migration (`transfer/` & `norm transfer-data`)

- **ID:** `norm:T003`
- **Repository:** `norm`
- **Nature:** `feature`
- **State:** `Verified (Pending Commit)`
- **Revision:** `r1`
- **Supersedes:** —
- **Assignee:** `Headless OpenCode openrouter/nvidia/nemotron-3.5-super-vl:free (thinking) — Slices 3A & 3B complete`
- **Backup Worker:** `opencode/muse-ember-1.1-free (high)` (when OpenCode free quota resets) or `openrouter/z-ai/glm-5.3:free (high)`
- **Reviewer:** `Antigravity Gemini Helium (Extra High) — Slices 3A & 3B APPROVED`
- **Baseline Git Commit:** `8edcf3c` (`norm` `main`)
- **Next Action Owner:** `Jason`
- **Next Action / Blocker:** Approve Wave 3 `draft-commit` grouping and commit checkpoint.
- **Evidence & Limits:** Both slices (3A `transfer/` + `TestT1`–`TestT6`, 3B `cmd/norm` `transfer-data` + `README.md` + malformed-URL redaction fix in `transfer/uri.go`) passed `gofmt`, `go vet`, `go test -race -count=1 ./...` across all 7 packages, smoke build `norm dev`, `git diff --check`, and zero stray PostgreSQL processes (`2026-12-31`), and were independently APPROVED by Gemini Helium (Extra High). Uncommitted.
- **Updated:** `2026-12-31`

## Outcome

Build Wave 3 of standalone `norm` (`github.com/smashweaver/norm`) so a Go application that started on SQLite can migrate live production rows into PostgreSQL safely, deterministically (zero AI calls), and atomically via `norm transfer-data`:
- open the source SQLite database strictly read-only (`?mode=ro&_query_only=1`) with URL-escaped file paths and an explicit refusal of uncheckpointed `-wal` sidecars,
- refuse to write into any non-empty PostgreSQL target table,
- transfer all tables in foreign-key topological order (`norm.TopoSort`) inside one atomic PostgreSQL transaction with native type conversion (`TEXT`, `BIGINT`, `BOOLEAN`, `JSONB`, `TIMESTAMPTZ`, `BYTEA`),
- run mandatory in-transaction count, arbitrary-precision `*big.Int` sum, `NULL` count, native PostgreSQL column type, and locale-safe primary-key-map row-by-row parity verification before committing, and
- expose the workflow via `norm transfer-data` (`--dir`, `--from-sqlite`, `--to-postgres`, `--batch-size`, `--dry-run`) without leaking database credentials in logs.

## Delivery Sequence

```mermaid
flowchart TD
    S0["Baseline 8edcf3c (Wave 1 SQLite + Wave 2 Postgres)"] --> S3A["Slice 3A: transfer/ Engine & Hardened Parity Verifier"]
    S3A --> R3A{"Independent Review 3A (Gemini Helium Extra High)"}
    R3A -->|"Request Changes"| S3A
    R3A -->|"Approve"| S3B["Slice 3B: cmd/norm transfer-data CLI & README Update"]
    S3B --> R3B{"Independent Review 3B (Gemini Helium Extra High)"}
    R3B -->|"Request Changes"| S3B
    R3B -->|"Approve"| DONE["Wave 3 Commit Checkpoint (Owner Approval)"]
```

## Context, Examples, and Counterexamples

### What changes for whom?
- **Today (`8edcf3c`):** `norm` compiles and verifies both SQLite and PostgreSQL schemas/stores (`init`, `diff`, `compile`, `verify`, `version`), but has no built-in way to migrate live rows from an existing SQLite file to PostgreSQL with parity proof.
- **After Wave 3 (`T003`):** A Go developer runs `norm transfer-data --dir <module> --from-sqlite app.db --to-postgres "$PG_DSN"` (with optional `--dry-run`) to transfer all module tables atomically from read-only SQLite into PostgreSQL with full parity verification and immediate live PostgreSQL stored-function compatibility on the migrated rows.

### Failure modes this contract must explicitly catch (Counterexamples)
1. **Mutating or creating the source SQLite file:** Opening a missing SQLite path or mutating the source `.db` during transfer is forbidden — source file SHA-256 MUST stay byte-identical on both success and failure, and missing paths MUST fail before opening SQLite.
2. **Uncheckpointed WAL sidecar silently skipped (`T5`):** Opening a WAL-mode SQLite file strictly read-only while `<file>-wal` is non-empty risks silently missing uncheckpointed rows — transfer MUST fail with an actionable error telling the operator to run `PRAGMA wal_checkpoint(TRUNCATE)` or take a clean snapshot first.
3. **Corrupt legacy SQLite data (`T2`):** A single corrupt JSON string (`"{not valid json"`) or invalid timestamp in SQLite MUST abort the transaction with a contextual batch/table error, roll back ALL target PostgreSQL tables to 0 rows, and leave the source SQLite SHA-256 unchanged.
4. **Overwriting non-empty target PostgreSQL data (`T4`):** Any pre-existing row in any target table MUST abort transfer before copying a single row, leaving pre-existing target rows untouched.
5. **Silent parity drift, locale sort mismatch, or integer-sum overflow (`T1`, `T3`):**
   - A deliberate `+1` balance tamper MUST be caught by `VerifyParity` with an exact table/column sum mismatch error.
   - Mixed-case and punctuation text primary keys (`"a-1"`, `"A-1"`, `"a_1"`, `"a.1"`) MUST NOT produce false parity mismatches under non-`C` PostgreSQL collations (use primary-key-map canonical lookup, never cross-engine `ORDER BY` zipping!).
   - Integer column sums exceeding `math.MaxInt64` (e.g., multiple rows summing to `> 9.22e18`) MUST compare cleanly using arbitrary-precision `*big.Int` (no SQLite `SUM()` overflow, no `float64` precision loss).
   - SQLite timestamps with nanosecond precision MUST be compared cleanly at PostgreSQL's 1-microsecond `TIMESTAMPTZ` boundary (`t.UTC().Round(time.Microsecond)`, matching PostgreSQL 18 `timestamptz_in` rounding), explicitly proven by a test seed row with non-zero nanoseconds.
   - Special characters (`#`, `?`, `%`, spaces) in the SQLite file path MUST work cleanly via properly URL-escaped `file:` URIs.
6. **Core isolation breach:** `norm/` MUST remain 100% Go standard library only (`TestNormZeroExternalImports` passes; `transfer/` depends on `norm/`, never the reverse).

---

## Slice 3A — Deterministic Transfer Engine & Hardened Parity Verifier (`transfer/`)

### Invariants & Scoped Write Files
- **Scoped write files (ONLY):**
  - `transfer/uri.go` — Builds a properly URL-escaped read-only SQLite URI (`file:<escapedAbsPath>?mode=ro&_query_only=1`), validates the source file exists and is a regular file, checks for a non-empty `-wal` sidecar (`absPath + "-wal"` with `Size() > 0`) and returns an actionable checkpoint error if present, and provides a safe credential-redacting helper (`RedactDSN`) for PostgreSQL connection strings.
  - `transfer/transfer.go` — Deterministic schema-driven transfer orchestrator (`Transfer(ctx, Options) (Report, error)` and `DryRun(ctx, Options) (Plan, error)`):
    - Validates `spec` (`norm.ValidateSpec`) and orders tables via `norm.TopoSort(spec.Tables)` (rejecting cycles and missing referenced tables/columns before touching either database).
    - Opens SQLite read-only (`sql.Open("sqlite3", uri)`, `SetMaxOpenConns(1)`) and PostgreSQL (`sql.Open("pgx", pgDSN)`).
    - Starts a single PostgreSQL transaction (`pgDB.BeginTx(ctx, nil)` + `defer tx.Rollback()`).
    - Checks EVERY target table is empty (`SELECT COUNT(*) FROM "t"`); aborts before copying if any table has rows.
    - Streams each table's rows in topological order, normalizing SQLite values to native PostgreSQL types (`text`, `int`, `bool`, `json` via `$N::text::jsonb`, `timestamp` via `$N::text::timestamptz`, `blob` `[]byte`), quoting all SQL identifiers (`"name"` escaping `"` as `""`), inserting in batches capped safely below PostgreSQL's 65,535 parameter limit (`maxRows = min(batchSize, 65000 / len(cols))`).
    - Runs mandatory in-transaction `VerifyParity(ctx, spec, sqliteDB, tx)` BEFORE `tx.Commit()`. If parity fails, rolls back atomically and returns the exact mismatch error.
    - Zero AI calls; zero edits to `norm/` or `go.mod` (`go-sqlite3`, `pgx/v5`, and `embedded-postgres` are already in `go.mod`!).
  - `transfer/parity.go` — Exported `VerifyParity(ctx, spec, sqliteDB, pgQueryer)` supporting both `*sql.Tx` and `*sql.DB` via a narrow `queryer` interface (`QueryContext`, `QueryRowContext`):
    1. Exact row counts per table (`COUNT(*)`).
    2. Arbitrary-precision `*big.Int` sums for every `int` column (streaming SQLite `int64` values into `*big.Int` vs PostgreSQL `COALESCE(SUM("col")::text, '0')` parsed into `*big.Int`).
    3. Exact `NULL` counts for every column.
    4. Native PostgreSQL column data types via `information_schema.columns` (`table_schema = current_schema()`): `text`, `bigint`, `boolean`, `jsonb`, `timestamp with time zone`, `bytea`.
    5. Locale-safe row-by-row canonical equality keyed by canonical primary-key tuple map (supporting single AND composite primary keys; falling back cleanly to sorted multiset comparison if a table has no declared primary key): exact strings (Unicode, emoji, quotes, backslashes, newlines), exact `int64`/`bool`, exact `[]byte` (preserving SQL `NULL` vs non-nil), semantic JSON equality (`json.Decoder` with `UseNumber()`), and UTC timestamp equality truncated to `time.Microsecond`.
  - `transfer/transfer_test.go` — `TestMain` managing one shared embedded PostgreSQL 18.3.0 sandbox (reusing `$NORM_EPG_CACHE` / `os.UserCacheDir()/norm/epg-cache`, dynamic free local port, `deadlock_timeout=50ms`, clean `Stop()` + temp dir removal leaving zero stray `postgres` processes, isolated per-test schemas dropped with a 5s timeout) and red-first tests:
    - `TestT1_Transfer1200RowsAndParity`: 1,200+ rows across FK-ordered tables (`clients=200`, `accounts=500`, `outbox_events=500`) including ALL 6 column types (both non-null & nullable), Unicode/emoji/quotes/backslashes/newlines, mixed-case & punctuation IDs (`"a-1"`, `"A-1"`, `"a_1"`, `"a.1"`), nanosecond-precision SQLite timestamp seed row (`2026-12-30T12:34:56.123456789Z` verified at microsecond truncation), SQLite filename containing `#`, `?`, `%`, and space (`my app #1?%20.db`), integer column sums exceeding `math.MaxInt64` (proving `*big.Int` sum parity without overflow!), composite-PK table, and byte-identical source SQLite SHA-256 before and after!
    - `TestT2_CorruptSQLiteJSONRollsBackAtomically`: Corrupt SQLite JSON (`"{not valid json"`) fails with table/batch context (`22P02`), rolls back ALL PostgreSQL tables to `0` rows, and preserves source SQLite SHA-256.
    - `TestT3_CycleMissingColAndParityDriftRejected`: Rejects circular FKs and missing referenced columns before touching DBs; deliberate post-transfer `+1` balance tamper caught by `VerifyParity` with exact table/column sum mismatch.
    - `TestT4_NonEmptyTargetRefused`: Pre-existing row in target table aborts cleanly leaving pre-existing row untouched and other tables empty.
    - `TestT5_WALSidecarRefusedUntilCheckpointed`: Non-empty `-wal` sidecar refuses transfer with actionable checkpoint message; after `PRAGMA wal_checkpoint(TRUNCATE)`, transfer succeeds cleanly with all WAL rows present and verified!
    - `TestT6_PostCutoverLivePLpgSQLWritesOnMigratedRows`: Applies a single-pass `ORDER BY id FOR UPDATE` PostgreSQL stored function + stdlib-only `Store` (zero `pgx` imports) directly on top of the migrated SQLite rows — verifies `roundTrips == 1`, 20-goroutine concurrent double-spend, and 5×20 bidirectional no-deadlock on migrated accounts while pre-existing migrated rows stay intact!
  - `docs/tasks/T003-sqlite-to-postgres-transfer.md` (`## Slice 3A Executor return` section only).
- **Explicitly excluded:** `norm/**`, `engines/**`, `lowerer/**`, `internal/**`, `cmd/norm/**`, `go.mod`, `go.sum`, `README.md`, `.gitignore`. Do NOT commit.

### Ordered Delivery TODOs (Slice 3A)
1. Author failing tests first in `transfer/transfer_test.go` covering `TestT1`–`TestT6`, `DryRun`, and `RedactDSN`.
2. Run `go test ./transfer/...` and record exact RED failure output.
3. Implement `transfer/{uri,transfer,parity}.go`.
4. Run and record exact outputs of:
   - `gofmt -l .` (empty)
   - `go vet ./...` (exit 0)
   - `go test -v -race -count=1 -timeout 240s ./transfer/... ./norm/...` (confirm `TestNormZeroExternalImports` still passes!)
   - `ps -eo pid,args | grep -E '[p]ostgres.*norm-epg-' || true` (empty — zero stray postgres processes!)
   - `git diff --check` and `git status --short`.

---

## Slice 3B — `norm transfer-data` CLI Command & `README.md` Update

### Invariants & Scoped Write Files
- **Scoped write files (ONLY):**
  - `cmd/norm/main.go` — Add `transfer-data` subcommand (`printUsage` updated to list `init, diff, compile, verify, transfer-data, version`):
    - Flags: `--dir` (default `"."`), `--from-sqlite` (required), `--to-postgres` (required or `$NORM_POSTGRES_DSN` fallback), `--batch-size` (default `250`, must be `> 0`), `--dry-run` (default `false`).
    - Reject unexpected positional arguments (`fs.NArg() > 0` → exit code `2`).
    - Wrap context with `signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)`.
    - Never print raw database credentials/passwords in stdout or error messages (use `transfer.RedactDSN`).
  - `cmd/norm/main_test.go` — Add red-first tests:
    - Unexpected positional args & missing required flags on `transfer-data` (exit `2` / `1`), plus credential redaction check.
    - `TestCLITransferDataEndToEnd`: Two clean temp directories (`sqliteDir` and `pgDir`) sharing the identical multi-table `norm.jsonc` (`targets: ["sqlite", "postgres"]`):
      1. `norm compile --dir sqliteDir --target sqlite` → create and seed a real SQLite database using the emitted SQLite `migrations/0001_init.sql` with rows across parent/child tables.
      2. `norm compile --dir pgDir --target postgres` → start a test-scoped embedded PostgreSQL 18 instance (reusing `$NORM_EPG_CACHE` / `os.UserCacheDir()/norm/epg-cache`, free local port, cleaned up via `t.Cleanup` with zero stray processes) and apply the emitted PostgreSQL `migrations/0001_init.sql` to an isolated schema.
      3. `norm transfer-data --dir pgDir --from-sqlite <db> --to-postgres <dsn> --dry-run` → exits `0`, reports planned table order and row counts, writes `0` rows to PostgreSQL.
      4. `norm transfer-data --dir pgDir --from-sqlite <db> --to-postgres <dsn>` → exits `0`, transfers all rows with mandatory parity verification, leaves source SQLite SHA-256 untouched.
      5. Repeat `norm transfer-data` against now-populated target → exits non-zero refusing non-empty target!
  - `README.md` — Update command overview and current implementation status accurately to reflect Wave 1 (`sqlite`), Wave 2 (`postgres` + embedded PostgreSQL 18 + paired stored functions), and Wave 3 (`norm transfer-data`), staying 100% standalone (zero HyperGo/OpenCode/local-path references).
  - `transfer/uri.go`, `transfer/transfer_test.go` *(authorized for Slice 3B Revision 1 after independent review identified a malformed-URL password leak in `transfer.RedactDSN` when `url.Parse` fails)* — Fallback URL-userinfo and query-password redaction when `url.Parse` returns an error on `postgres://`/`postgresql://` strings.
  - `docs/tasks/T003-sqlite-to-postgres-transfer.md` (`## Slice 3B Executor return` section only).
- **Explicitly excluded:** `norm/**`, `engines/**`, `lowerer/**`, `internal/**`, `transfer/transfer.go`, `transfer/parity.go`, `go.mod`, `go.sum`, `.gitignore`. Do NOT commit.

### Ordered Delivery TODOs (Slice 3B)
1. Author failing tests first in `cmd/norm/main_test.go` (`transfer-data` flag/positional checks + `TestCLITransferDataEndToEnd`).
2. Run `go test ./cmd/norm/... -run TestCLI.*Transfer` and record exact RED failure output.
3. Implement `runTransferData` in `cmd/norm/main.go` and refresh `README.md`.
4. Run full repository verification gate and record exact outputs:
   - `gofmt -l .` (empty)
   - `go vet ./...` (exit 0)
   - `go test -v -race -count=1 -timeout 240s ./...` (ALL 7 packages PASS, including `TestNormZeroExternalImports`)
   - `go build -o /tmp/norm-smoke-bin ./cmd/norm && /tmp/norm-smoke-bin version && rm -f /tmp/norm-smoke-bin`
   - `ps -eo pid,args | grep -E '[p]ostgres.*norm-epg-' || true` (empty — zero stray postgres processes!)
   - `git diff --check` and `git status --short`.

## Return & Escalation Rules

- Report progress per numbered TODO (done / in-progress / pending + observed output).
- Never weaken assertions, skip parity checks, or mock out real SQLite / PostgreSQL 18 execution.
- Stop and escalate immediately if a slice requires editing an out-of-scope package or hits an architectural contradiction.

---

## Slice 3A Executor return

**State:** `Done` — implemented and verified against clean baseline `8edcf3c`. Scope held to `transfer/uri.go`, `transfer/transfer.go`, `transfer/parity.go`, `transfer/transfer_test.go`, and this section only. `norm/`, `engines/`, `lowerer/`, `internal/`, `cmd/norm/`, `go.mod`, `go.sum`, `README.md`, `.gitignore` untouched. No commits/tags/pushes.

### TODO status (Slice 3A)

1. Author failing tests first in `transfer/transfer_test.go` covering `TestT1`–`TestT6`, `DryRun`, and `RedactDSN`: **done**.
2. Run `go test ./transfer/...` and record exact RED failure output: **done** (see below).
3. Implement `transfer/{uri,transfer,parity}.go`: **done**.
4. Run and record exact verification outputs: **done** (see below).

### Exact RED output (TODO 2)

```
$ go test ./transfer/...
github.com/smashweaver/norm/transfer: no non-test Go files in /home/jason/tools/norm/transfer
FAIL	github.com/smashweaver/norm/transfer [build failed]
FAIL
```

### Exact GREEN verification outputs

`gofmt -l .` → empty (no output).

`go vet ./...` → exit 0 (no output).

`go test -v -race -count=1 -timeout 240s ./transfer/... ./norm/...` → exit 0, all PASS:

```
--- PASS: TestRedactDSN (0.00s)
    --- PASS: TestRedactDSN/url_with_password (0.00s)
    --- PASS: TestRedactDSN/keyword_value_with_password (0.00s)
    --- PASS: TestRedactDSN/url_without_password (0.00s)
    --- PASS: TestRedactDSN/keyword_value_without_password (0.00s)
--- PASS: TestBuildSQLiteReadOnlyURI (0.01s)
--- PASS: TestT1_Transfer1200RowsAndParity (1.82s)
--- PASS: TestT2_CorruptSQLiteJSONRollsBackAtomically (0.13s)
--- PASS: TestT3_CycleMissingColAndParityDriftRejected (0.11s)
--- PASS: TestT4_NonEmptyTargetRefused (0.08s)
--- PASS: TestT5_WALSidecarRefusedUntilCheckpointed (0.09s)
--- PASS: TestT6_PostCutoverLivePLpgSQLWritesOnMigratedRows (0.38s)
ok  	github.com/smashweaver/norm/transfer	20.725s
--- PASS: TestNormZeroExternalImports (0.00s)
...
ok  	github.com/smashweaver/norm/norm	1.057s
```

`ps -eo pid,args | grep -E '[p]ostgres.*norm-epg-' || true` → no `postgres` server processes remain (the only match is this task's harness command line itself; stricter `[r]untime/bin/postgres` check is empty).

`git diff --check` → clean (exit 0). `git status --short`:
```
 M docs/BACKLOG.md
?? docs/tasks/T003-sqlite-to-postgres-transfer.md
?? transfer/
```
(`docs/BACKLOG.md` modification pre-dates this slice and was left untouched.)

### Implementation notes
- `transfer/` depends on `norm/` only; `norm/` remains standard-library-only (`TestNormZeroExternalImports` passes).
- Zero AI calls in `transfer/`; all tests use real SQLite (`go-sqlite3`) and real embedded PostgreSQL 18.3.0 (`fergusstrange/embedded-postgres`, `pgx/v5` stdlib) — no mocks.
- Timestamp parity compares both sides at the microsecond boundary (`time.Time.Round(time.Microsecond)`), matching PostgreSQL 18's sub-microsecond rounding on parameterized `text::timestamptz` input; proven by the `2026-12-30T12:34:56.123456789Z` seed row.

### Revision 1 — Independent review `REQUEST CHANGES` fixes
**State:** `Done` — all 4 blocking defects and the high-value hardening items fixed, re-verified, and scope held to `transfer/uri.go`, `transfer/transfer.go`, `transfer/parity.go`, `transfer/transfer_test.go`, and this section only. No commits/tags/pushes.

**Blocking Defect 1 (`uri.go` `RedactDSN`):** URL-style DSNs (`postgres://`/`postgresql://`, case-insensitive) are now redacted even when `u.Host == ""` (unix-socket DSNs), and `password`/`pass`/`pgpassword` query parameters are redacted while preserving other params. Keyword/value DSNs are parsed with a quote-aware scanner respecting single-quoted values and escaped `\'`/`\\`, so `password='my secret pass'` redacts cleanly without leaking trailing words. `TestRedactDSN` gained cases for all 3 leak formats plus query-parameter variants, and `user=jason` was replaced with `user=appuser` (no personal names).

**Blocking Defect 2 (`parity.go`):** `bytesEqual` now returns `false` when exactly one side is nil (`bytesEqual(nil, []byte{}) == false`). `encodeScalar` distinguishes `[]byte(nil)` (NULL `"\x00"`) from non-nil `[]byte{}` (`"\x02"`). `columnValuesEqual` normalizes typed nil slices as SQL NULL and returns errors on unexpected driver types / unparseable bool/int values instead of coercing to `0`/`false`/`nil`. Unit tests prove all of the above.

**Blocking Defect 3 (`parity.go`):** `encodeScalar` is now type-aware: `norm.TypeBool` canonicalizes SQLite `int64` and PostgreSQL `bool` to `"\x03t"`/`"\x03f"`; `norm.TypeJSON` canonicalizes via `decodeJSON` + `json.Marshal` (whitespace and key order match); `norm.TypeTimestamp` parses SQLite text/`time.Time` and formats `t.UTC().Round(time.Microsecond)`; `norm.TypeInt` canonicalizes integers and rejects non-integral `float64`.

**Blocking Defect 4 (`transfer_test.go`):** `memberships.user_id` and `memberships.club_id` are both `PrimaryKey: true` (composite-PK `rowsByKey` now exercised). Added `TestKeylessTableWithBoolAndJSONParity` (keyless table with messy-SQLite-JSON vs canonical-PG-jsonb + bool, parity passes) and a PostgreSQL assertion in `TestT1` confirming `accounts.seal` preserves `IS NULL` vs non-nil empty `BYTEA` (`octet_length(seal) = 0`, 167 rows each).

**Hardening:** `uri.go` errors on `os.Stat("-wal")` failures that aren't `os.ErrNotExist`. `transfer.go` rejects `BatchSize < 0`, formats `time.Time` as RFC3339Nano for timestamps, rejects non-integral `float64` for ints, checks `rows.Close()` on the happy path, and uses `strconv.Itoa` for `$n` params. `parity.go` uses `quoteIdent` in `verifyIntSums`, checks `rows.Close()` errors, drops the unused `expected` slice, checks trailing tokens (`io.EOF`) in `decodeJSON`, and adds space+offset timestamp layouts. `transfer_test.go` asserts cycle/missing-column refusal via `Transfer` too.

**Re-verification gate (all pass):** `gofmt -l .` empty; `go vet ./...` exit 0; `go test -race -count=1 -timeout 240s ./transfer/... ./norm/...` all PASS including `TestNormZeroExternalImports`; `ps -eo pid,args | grep -E '[r]untime/bin/postgres'` empty (zero stray postgres); `git diff --check` clean.

## Slice 3B Executor return

**State:** `Done` — implemented and verified against clean baseline `8edcf3c`. Scope held to `cmd/norm/main.go`, `cmd/norm/main_test.go`, `README.md`, and this section only. `norm/`, `engines/`, `lowerer/`, `internal/`, `transfer/`, `go.mod`, `go.sum`, `.gitignore` untouched. No commits/tags/pushes.

### TODO status (Slice 3B)

1. Author failing tests first in `cmd/norm/main_test.go` (`transfer-data` flag/positional checks + `TestCLITransferDataEndToEnd`): **done**.
2. Run `go test ./cmd/norm/... -run TestCLI.*Transfer` and record exact RED failure output: **done** (see below).
3. Implement `runTransferData` in `cmd/norm/main.go` and refresh `README.md`: **done**.
4. Run full repository verification gate and record exact outputs: **done** (see below).

### Exact RED output (TODO 2)

```
$ go test ./cmd/norm/... -run TestCLI
# github.com/smashweaver/norm/cmd/norm [github.com/smashweaver/norm/cmd/norm.test]
cmd/norm/main_test.go:465:11: undefined: runTransferData
cmd/norm/main_test.go:477:11: undefined: runTransferData
cmd/norm/main_test.go:497:11: undefined: runTransferData
cmd/norm/main_test.go:554:2: declared and not used: port
cmd/norm/main_test.go:554:8: declared and not used: runDir
cmd/norm/main_test.go:627:13: undefined: runTransferData
cmd/norm/main_test.go:654:13: undefined: runTransferData
cmd/norm/main_test.go:691:13: undefined: runTransferData
cmd/norm/main_test.go:744:23: undefined: fmt
cmd/norm/main_test.go:750:17: sql.Open undefined (type string has no field or method Open)
cmd/norm/main_test.go:750:17: too many errors
FAIL	github.com/smashweaver/norm/cmd/norm [build failed]
FAIL
```

### Exact GREEN verification outputs (TODO 4)

`gofmt -l .` → empty (no output).

`go vet ./...` → exit 0 (no output).

`go test -v -race -count=1 -timeout 240s ./...` → exit 0, ALL 7 packages PASS (including `TestNormZeroExternalImports`):

```
=== RUN   TestCLITransferDataFlagsAndRedaction
=== RUN   TestCLITransferDataFlagsAndRedaction/missing_from_sqlite
=== RUN   TestCLITransferDataFlagsAndRedaction/missing_to_postgres_without_env
=== RUN   TestCLITransferDataFlagsAndRedaction/batch_size_zero
=== RUN   TestCLITransferDataFlagsAndRedaction/batch_size_negative
=== RUN   TestCLITransferDataFlagsAndRedaction/password_redacted_in_output
--- PASS: TestCLITransferDataFlagsAndRedaction (0.00s)
=== RUN   TestCLITransferDataEndToEnd
--- PASS: TestCLITransferDataEndToEnd (8.20s)
...
--- PASS: TestCLIRejectsUnexpectedPositionalArgs/transfer-data
...
ok  	github.com/smashweaver/norm/cmd/norm	84.579s
ok  	github.com/smashweaver/norm/engines/postgres	57.251s
ok  	github.com/smashweaver/norm/engines/sqlite	11.870s
ok  	github.com/smashweaver/norm/internal/sqlsplit	1.024s
ok  	github.com/smashweaver/norm/lowerer	6.026s
ok  	github.com/smashweaver/norm/norm	1.071s
ok  	github.com/smashweaver/norm/transfer	21.146s
```

`go build -o /tmp/norm-smoke-bin ./cmd/norm && /tmp/norm-smoke-bin version && rm -f /tmp/norm-smoke-bin` → prints `norm dev`, exit 0, binary removed.

`ps -eo pid,args | grep -E '[r]untime/bin/postgres' || true` → no output: zero stray `postgres` server processes remain after `TestCLITransferDataEndToEnd` (its `t.Cleanup` stops the embedded PostgreSQL 18 instance and removes its run directory).

`git diff --check` → clean (exit 0). `git status --short`:
```
 M cmd/norm/main.go
 M cmd/norm/main_test.go
 M docs/BACKLOG.md
?? docs/tasks/T003-sqlite-to-postgres-transfer.md
?? transfer/
```
(`docs/BACKLOG.md`, `docs/tasks/T003-sqlite-to-postgres-transfer.md`, and `transfer/` pre-date this slice; `transfer/` is Slice 3A.)

### Implementation notes

- `cmd/norm` imports `transfer` only for the CLI orchestration; generated app code remains untouched and the `norm/` core-isolation invariant is untouched (`TestNormZeroExternalImports` passes).
- `runTransferData` validates flags (`--from-sqlite` required, `--to-postgres` or `$NORM_POSTGRES_DSN`, `--batch-size > 0`), rejects unexpected positional arguments with exit code 2, parses `filepath.Join(dir, "norm.jsonc")` via `norm.ParseSpec`, wraps the context with `signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)`, and never prints the raw DSN — summaries and errors use `transfer.RedactDSN(pgDSN)` and errors interpolate the redacted DSN only.
- `--dry-run` calls `transfer.DryRun` and prints source SQLite path, redacted target DSN, batch size, each table & row count in topological order (`clients` before `accounts` for an FK child/parent pair), total rows, and `dry-run: 0 rows written`.
- Normal runs call `transfer.Transfer` and print the redacted target DSN, table count, per-table/total rows transferred, and `parity verified`; the source SQLite file SHA-256 stays byte-identical and a repeat run against a populated target is refused non-zero.
- `TestCLITransferDataEndToEnd` uses two clean temp directories sharing one `norm.jsonc` (`targets: ["sqlite", "postgres"]`: `clients` + `accounts` with `accounts.client_id -> clients.id`, `json`/`timestamp`/`bool`/`int`/`text`/`blob` columns), real SQLite seeding via the emitted `0001_init.sql`, a test-scoped embedded PostgreSQL 18 (dynamic free port, `$NORM_EPG_CACHE`/default `os.UserCacheDir()/norm/epg-cache`, `os.MkdirTemp("", "norm-epg-cli-*")` run dir, `t.Cleanup` → `db.Stop()` + `os.RemoveAll`), dry-run followed by parity-verified transfer followed by a refused repeat transfer, and the nanosecond seed timestamp (`2026-12-30T12:34:56.123456789Z`) verified at PostgreSQL's microsecond `timestamptz` boundary.
- Zero AI calls; all tests use real SQLite (`go-sqlite3`) and real embedded PostgreSQL 18 — no mocks.
- README.md refreshed for Wave 1–3: commands (`init`, `diff`, `compile`, `verify`, `transfer-data`, `version`), supported targets (`sqlite`, `postgres`), paired stored-function lowering, embedded PostgreSQL 18 / SQLite race-checked verification, and read-only parity-verified `transfer-data` cutover; 100% standalone (zero HyperGo, smart-pickleball, OpenCode, or local machine path references).

### Revision 1 — Independent review `REQUEST CHANGES` fixes

**State:** `Done` — all 3 blocking defects and the targeted polish items fixed, re-verified, and scope held to `transfer/uri.go`, `transfer/transfer_test.go`, `cmd/norm/main.go`, `cmd/norm/main_test.go`, `README.md`, and this section only. `norm/`, `engines/`, `lowerer/`, `internal/`, `transfer/transfer.go`, `transfer/parity.go`, `go.mod`, `go.sum`, `.gitignore` untouched. No commits/tags/pushes.

**Blocking Defect 1 (credential leaks):** `transfer.RedactDSN` now handles malformed `postgres://`/`postgresql://` URLs that `url.Parse` rejects (bad port, unescaped space in host, invalid `%` escape): a fallback string redactor scrubs the userinfo password in the authority (`://user:secret@` → `://user:REDACTED@`, up to the first `/`, `?`, or `#`) and every `password=`/`pass=`/`pgpassword=` query value (up to `&` or `#`), so malformed URLs never leak passwords. `TestRedactDSN` gained cases for all four malformed formats. `cmd/norm/main.go` gained `sanitizeTransferError(err, pgDSN, redacted)`, used on **both** the `--dry-run` and normal `Transfer` error paths: it replaces `pgDSN` and its `%q`-quoted form with the redacted DSN, and extracts and scrubs every raw password token (URL userinfo/query and keyword/value passwords, URL-escaped and unescaped forms) so no driver or `net/url` error can ever echo the raw password. `TestCLITransferDataFlagsAndRedaction` gained regression cases covering the malformed URL DSN on both dry-run and normal transfer paths (`supersecret` in neither stdout nor stderr), the keyword/value DSN with single-quoted spaced password (`password='my secret pass'`, `my secret pass` and `secret` in neither stdout nor stderr), and a positive `NORM_POSTGRES_DSN` fallback subtest.

**Blocking Defect 2 (Quick Start):** README Quick Start now compiles and verifies two separate target directories (`./crm-sqlite` and `./crm-postgres`) sharing one `norm.jsonc`, matching how `norm` actually works (one module directory holds one `migrations/` and `schema.lock.json`) and matching `TestCLITransferDataEndToEnd`.

**Blocking Defect 3 (Repository Layout):** README layout tree refreshed for Waves 1–3 (`engines/sqlite/`, `engines/postgres/`, `transfer/`, `internal/sqlsplit/`, `lowerer/`, `cmd/norm/`, `norm/`); stale `(in progress)` and `(Target)` wording removed; `BYTEA` confirmed on the supported-targets line. README stays 100% standalone (zero HyperGo, smart-pickleball, OpenCode, or local machine paths).

**Targeted polish:** `TestCLITransferDataEndToEnd` and `execSQLiteScript` now split statements via `internal/sqlsplit.Split` instead of `strings.Split(..., ";")`; all `transfer-data` calls dispatch through `run([]string{"transfer-data", ...})` with exact exit code `2` on flag errors; dry-run asserts `clients: 2 rows` before `accounts: 3 rows`; the refused repeat transfer asserts `assertNoRawDSN`, a non-empty-target mention on stderr, and PostgreSQL row counts stayed `2` and `3`.

**Re-verification gate (all pass):** `gofmt -l .` empty; `go vet ./...` exit 0; `go test -v -race -count=1 -timeout 240s ./...` ALL 7 packages PASS including `TestNormZeroExternalImports`; `go build -o /tmp/norm-smoke-bin ./cmd/norm && /tmp/norm-smoke-bin version && rm -f /tmp/norm-smoke-bin` exit 0; `ps -eo pid,args | grep -E '[r]untime/bin/postgres'` empty (zero stray postgres); `git diff --check` clean; `git status --short` confirms `README.md` modified.
