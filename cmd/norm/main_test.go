package main

import (
	"bytes"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestCLIVersion(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer
	code := run([]string{"version"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr: %s)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "norm ") {
		t.Fatalf("expected version output starting with 'norm ', got %q", stdout.String())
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

	for _, cmd := range []string{"init", "diff", "compile", "verify"} {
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
