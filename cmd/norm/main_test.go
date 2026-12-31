package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fergusstrange/embedded-postgres"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/mattn/go-sqlite3"

	"github.com/smashweaver/norm/internal/sqlsplit"
	"github.com/smashweaver/norm/version"
)

func TestCLIVersion(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	code := run([]string{"version"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr: %s)", code, stderr.String())
	}
	want := "norm " + version.String() + "\n"
	if got := stdout.String(); got != want {
		t.Fatalf("expected exact version output %q, got %q", want, got)
	}
	if got := stdout.String(); got != "norm 0.1.0-alpha\n" {
		t.Fatalf("expected alpha version output %q, got %q", "norm 0.1.0-alpha\n", got)
	}
	if !strings.Contains(stdout.String(), "alpha") {
		t.Fatalf("expected version output to mention alpha, got %q", stdout.String())
	}
	if strings.Contains(stdout.String(), "dev") {
		t.Fatalf("expected version output to never mention dev, got %q", stdout.String())
	}
}

func TestCLIVersionLdflagsOverride(t *testing.T) {
	t.Parallel()

	bin := filepath.Join(t.TempDir(), "norm-ldflags-test")
	build := exec.Command("go", "build",
		"-ldflags", "-X github.com/smashweaver/norm/version.Version=0.1.0-alpha.9",
		"-o", bin,
		".",
	)
	build.Env = append(os.Environ(), "GOPROXY=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build with -ldflags failed: %v\n%s", err, string(out))
	}

	out, err := exec.Command(bin, "version").CombinedOutput()
	if err != nil {
		t.Fatalf("compiled binary `version` failed: %v\n%s", err, string(out))
	}
	if got, want := string(out), "norm 0.1.0-alpha.9\n"; got != want {
		t.Fatalf("expected exact ldflags version output %q, got %q", want, got)
	}
}

func TestCLIUnknownSubcommand(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	code := run([]string{"bogus"}, &stdout, &stderr)
	if code == 0 {
		t.Fatalf("expected non-zero exit for unknown subcommand, got 0")
	}
	if !strings.Contains(stderr.String(), "usage") && !strings.Contains(stderr.String(), "Usage") {
		t.Fatalf("expected usage message in stderr, got %q", stderr.String())
	}
}

func TestCLIRejectsUnexpectedPositionalArgs(t *testing.T) {
	t.Parallel()

	for _, cmd := range []string{"init", "diff", "compile", "verify", "transfer-data"} {
		t.Run(cmd, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			code := run([]string{cmd, "extra-arg"}, &stdout, &stderr)
			if code != 2 {
				t.Fatalf("expected exit 2 for unexpected arg to %s, got %d (stderr=%q)", cmd, code, stderr.String())
			}
			if !strings.Contains(stderr.String(), "unexpected") {
				t.Fatalf("expected actionable error mentioning unexpected args for %s, got %q", cmd, stderr.String())
			}
		})
	}
}

func TestCLIWorkflowEndToEnd(t *testing.T) {
	// Ensure no AI env vars are set during deterministic compile / offline verify.
	t.Setenv("NORM_API_KEY", "")
	t.Setenv("NORM_API_BASE", "")
	t.Setenv("NORM_MODEL", "")

	appDir := t.TempDir()

	// 1. norm init -> creates starter norm.jsonc and refuses overwrite.
	var stdout, stderr bytes.Buffer
	if code := run([]string{"init", "--module", "items", "--dir", appDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("norm init failed (code %d): stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	specPath := filepath.Join(appDir, "norm.jsonc")
	if _, err := os.Stat(specPath); err != nil {
		t.Fatalf("expected norm.jsonc to be created: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"init", "--module", "items", "--dir", appDir}, &stdout, &stderr); code == 0 {
		t.Fatalf("expected second norm init to refuse overwrite, got exit 0")
	}

	// 2. norm compile (Day 1 deterministic SQLite module with 0 network/AI calls).
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"compile", "--dir", appDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("day-1 norm compile failed (code %d): stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	mig1Path := filepath.Join(appDir, "migrations", "0001_init.sql")
	storePath := filepath.Join(appDir, "internal", "store", "store.go")
	lockPath := filepath.Join(appDir, "schema.lock.json")
	manifestPath := filepath.Join(appDir, "gen", "manifest.json")

	mig1Day1 := mustReadFile(t, mig1Path)
	storeDay1 := mustReadFile(t, storePath)
	lockDay1 := mustReadFile(t, lockPath)
	manifestDay1 := mustReadFile(t, manifestPath)

	// 3. Repeat norm compile -> Cached: true, byte-identical outputs.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"compile", "--dir", appDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("repeat norm compile failed (code %d): stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(strings.ToLower(stdout.String()), "cached") {
		t.Fatalf("expected cached compile output, got stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	assertBytesEqual(t, "0001_init.sql", mustReadFile(t, mig1Path), mig1Day1)
	assertBytesEqual(t, "store.go", mustReadFile(t, storePath), storeDay1)
	assertBytesEqual(t, "schema.lock.json", mustReadFile(t, lockPath), lockDay1)
	assertBytesEqual(t, "manifest.json", mustReadFile(t, manifestPath), manifestDay1)

	// 4. norm verify -> passes completely offline.
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"verify", "--dir", appDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("norm verify failed (code %d): stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	// 5a. Hand-edit internal/store/store.go -> norm verify catches drift and fails non-zero.
	if err := os.WriteFile(storePath, append(append([]byte{}, storeDay1...), []byte("\n// hand edit\n")...), 0o644); err != nil {
		t.Fatalf("hand-edit store.go: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"verify", "--dir", appDir}, &stdout, &stderr); code == 0 {
		t.Fatalf("expected norm verify to fail after hand-editing store.go, got exit 0")
	}
	// Restore store.go.
	if err := os.WriteFile(storePath, storeDay1, 0o644); err != nil {
		t.Fatalf("restore store.go: %v", err)
	}

	// 5b. Hand-edit norm.jsonc -> norm verify catches drift and fails non-zero.
	origSpec := mustReadFile(t, specPath)
	driftedSpec := strings.Replace(string(origSpec), `"title"`, `"label"`, 1)
	if driftedSpec == string(origSpec) {
		// Fallback mutation if starter spec doesn't have "title".
		driftedSpec = strings.Replace(string(origSpec), `"name"`, `"label"`, 1)
	}
	if err := os.WriteFile(specPath, []byte(driftedSpec), 0o644); err != nil {
		t.Fatalf("hand-edit norm.jsonc: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"verify", "--dir", appDir}, &stdout, &stderr); code == 0 {
		t.Fatalf("expected norm verify to fail after hand-editing norm.jsonc, got exit 0")
	}

	// 6. Add a nullable column in norm.jsonc -> norm diff shows AddColumn -> norm compile emits 0002_*.sql.
	day2Spec := `{
  // Day-2 schema with added nullable notes column.
  "module": "items",
  "targets": ["sqlite"],
  "tables": {
    "items": {
      "columns": {
        "id": { "type": "text", "primary_key": true, "not_null": true },
        "name": { "type": "text", "not_null": true },
        "notes": { "type": "text" }
      }
    }
  }
}
`
	if err := os.WriteFile(specPath, []byte(day2Spec), 0o644); err != nil {
		t.Fatalf("write day-2 spec: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"diff", "--dir", appDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("day-2 norm diff failed (code %d): stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "add_column") || !strings.Contains(stdout.String(), "items.notes") {
		t.Fatalf("expected diff output to mention add_column items.notes, got %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"compile", "--dir", appDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("day-2 norm compile failed (code %d): stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	assertBytesEqual(t, "0001_init.sql after day-2", mustReadFile(t, mig1Path), mig1Day1)
	migs, err := os.ReadDir(filepath.Join(appDir, "migrations"))
	if err != nil {
		t.Fatalf("read migrations dir: %v", err)
	}
	var mig2Name string
	for _, m := range migs {
		if strings.HasPrefix(m.Name(), "0002_") && strings.HasSuffix(m.Name(), ".sql") {
			mig2Name = m.Name()
		}
	}
	if mig2Name == "" {
		t.Fatalf("expected a 0002_*.sql migration after day-2 compile, found: %v", migs)
	}

	storeDay2 := mustReadFile(t, storePath)
	lockDay2 := mustReadFile(t, lockPath)
	manifestDay2 := mustReadFile(t, manifestPath)
	mig2Day2 := mustReadFile(t, filepath.Join(appDir, "migrations", mig2Name))

	// 7. Drop a column without --allow-destructive -> norm diff and norm compile refuse non-zero and leave files untouched.
	dropSpec := `{
  "module": "items",
  "targets": ["sqlite"],
  "tables": {
    "items": {
      "columns": {
        "id": { "type": "text", "primary_key": true, "not_null": true },
        "name": { "type": "text", "not_null": true }
      }
    }
  }
}
`
	if err := os.WriteFile(specPath, []byte(dropSpec), 0o644); err != nil {
		t.Fatalf("write destructive spec: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"diff", "--dir", appDir}, &stdout, &stderr); code == 0 {
		t.Fatalf("expected norm diff to refuse destructive drop without --allow-destructive, got exit 0")
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"compile", "--dir", appDir}, &stdout, &stderr); code == 0 {
		t.Fatalf("expected norm compile to refuse destructive drop without --allow-destructive, got exit 0")
	}

	assertBytesEqual(t, "0001_init.sql unchanged after refused drop", mustReadFile(t, mig1Path), mig1Day1)
	assertBytesEqual(t, "0002_*.sql unchanged after refused drop", mustReadFile(t, filepath.Join(appDir, "migrations", mig2Name)), mig2Day2)
	assertBytesEqual(t, "store.go unchanged after refused drop", mustReadFile(t, storePath), storeDay2)
	assertBytesEqual(t, "schema.lock.json unchanged after refused drop", mustReadFile(t, lockPath), lockDay2)
	assertBytesEqual(t, "manifest.json unchanged after refused drop", mustReadFile(t, manifestPath), manifestDay2)

	// 8. Prove generated internal/store/store.go compiles and passes `go test -race ./...`
	// in a standalone plain Go module with ZERO norm or database-driver imports.
	assertStdlibOnlyImports(t, storeDay2)

	if err := os.WriteFile(filepath.Join(appDir, "go.mod"), []byte("module example.com/plainapp\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatalf("write plain app go.mod: %v", err)
	}
	storeSmokeTest := `package store

import "testing"

func TestStoreConstructsStandalone(t *testing.T) {
	if s := NewStore(nil); s == nil {
		t.Fatal("NewStore(nil) returned nil")
	}
}
`
	if err := os.WriteFile(filepath.Join(appDir, "internal", "store", "store_test.go"), []byte(storeSmokeTest), 0o644); err != nil {
		t.Fatalf("write plain app store_test.go: %v", err)
	}

	cmd := exec.Command("go", "test", "-race", "./...")
	cmd.Dir = appDir
	cmd.Env = append(os.Environ(), "GOPROXY=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("standalone plain Go app `go test -race ./...` failed: %v\n%s", err, string(out))
	}
}

func TestCLIPostgresWorkflowEndToEnd(t *testing.T) {
	t.Setenv("NORM_API_KEY", "")
	t.Setenv("NORM_API_BASE", "")
	t.Setenv("NORM_MODEL", "")

	appDir := t.TempDir()
	specPath := filepath.Join(appDir, "norm.jsonc")
	spec := `{
  "module": "pgitems",
  "targets": ["postgres"],
  "tables": {
    "items": {
      "columns": {
        "id": { "type": "text", "primary_key": true, "not_null": true },
        "name": { "type": "text", "not_null": true },
        "score": { "type": "int" },
        "meta": { "type": "json", "not_null": true },
        "seen_at": { "type": "timestamp" },
        "data": { "type": "blob" }
      }
    }
  }
}
`
	if err := os.WriteFile(specPath, []byte(spec), 0o644); err != nil {
		t.Fatalf("write postgres spec: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if code := run([]string{"diff", "--dir", appDir}, &stdout, &stderr); code != 0 {
		t.Fatalf("norm diff (postgres) failed (code %d): stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "items") {
		t.Fatalf("expected diff output to mention items table, got %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"compile", "--dir", appDir, "--target", "postgres"}, &stdout, &stderr); code != 0 {
		t.Fatalf("norm compile --target postgres failed (code %d): stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "postgres") {
		t.Fatalf("expected compile output to mention postgres, got %q", stdout.String())
	}

	mig1Path := filepath.Join(appDir, "migrations", "0001_init.sql")
	storePath := filepath.Join(appDir, "internal", "store", "store.go")
	lockPath := filepath.Join(appDir, "schema.lock.json")
	manifestPath := filepath.Join(appDir, "gen", "manifest.json")
	mig1Day1 := mustReadFile(t, mig1Path)
	if !strings.Contains(string(mig1Day1), "JSONB") {
		t.Fatalf("expected postgres JSONB column type in migration, got:\n%s", mig1Day1)
	}
	storeDay1 := mustReadFile(t, storePath)
	lockDay1 := mustReadFile(t, lockPath)
	manifestDay1 := mustReadFile(t, manifestPath)

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"compile", "--dir", appDir, "--target", "postgres"}, &stdout, &stderr); code != 0 {
		t.Fatalf("cached norm compile --target postgres failed (code %d): stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(strings.ToLower(stdout.String()), "cached") {
		t.Fatalf("expected cached compile output, got stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	assertBytesEqual(t, "0001_init.sql", mustReadFile(t, mig1Path), mig1Day1)
	assertBytesEqual(t, "store.go", mustReadFile(t, storePath), storeDay1)
	assertBytesEqual(t, "schema.lock.json", mustReadFile(t, lockPath), lockDay1)
	assertBytesEqual(t, "manifest.json", mustReadFile(t, manifestPath), manifestDay1)

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"verify", "--dir", appDir, "--target", "postgres"}, &stdout, &stderr); code != 0 {
		t.Fatalf("norm verify --target postgres failed (code %d): stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	if err := os.WriteFile(storePath, append(append([]byte{}, storeDay1...), []byte("\n// hand edit\n")...), 0o644); err != nil {
		t.Fatalf("hand-edit store.go: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"verify", "--dir", appDir, "--target", "postgres"}, &stdout, &stderr); code == 0 {
		t.Fatalf("expected norm verify --target postgres to fail after hand-editing store.go, got exit 0")
	}
	if err := os.WriteFile(storePath, storeDay1, 0o644); err != nil {
		t.Fatalf("restore store.go: %v", err)
	}

	assertStdlibOnlyImports(t, storeDay1)
}

func assertStdlibOnlyImports(t *testing.T, src []byte) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "store.go", src, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("parse store.go imports: %v", err)
	}
	for _, imp := range file.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			t.Fatalf("unquote import %s: %v", imp.Path.Value, err)
		}
		if strings.Contains(p, ".") || p == "C" {
			t.Fatalf("generated store.go contains non-stdlib import %q", p)
		}
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func assertBytesEqual(t *testing.T, label string, got, want []byte) {
	t.Helper()
	if !bytes.Equal(got, want) {
		t.Fatalf("%s mismatch:\ngot:\n%s\nwant:\n%s", label, string(got), string(want))
	}
}

// crmTransferSpec is the identical multi-table norm.jsonc contract shared by
// the SQLite source and PostgreSQL target module directories: clients (parent)
// and accounts (child, foreign key to clients.id) across all six column types.
const crmTransferSpec = `{
  // CRM module: clients (parent) and accounts (child) across all six column types.
  "module": "crm",
  "targets": ["sqlite", "postgres"],
  "tables": {
    "clients": {
      "columns": {
        "id": { "type": "text", "primary_key": true, "not_null": true },
        "name": { "type": "text", "not_null": true },
        "active": { "type": "bool", "not_null": true },
        "meta": { "type": "json", "not_null": true },
        "updated_at": { "type": "timestamp" },
        "score": { "type": "int" },
        "flag": { "type": "bool" },
        "avatar": { "type": "blob" }
      }
    },
    "accounts": {
      "columns": {
        "id": { "type": "text", "primary_key": true, "not_null": true },
        "client_id": { "type": "text", "not_null": true, "references": { "table": "clients", "column": "id" } },
        "balance": { "type": "int", "not_null": true },
        "memo": { "type": "text" }
      }
    }
  }
}`

// crmSeedSQL seeds the SQLite source with rows across both parent and child
// tables, including a nanosecond-precision timestamp and NULLs.
const crmSeedSQL = `
INSERT INTO "clients" ("id","name","active","meta","updated_at","score","flag","avatar") VALUES ('c1','Acme Corp',true,'{"plan":"gold"}','2026-12-30T12:34:56.123456789Z',42,true,X'61766174617231');
INSERT INTO "clients" ("id","name","active","meta","updated_at","score","flag","avatar") VALUES ('c2','Globex',false,'{"plan":"silver"}',NULL,NULL,false,NULL);
INSERT INTO "accounts" ("id","client_id","balance","memo") VALUES ('a1','c1',1000,'memo one');
INSERT INTO "accounts" ("id","client_id","balance","memo") VALUES ('a2','c1',2000,NULL);
INSERT INTO "accounts" ("id","client_id","balance","memo") VALUES ('a3','c2',-7,'memo, two');
`

func TestCLITransferDataFlagsAndRedaction(t *testing.T) {
	// No AI env vars, and no PostgreSQL DSN fallback available.
	t.Setenv("NORM_API_KEY", "")
	t.Setenv("NORM_API_BASE", "")
	t.Setenv("NORM_MODEL", "")
	t.Setenv("NORM_POSTGRES_DSN", "")

	emptyDB := filepath.Join(t.TempDir(), "empty.db")
	if err := os.WriteFile(emptyDB, nil, 0o644); err != nil {
		t.Fatalf("write empty sqlite db: %v", err)
	}

	assertTransferFails := func(args []string, wantCode int) {
		var stdout, stderr bytes.Buffer
		code := run(append([]string{"transfer-data"}, args...), &stdout, &stderr)
		if code != wantCode {
			t.Fatalf("expected exit %d for args %v, got %d (stdout=%q stderr=%q)", wantCode, args, code, stdout.String(), stderr.String())
		}
	}

	assertNoSupersecret := func(what string, stdout, stderr bytes.Buffer) {
		t.Helper()
		if strings.Contains(stdout.String(), "supersecret") || strings.Contains(stderr.String(), "supersecret") {
			t.Fatalf("raw password leaked to %s output: stdout=%q stderr=%q", what, stdout.String(), stderr.String())
		}
	}

	writeRedactSpec := func(dir string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "norm.jsonc"), []byte(`{"module":"redact","targets":["postgres"],"tables":{"t":{"columns":{"id":{"type":"text","primary_key":true,"not_null":true}}}}}`), 0o644); err != nil {
			t.Fatalf("write redact norm.jsonc: %v", err)
		}
	}

	t.Run("missing_from_sqlite", func(t *testing.T) {
		assertTransferFails([]string{"--to-postgres", "postgres://appuser:pw@127.0.0.1:1/db", "--batch-size", "1"}, 2)
	})

	t.Run("missing_to_postgres_without_env", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run([]string{"transfer-data", "--from-sqlite", emptyDB, "--batch-size", "1", "--dry-run"}, &stdout, &stderr)
		if code != 2 {
			t.Fatalf("expected exit 2 for missing --to-postgres, got %d (stdout=%q stderr=%q)", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "to-postgres") && !strings.Contains(stderr.String(), "NORM_POSTGRES_DSN") {
			t.Fatalf("expected actionable missing-DSN error, got stderr=%q", stderr.String())
		}
	})

	t.Run("batch_size_zero", func(t *testing.T) {
		assertTransferFails([]string{"--from-sqlite", emptyDB, "--to-postgres", "postgres://appuser:pw@127.0.0.1:1/db", "--batch-size", "0"}, 2)
	})

	t.Run("batch_size_negative", func(t *testing.T) {
		assertTransferFails([]string{"--from-sqlite", emptyDB, "--to-postgres", "postgres://appuser:pw@127.0.0.1:1/db", "--batch-size", "-5"}, 2)
	})

	t.Run("password_redacted_in_output", func(t *testing.T) {
		// A valid norm.jsonc in --dir so validation reaches the PostgreSQL
		// connection attempt (where the redacted DSN is printed).
		redactDir := t.TempDir()
		writeRedactSpec(redactDir)
		dsn := "postgres://appuser:supersecret@127.0.0.1:1/mydb"
		var stdout, stderr bytes.Buffer
		code := run([]string{"transfer-data", "--dir", redactDir, "--from-sqlite", emptyDB, "--to-postgres", dsn, "--dry-run"}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("expected non-zero exit for unreachable postgres, got 0 (stdout=%q stderr=%q)", stdout.String(), stderr.String())
		}
		assertNoSupersecret("dry-run", stdout, stderr)
		if !strings.Contains(stderr.String(), "REDACTED") {
			t.Fatalf("expected redacted DSN in error output, got stderr=%q", stderr.String())
		}
	})

	t.Run("malformed_url_dry_run_redacts_password", func(t *testing.T) {
		redactDir := t.TempDir()
		writeRedactSpec(redactDir)
		dsn := "postgres://appuser:supersecret@127.0.0.1:notaport/mydb"
		var stdout, stderr bytes.Buffer
		code := run([]string{"transfer-data", "--dir", redactDir, "--from-sqlite", emptyDB, "--to-postgres", dsn, "--dry-run"}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("expected non-zero exit for malformed url on dry-run, got 0 (stdout=%q stderr=%q)", stdout.String(), stderr.String())
		}
		assertNoSupersecret("dry-run", stdout, stderr)
		if !strings.Contains(stderr.String(), "REDACTED") {
			t.Fatalf("expected redacted DSN in dry-run error output, got stderr=%q", stderr.String())
		}
	})

	t.Run("malformed_url_transfer_redacts_password", func(t *testing.T) {
		redactDir := t.TempDir()
		writeRedactSpec(redactDir)
		dsn := "postgres://appuser:supersecret@127.0.0.1:notaport/mydb"
		var stdout, stderr bytes.Buffer
		code := run([]string{"transfer-data", "--dir", redactDir, "--from-sqlite", emptyDB, "--to-postgres", dsn}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("expected non-zero exit for malformed url on transfer, got 0 (stdout=%q stderr=%q)", stdout.String(), stderr.String())
		}
		assertNoSupersecret("transfer", stdout, stderr)
		if !strings.Contains(stderr.String(), "REDACTED") {
			t.Fatalf("expected redacted DSN in transfer error output, got stderr=%q", stderr.String())
		}
	})

	t.Run("keyword_single_quoted_password_redacted", func(t *testing.T) {
		redactDir := t.TempDir()
		writeRedactSpec(redactDir)
		dsn := "host=127.0.0.1 port=1 user=appuser password='my secret pass' dbname=mydb"
		var stdout, stderr bytes.Buffer
		code := run([]string{"transfer-data", "--dir", redactDir, "--from-sqlite", emptyDB, "--to-postgres", dsn, "--dry-run"}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("expected non-zero exit for unreachable postgres, got 0 (stdout=%q stderr=%q)", stdout.String(), stderr.String())
		}
		if strings.Contains(stdout.String(), "my secret pass") || strings.Contains(stderr.String(), "my secret pass") {
			t.Fatalf("raw password leaked to output: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		if strings.Contains(stdout.String(), "secret") || strings.Contains(stderr.String(), "secret") {
			t.Fatalf("raw password fragment leaked to output: stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "REDACTED") {
			t.Fatalf("expected redacted DSN in error output, got stderr=%q", stderr.String())
		}
	})

	t.Run("postgres_dsn_from_env_fallback", func(t *testing.T) {
		t.Setenv("NORM_POSTGRES_DSN", "postgres://appuser:supersecret@127.0.0.1:1/mydb")
		redactDir := t.TempDir()
		writeRedactSpec(redactDir)
		var stdout, stderr bytes.Buffer
		code := run([]string{"transfer-data", "--dir", redactDir, "--from-sqlite", emptyDB, "--dry-run"}, &stdout, &stderr)
		if code == 0 {
			t.Fatalf("expected non-zero exit for unreachable postgres, got 0 (stdout=%q stderr=%q)", stdout.String(), stderr.String())
		}
		if strings.Contains(stderr.String(), "to-postgres is required") || strings.Contains(stderr.String(), "NORM_POSTGRES_DSN") {
			t.Fatalf("expected NORM_POSTGRES_DSN fallback to satisfy --to-postgres, got stderr=%q", stderr.String())
		}
		assertNoSupersecret("env-fallback dry-run", stdout, stderr)
		if !strings.Contains(stderr.String(), "REDACTED") {
			t.Fatalf("expected redacted DSN in error output, got stderr=%q", stderr.String())
		}
	})
}

func TestCLITransferDataEndToEnd(t *testing.T) {
	// No AI env vars: deterministic compile/transfer only.
	t.Setenv("NORM_API_KEY", "")
	t.Setenv("NORM_API_BASE", "")
	t.Setenv("NORM_MODEL", "")

	sqliteDir := t.TempDir()
	pgDir := t.TempDir()

	specBytes := []byte(crmTransferSpec)
	if err := os.WriteFile(filepath.Join(sqliteDir, "norm.jsonc"), specBytes, 0o644); err != nil {
		t.Fatalf("write sqlite norm.jsonc: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pgDir, "norm.jsonc"), specBytes, 0o644); err != nil {
		t.Fatalf("write postgres norm.jsonc: %v", err)
	}

	var stdout, stderr bytes.Buffer
	reset := func() { stdout.Reset(); stderr.Reset() }

	// Step 1: compile the SQLite target, then create and seed a real SQLite
	// database from the emitted migration.
	reset()
	if code := run([]string{"compile", "--dir", sqliteDir, "--target", "sqlite"}, &stdout, &stderr); code != 0 {
		t.Fatalf("norm compile --target sqlite failed (code %d): stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	sqlitePath := filepath.Join(sqliteDir, "crm.db")
	if err := execSQLiteScript(sqlitePath, string(mustReadFile(t, filepath.Join(sqliteDir, "migrations", "0001_init.sql")))); err != nil {
		t.Fatalf("apply sqlite migration: %v", err)
	}
	if err := execSQLiteScript(sqlitePath, crmSeedSQL); err != nil {
		t.Fatalf("seed sqlite database: %v", err)
	}
	shaBefore := sha256File(t, sqlitePath)

	// Step 2: compile the PostgreSQL target (emits 0001_init.sql for postgres).
	reset()
	if code := run([]string{"compile", "--dir", pgDir, "--target", "postgres"}, &stdout, &stderr); code != 0 {
		t.Fatalf("norm compile --target postgres failed (code %d): stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	migPG := string(mustReadFile(t, filepath.Join(pgDir, "migrations", "0001_init.sql")))

	// Step 3: start a test-scoped embedded PostgreSQL 18 instance, create an
	// isolated database, and apply the emitted PostgreSQL migration.
	_, _, pgAdminDSN := startEmbeddedPostgres18(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	admin, err := sql.Open("pgx", pgAdminDSN)
	if err != nil {
		t.Fatalf("open admin postgres: %v", err)
	}
	defer admin.Close()

	dbName := "norm_cli_" + strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			return r
		}
		return '_'
	}, t.Name())
	if _, err := admin.ExecContext(ctx, `CREATE DATABASE "`+dbName+`"`); err != nil {
		t.Fatalf("create database %q: %v", dbName, err)
	}
	t.Cleanup(func() {
		ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel2()
		admin2, err := sql.Open("pgx", pgAdminDSN)
		if err != nil {
			return
		}
		defer admin2.Close()
		_, _ = admin2.ExecContext(ctx2, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, dbName)
		_, _ = admin2.ExecContext(ctx2, `DROP DATABASE IF EXISTS "`+dbName+`"`)
	})

	testDSN := strings.Replace(pgAdminDSN, "/postgres?", "/"+dbName+"?", 1)
	pgDB, err := sql.Open("pgx", testDSN)
	if err != nil {
		t.Fatalf("open test postgres: %v", err)
	}
	t.Cleanup(func() { _ = pgDB.Close() })

	stmts, err := sqlsplit.Split(migPG)
	if err != nil {
		t.Fatalf("split postgres migration: %v", err)
	}
	for _, stmt := range stmts {
		if _, err := pgDB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("apply postgres migration statement %q: %v", stmt[:min(len(stmt), 60)], err)
		}
	}

	pgCount := func(table string) int64 {
		var n int64
		if err := pgDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM "`+table+`"`).Scan(&n); err != nil {
			t.Fatalf("count postgres rows in %q: %v", table, err)
		}
		return n
	}
	if got := pgCount("clients"); got != 0 {
		t.Fatalf("expected empty clients table before transfer, got %d", got)
	}
	if got := pgCount("accounts"); got != 0 {
		t.Fatalf("expected empty accounts table before transfer, got %d", got)
	}

	rawDSNLeakMarker := "postgres:postgres@127.0.0.1:"
	assertNoRawDSN := func(what string) {
		t.Helper()
		if strings.Contains(stdout.String(), rawDSNLeakMarker) || strings.Contains(stderr.String(), rawDSNLeakMarker) {
			t.Fatalf("raw postgres DSN (password) leaked in %s: stdout=%q stderr=%q", what, stdout.String(), stderr.String())
		}
	}

	// Step 4: dry-run -> exit 0, planned table order (clients before accounts)
	// and row counts, writes 0 rows to PostgreSQL, password never unredacted.
	reset()
	if code := run([]string{"transfer-data", "--dir", pgDir, "--from-sqlite", sqlitePath, "--to-postgres", testDSN, "--dry-run"}, &stdout, &stderr); code != 0 {
		t.Fatalf("dry-run transfer failed (code %d): stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	out := stdout.String()
	clientsIdx := strings.Index(out, "clients: 2 rows")
	accountsIdx := strings.Index(out, "accounts: 3 rows")
	if clientsIdx < 0 || accountsIdx < 0 || clientsIdx > accountsIdx {
		t.Fatalf("expected dry-run plan to list clients (parent) before accounts (child), got:\n%s", out)
	}
	if !strings.Contains(out, "total rows: 5") || !strings.Contains(out, "(dry-run: 0 rows written)") {
		t.Fatalf("expected dry-run total and '0 rows written', got:\n%s", out)
	}
	if !strings.Contains(out, "total rows: 5") || !strings.Contains(out, "(dry-run: 0 rows written)") {
		t.Fatalf("expected dry-run total and '0 rows written', got:\n%s", out)
	}
	if !strings.Contains(out, "postgres://postgres:REDACTED@") {
		t.Fatalf("expected dry-run summary to use transfer.RedactDSN, got:\n%s", out)
	}
	assertNoRawDSN("dry-run output")
	if got := pgCount("clients"); got != 0 {
		t.Fatalf("dry-run wrote rows to clients (%d); expected 0", got)
	}
	if got := pgCount("accounts"); got != 0 {
		t.Fatalf("dry-run wrote rows to accounts (%d); expected 0", got)
	}

	// Step 5: normal transfer -> exit 0, parity-verified summary, PostgreSQL
	// holds all rows, source SQLite SHA-256 byte-identical.
	reset()
	if code := run([]string{"transfer-data", "--dir", pgDir, "--from-sqlite", sqlitePath, "--to-postgres", testDSN}, &stdout, &stderr); code != 0 {
		t.Fatalf("transfer failed (code %d): stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	out = stdout.String()
	if !strings.Contains(out, "parity verified") {
		t.Fatalf("expected 'parity verified' in transfer summary, got:\n%s", out)
	}
	if !strings.Contains(out, "transferred 5 rows across 2 tables") {
		t.Fatalf("expected transferred row total in summary, got:\n%s", out)
	}
	if !strings.Contains(out, "clients: 2 rows") || !strings.Contains(out, "accounts: 3 rows") {
		t.Fatalf("expected per-table row counts in summary, got:\n%s", out)
	}
	if !strings.Contains(out, "postgres://postgres:REDACTED@") {
		t.Fatalf("expected transfer summary to use transfer.RedactDSN, got:\n%s", out)
	}
	assertNoRawDSN("transfer output")
	if got := pgCount("clients"); got != 2 {
		t.Fatalf("expected 2 clients rows in postgres, got %d", got)
	}
	if got := pgCount("accounts"); got != 3 {
		t.Fatalf("expected 3 accounts rows in postgres, got %d", got)
	}
	expectedTS, err := time.Parse(time.RFC3339Nano, "2026-12-30T12:34:56.123456789Z")
	if err != nil {
		t.Fatalf("parse expected timestamp: %v", err)
	}
	var updatedAt time.Time
	if err := pgDB.QueryRowContext(ctx, `SELECT "updated_at" FROM "clients" WHERE "id" = $1`, "c1").Scan(&updatedAt); err != nil {
		t.Fatalf("read migrated timestamp: %v", err)
	}
	if !updatedAt.UTC().Round(time.Microsecond).Equal(expectedTS.UTC().Round(time.Microsecond)) {
		t.Fatalf("expected nanosecond seed timestamp rounded to microsecond (%s), got %v", expectedTS.UTC().Round(time.Microsecond), updatedAt)
	}
	if shaAfter := sha256File(t, sqlitePath); shaAfter != shaBefore {
		t.Fatalf("source SQLite SHA-256 changed during transfer: before=%s after=%s", shaBefore, shaAfter)
	}

	// Step 6: repeat transfer against the now-populated target -> non-zero,
	// refusing to write into non-empty tables.
	reset()
	if code := run([]string{"transfer-data", "--dir", pgDir, "--from-sqlite", sqlitePath, "--to-postgres", testDSN}, &stdout, &stderr); code == 0 {
		t.Fatalf("expected repeat transfer into non-empty target to fail, got exit 0 (stdout=%s stderr=%s)", stdout.String(), stderr.String())
	}
	assertNoRawDSN("repeat transfer output")
	if !strings.Contains(stderr.String(), "not empty") {
		t.Fatalf("expected repeat transfer error to mention the non-empty target, got stderr=%q", stderr.String())
	}
	if got := pgCount("clients"); got != 2 {
		t.Fatalf("expected clients rows to stay 2 after refused repeat transfer, got %d", got)
	}
	if got := pgCount("accounts"); got != 3 {
		t.Fatalf("expected accounts rows to stay 3 after refused repeat transfer, got %d", got)
	}
}

// startEmbeddedPostgres18 starts a test-scoped embedded PostgreSQL 18 instance
// on a dynamic free local port, reusing $NORM_EPG_CACHE (default
// os.UserCacheDir()/norm/epg-cache), and registers a t.Cleanup that stops the
// instance and removes its run directory so zero postgres processes remain.
func startEmbeddedPostgres18(t *testing.T) (port uint32, runDir string, adminDSN string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick free postgres port: %v", err)
	}
	port = uint32(ln.Addr().(*net.TCPAddr).Port)
	_ = ln.Close()

	runDir, err = os.MkdirTemp("", "norm-epg-cli-*")
	if err != nil {
		t.Fatalf("create postgres runtime directory: %v", err)
	}

	cacheDir := os.Getenv("NORM_EPG_CACHE")
	if cacheDir == "" {
		if userCache, err := os.UserCacheDir(); err == nil && userCache != "" {
			cacheDir = filepath.Join(userCache, "norm", "epg-cache")
		} else {
			cacheDir = filepath.Join(os.TempDir(), "norm-epg-cache")
		}
	}

	config := embeddedpostgres.DefaultConfig().
		Version(embeddedpostgres.V18).
		Port(port).
		RuntimePath(filepath.Join(runDir, "runtime")).
		DataPath(filepath.Join(runDir, "data")).
		CachePath(cacheDir).
		StartParameters(map[string]string{"deadlock_timeout": "50ms"}).
		StartTimeout(2 * time.Minute).
		Logger(io.Discard)

	epg := embeddedpostgres.NewDatabase(config)
	if err := epg.Start(); err != nil {
		_ = os.RemoveAll(runDir)
		t.Fatalf("start embedded postgres 18: %v", err)
	}

	t.Cleanup(func() {
		_ = epg.Stop()
		_ = os.RemoveAll(runDir)
	})

	return port, runDir, fmt.Sprintf("postgres://postgres:postgres@127.0.0.1:%d/postgres?sslmode=disable", port)
}

// execSQLiteScript creates (if needed) the SQLite database at path and runs
// each statement from sqlsplit.Split (semicolons inside quoted literals and
// identifiers are preserved) against it.
func execSQLiteScript(path, script string) error {
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		return err
	}
	defer db.Close()
	stmts, err := sqlsplit.Split(script)
	if err != nil {
		return err
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// sha256File returns the hex SHA-256 of the file at path.
func sha256File(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
