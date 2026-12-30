# Working in `norm`

`norm` (`github.com/smashweaver/norm`) is a standalone build-time declarative data compiler for Go ("Not an ORM"). It must work cleanly for any plain Go application and stay completely independent of any specific web framework.

## Architectural Invariants

1. **Core isolation (`norm/`):** Non-test Go files in `norm/` MUST import **only** the Go standard library — zero database drivers (`go-sqlite3`, `pgx`, `embedded-postgres`), zero `database/sql`, and zero third-party packages. Enforced by a Go source syntax-tree test.
2. **Zero runtime dependency in generated apps:** Generated `internal/store/*.go` files MUST import **only** the Go standard library (`context`, `database/sql`, `errors`, `fmt`, etc.) — never `github.com/smashweaver/norm`, never database drivers, never AI packages, and never `panic()`.
3. **Deterministic by default:** Spec parsing, schema validation, schema diffing (`schema.lock.json`), destructive-drop refusal, foreign-key topological sorting, static migrations (`000N_*.sql`), simple single-table operations, and `gen/manifest.json` MUST be 100% deterministic with zero AI calls.
4. **Mandatory real-database verification before writing:** `norm compile` MUST NOT write generated files to the target directory unless formatting (`go/format.Source`), source-import/panic checks, golden tests, Day-2 seeded migration replay, and `go test -race` concurrency checks pass inside an ephemeral real-database sandbox. Never substitute fake in-process mocks for real database verification.
5. **Offline automated builds & zero-call caching:** Unchanged contracts make zero network or model calls (`Cached: true`, `Attempts: 0`). `norm verify` runs strictly offline (verifying content hashes and tests with zero network/model calls).
6. **No silent data loss:** Destructive schema changes (dropping a table or column) fail compilation unless explicitly opted in. Data transfers open source SQLite databases strictly read-only (`?mode=ro`) and roll back target databases atomically on any corrupt row or parity mismatch.

## Development Workflow

- **Document before dispatch:** Author or update the owning engineering contract in `docs/tasks/TNNN-*.md` before writing code or dispatching an executor.
- **Test first:** For every new behavior or defect fix, write the failing test first and observe it fail for the expected reason before implementing production code.
- **Independent review:** Technical review of a completed slice MUST run on a distinct model from the slice author.
- **Go verification gate:** Before finishing any Go change, run and report exact outputs of:
  ```bash
  gofmt -l .
  go vet ./...
  go test -v -race -count=1 ./...
  ```
- **Commits and pushes:** Never commit, tag, or push without explicit owner approval. Keep `docs/tasks/TNNN-*.md` accurate on what actually ran versus what remains unverified.
