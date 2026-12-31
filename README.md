# NORM

**Build-time declarative data compiler for Go ("Not an ORM")** — turns small module data contracts into verified, native SQLite and PostgreSQL code.

> **Status: Alpha (`0.1.0-alpha`).** Standalone build-time data compiler. `norm init | diff | compile | verify | transfer-data | version` are implemented: the standard-library compiler core (`norm/`), native SQLite and PostgreSQL engines with embedded PostgreSQL 18 verification sandboxes, paired stored-function lowering for PostgreSQL, and the read-only SQLite-to-PostgreSQL `norm transfer-data` cutover command. Until a release is tagged, `norm version` reports `0.1.0-alpha`.

---

## Why NORM?

Most Go teams end up choosing between two compromises:

- An **object-relational mapper (ORM)** that hides database behavior behind a runtime layer and flattens every database engine to a lowest common denominator.
- Hand-writing repetitive transaction boilerplate, locking patterns, and migration scripts across every module.

NORM takes a third path: **compile your data contract at build time, verify the output against a real database, and commit plain Go and SQL files into your repository.**

- **Zero runtime layer:** Nothing from NORM ships in your application binary. Generated stores depend only on the Go standard library (`database/sql`, `context`, `errors`, etc.).
- **Native per engine:** Let SQLite use explicit `BEGIN IMMEDIATE` write serialization, let PostgreSQL use row-locked stored functions (`ORDER BY id FOR UPDATE`, native `JSONB` and `TIMESTAMPTZ`, single-round-trip calls), and swap engines without editing business logic.
- **Deterministic by default:** Parsing, schema diffing, destructive-drop refusal, foreign-key ordering, table migrations, and standard single-table operations run deterministically with zero artificial intelligence (AI) calls.
- **Verified before anything is written:** Complex transactional operations lowered (translated into native code) at build time must pass formatting, source-import safety checks, golden tests, seeded migration replay, and `go test -race` concurrency checks against a real ephemeral database before a single file is written to your workspace.
- **Offline builds and deploys:** Unchanged contracts make zero network or model calls. Automated build checks verify hashes and run tests completely offline.

---

## What NORM Is Not

- **Not a runtime library.** Your app imports only the generated `Store` code inside its own `internal/` package.
- **Not text-to-SQL at request time.** There is no language model, API key, or network call in production.
- **Not an object mapper.** No entity hydration, lazy loading, or query-builder domain-specific language.

---

## How It Works

Each domain module owns a small `norm.jsonc` (JavaScript Object Notation with comments) contract describing its tables, constraints, and operations:

```jsonc
{
  "module": "ledger",
  "tables": {
    "accounts": {
      "columns": {
        "id": { "type": "text", "primary_key": true, "not_null": true },
        "owner": { "type": "text", "not_null": true },
        "balance_cents": { "type": "int", "not_null": true, "check": "balance_cents >= 0" }
      }
    }
  },
  "operations": {
    "transfer": {
      "kind": "write",
      "targets": ["sqlite", "postgres"]
    }
  }
}
```

### Workflow Overview

```mermaid
flowchart TD
    subgraph DEV["1. Build Time — Developer Machine (norm compile)"]
        SPEC["Edit norm.jsonc (Module Data Contract)"] --> PARSE["Parse & Validate Spec"]
        LOCK["schema.lock.json (Committed Snapshot)"] --> DIFF["Deterministic Schema Diff"]
        PARSE --> DIFF

        DIFF -->|"destructive drop without opt-in"| FAIL1["Fail Build (0 Files Written)"]
        DIFF -->|"safe diff"| CAP["Engine Registry & Capability Check (sqlite / postgres)"]

        CAP -->|"unsupported target"| FAIL2["Fail Compile Time"]
        CAP -->|"supported"| MIG["Deterministic Migrations & Simple Queries (Zero AI)"]
        CAP -->|"supported"| LOW["Build-Time Lowering (Cached by Hash; 0 Calls if Unchanged)"]

        MIG --> GATE["Mandatory Ephemeral Database Sandbox (Seeded Replay + go test -race)"]
        LOW --> GATE

        GATE -->|"any check fails"| FAIL3["Reject Output (0 Files Written)"]
        GATE -->|"all checks pass"| WRITE["Write & Commit: store.go, migrations/*.sql, schema.lock.json, gen/manifest.json"]
    end

    subgraph PROD["2. Automated Builds & Production (100% Offline, Zero AI, Zero NORM Runtime)"]
        WRITE --> VERIFY["norm verify (Hash Check + Tests, 0 Model Calls)"]
        VERIFY --> BUILD["go build (Plain Go Binary Using Only Generated Standard-Library Store)"]
    end

    subgraph CUTOVER["3. Optional Engine Migration (norm transfer-data, Zero AI)"]
        RO["Live SQLite Database (Opened Read-Only)"] --> XFER["Atomic PostgreSQL Transfer (Foreign-Key Order + Parity Check)"]
        XFER -->|"corrupt row or mismatch"| RB["Rollback PostgreSQL (SQLite Untouched)"]
        XFER -->|"100% parity"| LIVE["Serve Migrated Rows on PostgreSQL"]
    end
```

The build-time pipeline runs six stages:

1. **Parse & validate** `norm.jsonc` (tables, columns, foreign-key references, constraints, and engine targets).
2. **Diff deterministically** against the committed `schema.lock.json` — refusing destructive column or table drops unless explicitly opted in.
3. **Check engine capabilities** at compile time (for example, refusing write operations on read-only analytical targets).
4. **Emit native migrations and store code** per target engine.
5. **Run the mandatory verification sandbox** (replaying prior migrations with seed rows, checking golden behavior, verifying isolation, and running `go test -race` under contention). Any failure aborts with zero files written.
6. **Write & commit** static migrations, Go standard-library store code, `schema.lock.json`, and a versioned `gen/manifest.json`.

### Generated Module Layout

```text
internal/<module>/
├── norm.jsonc              # Human-owned data contract
├── schema.lock.json        # Committed schema snapshot for deterministic diffs
├── gen/
│   └── manifest.json       # Module name, target engine, owned tables, migrations
├── internal/
│   └── store/
│       └── store.go        # Generated Go standard-library store (private to module)
└── migrations/
    ├── 0001_init.sql       # Deterministic initial schema
    └── 0002_*.sql          # Additive Day-2 migrations and/or stored functions
```

Keeping generated stores inside `internal/<module>/internal/store/` lets the Go compiler enforce module data boundaries automatically.

---

## Repository Layout

```text
cmd/norm/           # Command-line entry point (init, diff, compile, verify, transfer-data, version)
norm/               # Pure Go standard-library compiler core (zero database driver imports)
engines/            # Pluggable database engines and ephemeral verification sandboxes
  sqlite/           # Native SQLite engine
  postgres/         # Native PostgreSQL engine (embedded PostgreSQL 18 verification sandbox)
internal/sqlsplit/  # Statement splitter for migration replay
lowerer/            # Optional build-time lowering adapter and content-hash cache
transfer/           # Read-only SQLite-to-PostgreSQL data transfer and parity verification
docs/tasks/         # Engineering task contracts
```

---

## Current Status & Quick Start

Requires Go `1.27.5+` (matching `go.mod`).

**What works right now:**

```bash
go vet ./...
go test ./...
go run ./cmd/norm version
# norm 0.1.0-alpha

# Release build with an explicit version override:
go build -ldflags "-X github.com/smashweaver/norm/version.Version=0.1.0-alpha.1" ./cmd/norm
```

**Example: compile, verify, and dry-run a SQLite-to-PostgreSQL cutover:**

```bash
# 1. Scaffold a module contract in the SQLite source directory.
go run ./cmd/norm init --module crm --dir ./crm-sqlite
# 2. Share the same contract with the PostgreSQL target directory: one module
#    directory holds exactly one migrations/ and schema.lock.json, so each
#    target engine is compiled and verified in its own directory.
mkdir -p ./crm-postgres && cp ./crm-sqlite/norm.jsonc ./crm-postgres/
# 3. Edit both norm.jsonc files (tables targeting sqlite and postgres).
# 4. Compile and verify each engine offline in its own directory (embedded
#    PostgreSQL 18 sandbox for the postgres target).
go run ./cmd/norm compile --dir ./crm-sqlite --target sqlite
go run ./cmd/norm compile --dir ./crm-postgres --target postgres
go run ./cmd/norm verify --dir ./crm-sqlite --target sqlite
go run ./cmd/norm verify --dir ./crm-postgres --target postgres
# 5. Credential-safe dry-run cutover plan: validates the contract, opens the
#    SQLite source read-only, checks every PostgreSQL target table is empty,
#    and prints planned table order and row counts without writing a row.
NORM_POSTGRES_DSN="postgres://appuser:pass@127.0.0.1:5432/crm?sslmode=disable" \
  go run ./cmd/norm transfer-data --dir ./crm-postgres --from-sqlite ./crm-sqlite/crm.db --dry-run
# 6. Atomic transfer with mandatory in-transaction parity verification.
NORM_POSTGRES_DSN="postgres://appuser:pass@127.0.0.1:5432/crm?sslmode=disable" \
  go run ./cmd/norm transfer-data --dir ./crm-postgres --from-sqlite ./crm-sqlite/crm.db
```

**Commands:**

| Command | Purpose |
|---------|---------|
| `norm init` | Scaffold a `norm.jsonc` module data contract |
| `norm diff` | Deterministic schema diff vs the committed `schema.lock.json` |
| `norm compile` | Emit engine-native migrations and standard-library store code, verified on a real ephemeral database before anything is written |
| `norm verify` | Fully offline content-hash check and tests of committed module artifacts |
| `norm transfer-data` | Read-only SQLite → PostgreSQL cutover in foreign-key order with in-transaction parity verification |
| `norm version` | Print the `norm` version |

**Supported targets:** `sqlite` and `postgres` (PostgreSQL 18, including native `BIGINT`, `JSONB`, `TIMESTAMPTZ`, and `BYTEA` mappings plus paired stored-function lowering).

---

## Roadmap

- [x] **Wave 1 — Core Compiler, SQLite Engine, & Command-Line Tool:** `norm/` standard-library core (`norm.jsonc` parser, deterministic differ, `schema.lock.json`, destructive-drop refusal, foreign-key topological sort, `Engine` registry), native SQLite engine with mandatory concurrency verifier, direct `net/http` build-time lowering adapter, and `norm init | diff | compile | verify | version`.
- [x] **Wave 2 — PostgreSQL Engine:** Native PostgreSQL migrations (`BIGINT`, `JSONB`, `TIMESTAMPTZ`), paired stored functions (`CREATE OR REPLACE FUNCTION`, single-pass `ORDER BY id FOR UPDATE`, custom error-code mapping with zero driver imports in the Go caller), additive Day-2 function updates, and embedded PostgreSQL 18 verification.
- [x] **Wave 3 — Brownfield Data Migration (`norm transfer-data`):** Read-only SQLite-to-PostgreSQL live data transfer in foreign-key topological order inside a single atomic transaction with mandatory count, arbitrary-precision sum, null, native-type, and row-by-row parity verification, exposed via `norm transfer-data` (`--dir`, `--from-sqlite`, `--to-postgres`, `--batch-size`, `--dry-run`) without leaking database credentials in output.

---

## Guardrails

- **Core isolation:** `norm/` imports only the Go standard library — never database drivers or generated-app frameworks.
- **No silent data loss:** Destructive schema changes fail the build unless explicitly allowed; data transfers open source SQLite databases read-only and roll back PostgreSQL atomically on any corrupt row or parity mismatch.
- **Never hand-edit generated files:** Change `norm.jsonc` and recompile so the contract stays the single source of truth.
