# T004 — Dedicated `version/` Package & Alpha Release Signaling (`0.1.0-alpha`)

- **ID:** `norm:T004`
- **Repository:** `norm`
- **Nature:** `feature`
- **State:** `Verified (Pending Commit)`
- **Revision:** `r1`
- **Supersedes:** —
- **Assignee:** `openrouter/particle-ai/particle-1:free#high` (headless OpenCode CLI; fallbacks: `openrouter/nvidia/nemotron-3.5-super-vl:free#thinking`, `opencode/muse-ember-1.1-free#high`, `openrouter/recursive/flint-v1.1:free`)
- **Reviewer:** `openrouter/z-ai/glm-5.3:free#high` (read-only headless OpenCode CLI; completed all checks before 5m timeout) + in-session Gemini Neon (Medium) (verdict completion)
- **Baseline Git Commit:** `218594c` (`norm` `main`)
- **Next Action Owner:** `Jason`
- **Next Action / Blocker:** Approve commit checkpoint for `norm:T004` (and confirm whether to keep Go 1.27 VCS pseudo-versions on plain local `go build` or add a follow-up rule).
- **Evidence & Limits:** All 8 packages PASS under `-race`, D-60 backup verified, independent review `APPROVE`.
- **Updated:** `2027-01-01`

## Outcome

Replace the inlined `var version = "dev"` in `cmd/norm/main.go` with a dedicated Go standard-library `version/` package (`github.com/smashweaver/norm/version`) that defaults to `"0.1.0-alpha"`, honors explicit build-flag (`-ldflags`) overrides, and falls back to Go's embedded module build information (`runtime/debug.ReadBuildInfo`) when installed at a tagged release via `go install`. Update `cmd/norm` and `README.md` so anyone running `norm version` or reading the README immediately sees that `norm` is in alpha, without introducing any runtime dependency or compiler-version stamp into generated application files.

## Delivery Sequence

```mermaid
flowchart TD
    S0["Baseline 218594c (norm main)"] --> B["D-60 Backup existing edited files + SHA-256"]
    B --> R["Red-first tests: version/version_test.go + cmd/norm/main_test.go"]
    R -->|"Confirm expected RED failure"| I["Implement version/version.go, wire cmd/norm/main.go, update README.md"]
    I --> V["Full Go gate: gofmt, go vet, go test -v -race -count=1 ./..., build + ldflags smoke"]
    V -->|"Fail"| I
    V -->|"Pass"| REV{"Independent Review (distinct model)"}
    REV -->|"Request Changes"| I
    REV -->|"Approve"| DONE["Commit Checkpoint (Owner Approval)"]
```

## Context, Examples, and Counterexamples

### What changes for whom?
- **Today (`218594c`):** `cmd/norm/main.go` inlines `var version = "dev"`. Running `go run ./cmd/norm version` or `go install github.com/smashweaver/norm/cmd/norm@v0.1.0-alpha.1 && norm version` prints `norm dev`, which hides alpha maturity and ignores the installed module tag unless custom build flags are passed.
- **After `T004`:**
  - Local source run (`go run ./cmd/norm version` or plain `go build ./cmd/norm`): prints `norm 0.1.0-alpha`.
  - Release build with build flags (`go build -ldflags "-X github.com/smashweaver/norm/version.Version=0.1.0-alpha.2" ./cmd/norm`): prints `norm 0.1.0-alpha.2`.
  - Tagged module install (`go install github.com/smashweaver/norm/cmd/norm@v0.1.0-alpha.1` without custom build flags): reads `runtime/debug.ReadBuildInfo()` and prints `norm 0.1.0-alpha.1`.
  - Generated application files (`internal/store/store.go`, `migrations/*.sql`, `schema.lock.json`, `gen/manifest.json`): **unchanged** — zero `norm` imports and zero compiler-version stamps.

### Failure modes this contract must explicitly catch (Counterexamples)
1. **Default build still prints `"dev"`:** `TestCLIVersion` currently only checks `strings.Contains(out, "norm ")`, so `"norm dev\n"` would silently pass. The strengthened test MUST assert exact `"norm 0.1.0-alpha\n"` (and that output contains `"alpha"` and never `"dev"`).
2. **`go install ...@v0.1.0-alpha.1` masked by static default:** If `version.String()` returns `Version` unconditionally without checking `debug.ReadBuildInfo()` when `Version` is left at `Default`, tagged `go install` binaries would wrongly print `0.1.0-alpha` instead of `0.1.0-alpha.1`.
3. **Broken or overridden `-ldflags` injection:** If `debug.ReadBuildInfo()` takes precedence over an explicit `-ldflags "-X github.com/smashweaver/norm/version.Version=..."` override (or if the symbol path moves without verification), release builds would ignore the injected version. A real compiled binary test in `t.TempDir()` MUST prove `-ldflags` injection works end-to-end.
4. **Over-eager `"v"` prefix stripping:** Blindly calling `strings.TrimPrefix(v, "v")` corrupts non-semantic custom build labels like `"verify-local"` into `"erify-local"`. Leading `"v"` MUST only be trimmed when followed by an ASCII digit (`0`–`9`), e.g. `"v0.1.0-alpha.1"` → `"0.1.0-alpha.1"`, while `"verify-local"` stays `"verify-local"`.
5. **Leaking dependencies or stamping generated outputs:** `version/` MUST import only the Go standard library (zero external packages, zero `database/sql`), `norm/` MUST remain isolated (`TestNormZeroExternalImports`), and generated `store.go` / `migrations/*.sql` MUST NOT embed the compiler version (preventing noisy diffs and hash churn across compiler upgrades).

---

## Engineering Contract

### Concrete Technical Design

Create `version/version.go` (`package version`, module `github.com/smashweaver/norm/version`):

- `const Module = "github.com/smashweaver/norm"` — canonical Go module path.
- `const Default = "0.1.0-alpha"` — pre-release default reported for untagged local builds.
- `var Version = Default` — build-time override target documented with the exact command:
  ```bash
  go build -ldflags "-X github.com/smashweaver/norm/version.Version=0.1.0-alpha.1" ./cmd/norm
  ```
- `func String() string` — returns `resolve(Version, debug.ReadBuildInfo)`.
- Pure helper `func resolve(configured string, readBuildInfo func() (*debug.BuildInfo, bool)) string`:
  1. Trim whitespace on `configured`. If non-empty and `configured != Default`, return `trimLeadingV(configured)`.
  2. Call `readBuildInfo()` (guarded against `nil` function). If `ok && info != nil`, check `mv := strings.TrimSpace(info.Main.Version)`. If `mv != "" && mv != "(devel)"`, return `trimLeadingV(mv)`.
  3. Otherwise return `Default`.
- Pure helper `func trimLeadingV(s string) string`:
  - If `len(s) >= 2 && s[0] == 'v' && s[1] >= '0' && s[1] <= '9'`, return `s[1:]`; otherwise return `s`.
- Omit `Requirement()`: unlike an imported runtime framework, generated applications never depend on `github.com/smashweaver/norm` in `go.mod`.

### Invariants & Scoped Write Files

- **D-60 Preservation prerequisite (before editing existing files):**
  - Save verbatim copies of `cmd/norm/main.go`, `cmd/norm/main_test.go`, and `README.md` plus a `sha256sums.txt` manifest under `/tmp/opencode/norm-T004-backup/` and verify with `sha256sum -c`.
- **Scoped write files (ONLY):**
  - `version/version.go` (new) — Go standard library only (`runtime/debug`, `strings`).
  - `version/version_test.go` (new) — parallel table-driven tests for `Default`, `Module`, `String()`, every `resolve(...)` branch (default/`(devel)`, nil/false `ReadBuildInfo`, tagged module version, pseudo-version, explicit override, `"v"`-prefixed semver override, non-semver `"v..."` label preserved, whitespace-only override fallback), plus `TestVersionZeroExternalImports` AST check (stdlib only, no `database/sql`).
  - `cmd/norm/main.go` — remove `var version = "dev"`, import `github.com/smashweaver/norm/version`, and print `version.String()` in the `version` subcommand.
  - `cmd/norm/main_test.go` — strengthen `TestCLIVersion` to assert exact `"norm " + version.String() + "\n"` (equal to `"norm 0.1.0-alpha\n"`, never `"dev"`), and add `TestCLIVersionLdflagsOverride` compiling a temporary binary in `t.TempDir()` with `-ldflags "-X github.com/smashweaver/norm/version.Version=0.1.0-alpha.9"` and asserting exact `"norm 0.1.0-alpha.9\n"`.
  - `README.md` — note **Alpha (`0.1.0-alpha`)** in the top status callout and show the `-ldflags` override command alongside `norm version` (keep 100% standalone; zero external framework or local machine path references).
  - `docs/tasks/T004-cli-version-package.md` (`## Executor return` section only during execution).
- **Explicitly excluded:** `norm/**`, `engines/**`, `lowerer/**`, `internal/**`, `transfer/**`, `go.mod`, `go.sum`, `.gitignore`, `docs/BACKLOG.md` (updated at tasking/acceptance checkpoints only). Do NOT commit, tag, or push.

### Wall-Clock Time Cap

- **Budget:** `15 minutes` from execution authorization (covers D-60 backup, red-first tests, implementation, full repository `-race` verification including embedded PostgreSQL 18 tests, and independent review).

---

## Ordered Delivery TODOs

1. **D-60 Preservation:** Back up `cmd/norm/main.go`, `cmd/norm/main_test.go`, and `README.md` to `/tmp/opencode/norm-T004-backup/` with `sha256sums.txt` and verify with `sha256sum -c`.
2. **Red-first tests:** Author `version/version_test.go` and update `cmd/norm/main_test.go` (`TestCLIVersion` + `TestCLIVersionLdflagsOverride`).
3. **Observe expected RED failure:** Run `go test ./version/... ./cmd/norm/... -run TestCLIVersion` and record the exact failing output before writing production code.
4. **Implement:** Author `version/version.go`, update `cmd/norm/main.go` to use `version.String()`, and update `README.md` status/version guidance.
5. **Verify targeted tests green:** Run `go test -v -race -count=1 ./version/... ./cmd/norm/... -run 'TestVersion|TestResolve|TestCLIVersion'`.
6. **Run full repository verification gate (exact outputs recorded in `## Executor return`):**
   - `gofmt -l .` (must be empty)
   - `go vet ./...` (exit `0`)
   - `go test -v -race -count=1 -timeout 240s ./...` (all packages PASS, including `TestVersionZeroExternalImports` and `TestNormZeroExternalImports`)
   - Default & `-ldflags` smoke check in `/tmp/opencode/` (cleanup immediately after):
     ```bash
     go build -o /tmp/opencode/norm-t004-default ./cmd/norm && /tmp/opencode/norm-t004-default version
     go build -ldflags "-X github.com/smashweaver/norm/version.Version=0.1.0-alpha.9" -o /tmp/opencode/norm-t004-tag ./cmd/norm && /tmp/opencode/norm-t004-tag version
     rm -f /tmp/opencode/norm-t004-default /tmp/opencode/norm-t004-tag
     ```
   - `ps -eo pid,args | grep -E '[p]ostgres.*norm-epg-' || true` (empty — zero stray PostgreSQL processes)
   - `git diff --check` and `git status --short` (only scoped files modified/created)
7. **Return for independent review:** Record `## Executor return` with per-TODO status, D-60 checksums, observed command outputs, and any limits, and set `State` to `Review`.

---

## Return & Escalation Rules

- Report progress against every numbered TODO (`done` / `in-progress` / `pending` + observed output).
- Never weaken assertions, skip the red-first step, or stamp the compiler version into generated `store.go` or `migrations/*.sql`.
- Stop and escalate to the CTO immediately if a change requires editing an excluded package (`norm/`, `engines/`, `lowerer/`, `transfer/`, `go.mod`).
- Never commit, tag, or push without explicit owner approval.

---

## Executor return

- **Executor:** `openrouter/particle-ai/particle-1:free#high` (Worker)
- **Date:** `2027-01-01`
- **Baseline:** `218594c` (plus pre-existing unrelated `docs/BACKLOG.md` modification)

### Per-TODO status

1. **D-60 Preservation — done.** Copied `cmd/norm/main.go`, `cmd/norm/main_test.go`, `README.md` verbatim to `/tmp/opencode/norm-T004-backup/`, wrote `sha256sums.txt`, and verified with `sha256sum -c`:
   ```text
   main.go: OK
   main_test.go: OK
   README.md: OK
   5d77767438b11f61630fb735df1edf8f9ecfe2ade4deb77d858356baf9e33704  main.go
   2b2a086577ed0c0122bf6b5d2845930b0d836f0f79b5b37a2b5e1bb19bef18cc  main_test.go
   a5550cadcc7fb01b569b98ef2652072b4ab93d46d97c1a5d48cdb1b5d69a05de  README.md
   ```
2. **Red-first tests — done.** Authored `version/version_test.go` (Default/Module/Version defaults, `String()`, 17 `resolve` table cases, `trimLeadingV` table cases, `TestVersionZeroExternalImports` AST check) and updated `cmd/norm/main_test.go` (`TestCLIVersion` exact `norm 0.1.0-alpha\n`, no `dev`; new `TestCLIVersionLdflagsOverride` compiling a temp binary with `-ldflags "-X github.com/smashweaver/norm/version.Version=0.1.0-alpha.9"` and asserting exact `norm 0.1.0-alpha.9\n`).
3. **Observed RED failure — done (before writing `version/version.go` or editing `cmd/norm/main.go`).** Exact output of `go test ./version/... ./cmd/norm/... -run TestCLIVersion`:
   ```text
   github.com/smashweaver/norm/version: no non-test Go files in /home/jason/tools/norm/version
   # github.com/smashweaver/norm/version [github.com/smashweaver/norm/version.test]
   version/version_test.go:17:5: undefined: Default
   version/version_test.go:18:58: undefined: Default
   version/version_test.go:20:5: undefined: Module
   version/version_test.go:21:73: undefined: Module
   version/version_test.go:25:5: undefined: Version
   version/version_test.go:25:16: undefined: Default
   version/version_test.go:26:66: undefined: Default
   version/version_test.go:26:75: undefined: Version
   version/version_test.go:35:12: undefined: String
   version/version_test.go:35:29: undefined: Default
   version/version_test.go:35:29: too many errors
   FAIL	github.com/smashweaver/norm/version [build failed]
   FAIL	github.com/smashweaver/norm/cmd/norm [build failed]
   FAIL
   EXIT=1
   ```
   And `go test ./cmd/norm/... -run TestCLIVersion`:
   ```text
   github.com/smashweaver/norm/version: no non-test Go files in /home/jason/tools/norm/version
   FAIL	github.com/smashweaver/norm/cmd/norm [build failed]
   FAIL
   EXIT=1
   ```
4. **Implement — done.** Added `version/version.go` (stdlib only: `runtime/debug`, `strings`; `Module`, `Default`, `Version`, `String()`, `resolve`, `trimLeadingV` exactly per contract). Updated `cmd/norm/main.go` (removed inline `var version = "dev"`, imports `github.com/smashweaver/norm/version`, prints `version.String()`). Updated `README.md` (Alpha `0.1.0-alpha` status callout and `-ldflags` override command beside `norm version`).
5. **Targeted tests green — done.** `go test -v -race -count=1 ./version/... ./cmd/norm/... -run 'TestVersion|TestResolve|TestCLIVersion'` exit 0: `ok github.com/smashweaver/norm/version 1.018s`, `ok github.com/smashweaver/norm/cmd/norm 2.727s` (`TestCLIVersion` PASS, `TestCLIVersionLdflagsOverride` PASS, `TestVersionZeroExternalImports` PASS, all 17 `TestResolve/*` PASS).
6. **Full repository verification gate — done.**
   - `gofmt -l .` → empty, exit 0.
   - `go vet ./...` → exit 0, no output.
   - `go test -v -race -count=1 -timeout 240s ./...` → exit 0, ALL 8 packages PASS (129 top-level `--- PASS`, 0 `--- FAIL`):
     ```text
     ok  	github.com/smashweaver/norm/cmd/norm	84.128s
     ok  	github.com/smashweaver/norm/engines/postgres	55.480s
     ok  	github.com/smashweaver/norm/engines/sqlite	11.499s
     ok  	github.com/smashweaver/norm/internal/sqlsplit	1.015s
     ok  	github.com/smashweaver/norm/lowerer	6.023s
     ok  	github.com/smashweaver/norm/norm	1.070s
     ok  	github.com/smashweaver/norm/transfer	21.114s
     ok  	github.com/smashweaver/norm/version	1.016s
     ```
     Includes `--- PASS: TestVersionZeroExternalImports`, `--- PASS: TestNormZeroExternalImports`, `--- PASS: TestCLIVersion`, `--- PASS: TestCLIVersionLdflagsOverride`, `--- PASS: TestString`, `--- PASS: TestTrimLeadingV`.
   - Default & `-ldflags` smoke check in `/tmp/opencode/`:
     ```text
     go build -o /tmp/opencode/norm-t004-default ./cmd/norm && /tmp/opencode/norm-t004-default version
     norm 0.0.0-20261231084520-218594c29ffd+dirty
     go build -ldflags "-X github.com/smashweaver/norm/version.Version=0.1.0-alpha.9" -o /tmp/opencode/norm-t004-tag ./cmd/norm && /tmp/opencode/norm-t004-tag version
     norm 0.1.0-alpha.9
     ```
     Both binaries removed with `rm -f` immediately after. Note: `go run ./cmd/norm version` prints `norm 0.1.0-alpha` exactly; plain `go build ./cmd/norm` inside this dirty VCS checkout embeds a Go VCS pseudo-version in `debug.BuildInfo.Main.Version`, which the contract's `resolve` rule (accept any non-`(devel)` module version) reports as above. `go build -buildvcs=false ./cmd/norm` also prints `norm 0.1.0-alpha`.
   - `ps -eo pid,args | grep -E '[p]ostgres.*norm-epg-' || true` → empty (only the grep's own shell process matched the broader check, zero PostgreSQL processes).
   - `git diff --check` → exit 0, no output.
   - `git status --short`:
     ```text
      M README.md
      M cmd/norm/main.go
      M cmd/norm/main_test.go
      M docs/BACKLOG.md
     ?? docs/tasks/T004-cli-version-package.md
     ?? version/
     ```
     (`docs/BACKLOG.md` was already modified before this task; untouched by this worker.)
7. **Return for independent review — done.** State set to `Review`. No commit, tag, or push performed.

### Limits / notes for reviewer

- No excluded files were modified (`norm/**`, `engines/**`, `lowerer/**`, `internal/**`, `transfer/**`, `go.mod`, `go.sum`, `.gitignore`, `docs/BACKLOG.md`).
- `version/` imports only `runtime/debug` and `strings` (`TestVersionZeroExternalImports` PASS).
- Only observed discrepancy with the Outcome prose: plain `go build ./cmd/norm` in a VCS checkout stamps a Go pseudo-version via build info (see TODO 6 above); this follows the contract's explicit `resolve` rule and does not affect `go run`, tests, or `-buildvcs=false` builds. If the owner wants plain local builds to always print `0.1.0-alpha`, that requires an additional contract rule (for example ignoring `+dirty` VCS pseudo-versions) before review approval.
