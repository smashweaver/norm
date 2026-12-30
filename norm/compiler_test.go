package norm_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/smashweaver/norm/norm"
)

type fakeEngine struct {
	name          string
	caps          norm.Capabilities
	emitMigration func(spec norm.Spec, diff norm.SchemaDiff, existingCount int) (norm.MigrationFile, error)
	emitStore     func(spec norm.Spec, storePackage string) ([]byte, error)
	verifyFn      func(ctx context.Context, req norm.VerifyRequest) (norm.VerifyResult, error)
	verifyCalls   int
}

func (f *fakeEngine) Name() string                    { return f.name }
func (f *fakeEngine) Capabilities() norm.Capabilities { return f.caps }
func (f *fakeEngine) DialectRules(_ norm.Spec) string { return "use stdlib only" }

func (f *fakeEngine) EmitMigration(spec norm.Spec, diff norm.SchemaDiff, existingCount int) (norm.MigrationFile, error) {
	if f.emitMigration != nil {
		return f.emitMigration(spec, diff, existingCount)
	}
	return norm.MigrationFile{
		Name:    fmt.Sprintf("%04d_init.sql", existingCount+1),
		Content: []byte("CREATE TABLE IF NOT EXISTS clients (id TEXT PRIMARY KEY);\n"),
	}, nil
}

func (f *fakeEngine) EmitDeterministicStore(spec norm.Spec, storePackage string) ([]byte, error) {
	if f.emitStore != nil {
		return f.emitStore(spec, storePackage)
	}
	return []byte("package store\n\nimport \"context\"\n\ntype Store struct{}\n\nfunc (s *Store) Ping(_ context.Context) error { return nil }\n"), nil
}

func (f *fakeEngine) Verify(ctx context.Context, req norm.VerifyRequest) (norm.VerifyResult, error) {
	f.verifyCalls++
	if f.verifyFn != nil {
		return f.verifyFn(ctx, req)
	}
	return norm.VerifyResult{Passed: true, Summary: "ok"}, nil
}

type fakeLowerer struct {
	calls     int
	feedbacks []string
	fn        func(ctx context.Context, req norm.LowerRequest) (norm.LowerResult, error)
}

func (l *fakeLowerer) Lower(ctx context.Context, req norm.LowerRequest) (norm.LowerResult, error) {
	l.calls++
	if fb, ok := norm.FeedbackFromContext(ctx); ok {
		l.feedbacks = append(l.feedbacks, fb)
	}
	return l.fn(ctx, req)
}

const sampleDeterministicSpec = `{
	"module": "ledger",
	"targets": ["sqlite"],
	"tables": {
		"clients": {
			"columns": {
				"id": { "type": "text", "primary_key": true, "not_null": true }
			}
		}
	}
}`

const sampleCustomSpec = `{
	"module": "ledger",
	"targets": ["sqlite"],
	"tables": {
		"clients": {
			"columns": {
				"id": { "type": "text", "primary_key": true, "not_null": true }
			}
		}
	},
	"operations": {
		"transfer": { "kind": "write", "custom": true, "targets": ["sqlite"] }
	}
}`

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func assertNoGeneratedFiles(t *testing.T, dir string) {
	t.Helper()
	for _, rel := range []string{
		"schema.lock.json",
		"gen/manifest.json",
		"internal/store/store.go",
		"migrations/0001_init.sql",
	} {
		if _, err := os.Stat(filepath.Join(dir, rel)); err == nil {
			t.Errorf("expected %s NOT to be written", rel)
		}
	}
}

func TestCompileCapabilityRejection(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleCustomSpec))

	eng := &fakeEngine{
		name: "sqlite",
		caps: norm.Capabilities{ReadOnly: true},
	}
	reg := norm.NewRegistry(eng)

	_, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir:      dir,
		Registry: reg,
		Options:  norm.CompileOptions{Target: "sqlite"},
	})
	if err == nil {
		t.Fatal("expected capability error for write op on read-only target")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "read-only") {
		t.Errorf("error %q does not mention read-only", err.Error())
	}
	assertNoGeneratedFiles(t, dir)
}

func TestCompileZeroCallHashCaching(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleDeterministicSpec))

	eng := &fakeEngine{name: "sqlite"}
	reg := norm.NewRegistry(eng)
	low := &fakeLowerer{
		fn: func(_ context.Context, _ norm.LowerRequest) (norm.LowerResult, error) {
			return norm.LowerResult{}, fmt.Errorf("lowerer must not be called")
		},
	}

	first, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir:      dir,
		Registry: reg,
		Lowerer:  low,
		Options:  norm.CompileOptions{Target: "sqlite"},
	})
	if err != nil {
		t.Fatalf("first Compile failed: %v", err)
	}
	if first.Cached {
		t.Error("first compile should not be cached")
	}
	if first.Attempts != 1 {
		t.Errorf("first compile attempts = %d, want 1", first.Attempts)
	}
	if low.calls != 0 {
		t.Errorf("lowerer called %d times for deterministic spec", low.calls)
	}

	second, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir:      dir,
		Registry: reg,
		Lowerer:  low,
		Options:  norm.CompileOptions{Target: "sqlite"},
	})
	if err != nil {
		t.Fatalf("second Compile failed: %v", err)
	}
	if !second.Cached {
		t.Error("second compile with unchanged spec should be cached")
	}
	if second.Attempts != 0 {
		t.Errorf("second compile attempts = %d, want 0", second.Attempts)
	}
	if eng.verifyCalls != 1 {
		t.Errorf("expected verify to be called once total, got %d", eng.verifyCalls)
	}
}

func TestCompileBoundedRepairLoopWithFeedback(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleCustomSpec))

	eng := &fakeEngine{
		name: "sqlite",
		verifyFn: func(_ context.Context, req norm.VerifyRequest) (norm.VerifyResult, error) {
			if strings.Contains(string(req.Artifacts.StoreGo), "v1Bug") {
				return norm.VerifyResult{
					Passed: false,
					Stderr: "FAIL: TestConcurrentDoubleSpend: database is locked",
				}, nil
			}
			return norm.VerifyResult{Passed: true, Summary: "all green"}, nil
		},
	}
	low := &fakeLowerer{
		fn: func(_ context.Context, req norm.LowerRequest) (norm.LowerResult, error) {
			if req.Attempt == 1 {
				return norm.LowerResult{
					StoreGo: []byte("package store\n\nfunc v1Bug() {}\n"),
				}, nil
			}
			return norm.LowerResult{
				StoreGo: []byte("package store\n\nimport \"context\"\n\nfunc Fixed(_ context.Context) error { return nil }\n"),
			}, nil
		},
	}

	report, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir:      dir,
		Registry: norm.NewRegistry(eng),
		Lowerer:  low,
		Options:  norm.CompileOptions{Target: "sqlite", MaxAttempts: 3},
	})
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}
	if report.Attempts != 2 {
		t.Errorf("Attempts = %d, want 2", report.Attempts)
	}
	if !report.UsedLowerer {
		t.Error("expected UsedLowerer = true")
	}
	if len(low.feedbacks) != 1 || !strings.Contains(low.feedbacks[0], "database is locked") {
		t.Errorf("expected verifier stderr feedback on attempt 2, got %v", low.feedbacks)
	}
}

func TestCompileASTGuardRejectsForbiddenImportsAndPanic(t *testing.T) {
	cases := []struct {
		name    string
		storeGo string
		wantErr string
	}{
		{
			name:    "imports norm",
			storeGo: "package store\n\nimport _ \"github.com/smashweaver/norm/norm\"\n",
			wantErr: "norm",
		},
		{
			name:    "imports go-sqlite3",
			storeGo: "package store\n\nimport _ \"github.com/mattn/go-sqlite3\"\n",
			wantErr: "go-sqlite3",
		},
		{
			name:    "imports pgx",
			storeGo: "package store\n\nimport _ \"github.com/jackc/pgx/v5\"\n",
			wantErr: "pgx",
		},
		{
			name:    "calls panic",
			storeGo: "package store\n\nfunc Boom() { panic(\"no\") }\n",
			wantErr: "panic",
		},
		{
			name:    "imports cgo C",
			storeGo: "package store\n\nimport \"C\"\n",
			wantErr: "cgo",
		},
		{
			name:    "parenthesized panic call",
			storeGo: "package store\n\nfunc Boom() { (panic)(\"no\") }\n",
			wantErr: "panic",
		},
		{
			name:    "log Panic call",
			storeGo: "package store\n\nimport \"log\"\n\nfunc Boom() { log.Panic(\"no\") }\n",
			wantErr: "log.panic",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleDeterministicSpec))

			eng := &fakeEngine{
				name: "sqlite",
				emitStore: func(_ norm.Spec, _ string) ([]byte, error) {
					return []byte(tc.storeGo), nil
				},
			}

			_, err := norm.Compile(context.Background(), norm.CompileInput{
				Dir:      dir,
				Registry: norm.NewRegistry(eng),
				Options:  norm.CompileOptions{Target: "sqlite"},
			})
			if err == nil {
				t.Fatalf("expected AST guard error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantErr)) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
			if eng.verifyCalls != 0 {
				t.Errorf("engine.Verify must not run when AST guard fails; ran %d times", eng.verifyCalls)
			}
			assertNoGeneratedFiles(t, dir)
		})
	}
}

func TestVerifyCommittedOfflineDetectsDrift(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleDeterministicSpec))

	eng := &fakeEngine{name: "sqlite"}
	reg := norm.NewRegistry(eng)

	if _, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir:      dir,
		Registry: reg,
		Options:  norm.CompileOptions{Target: "sqlite"},
	}); err != nil {
		t.Fatalf("Compile failed: %v", err)
	}

	// Clean committed state passes offline verification.
	if err := norm.VerifyCommitted(context.Background(), norm.VerifyInput{
		Dir:      dir,
		Registry: reg,
	}); err != nil {
		t.Fatalf("VerifyCommitted failed on clean state: %v", err)
	}

	// Tamper with committed store.go -> VerifyCommitted must fail.
	storePath := filepath.Join(dir, "internal", "store", "store.go")
	origStore, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("read store.go: %v", err)
	}
	writeFile(t, storePath, append(origStore, []byte("\n// tampered\n")...))
	if err := norm.VerifyCommitted(context.Background(), norm.VerifyInput{
		Dir:      dir,
		Registry: reg,
	}); err == nil {
		t.Fatal("expected VerifyCommitted to fail on tampered store.go")
	}

	// Restore store.go, tamper with norm.jsonc -> VerifyCommitted must fail.
	writeFile(t, storePath, origStore)
	driftedSpec := strings.Replace(sampleDeterministicSpec, `"ledger"`, `"ledger_v2"`, 1)
	writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(driftedSpec))
	if err := norm.VerifyCommitted(context.Background(), norm.VerifyInput{
		Dir:      dir,
		Registry: reg,
	}); err == nil {
		t.Fatal("expected VerifyCommitted to fail on norm.jsonc drift")
	}

	// Restore norm.jsonc, tamper with schema.lock.json body -> VerifyCommitted must fail.
	writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleDeterministicSpec))
	lockPath := filepath.Join(dir, "schema.lock.json")
	origLock, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatalf("read schema.lock.json: %v", err)
	}
	tamperedLock := strings.Replace(string(origLock), `"ledger"`, `"other_mod"`, 1)
	writeFile(t, lockPath, []byte(tamperedLock))
	if err := norm.VerifyCommitted(context.Background(), norm.VerifyInput{
		Dir:      dir,
		Registry: reg,
	}); err == nil {
		t.Fatal("expected VerifyCommitted to fail on tampered schema.lock.json")
	}

	// Restore lock, remove migration file listed in manifest -> VerifyCommitted must fail.
	writeFile(t, lockPath, origLock)
	migPath := filepath.Join(dir, "migrations", "0001_init.sql")
	if err := os.Remove(migPath); err != nil {
		t.Fatalf("remove migration: %v", err)
	}
	if err := norm.VerifyCommitted(context.Background(), norm.VerifyInput{
		Dir:      dir,
		Registry: reg,
	}); err == nil {
		t.Fatal("expected VerifyCommitted to fail when migration listed in manifest is missing")
	}
}

func TestCompileTargetEnforcementAndNeedsLowerer(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleDeterministicSpec))

	reg := norm.NewRegistry(&fakeEngine{name: "sqlite"}, &fakeEngine{name: "postgres"})
	if _, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir:      dir,
		Registry: reg,
		Options:  norm.CompileOptions{Target: "postgres"},
	}); err == nil {
		t.Fatal("expected Compile to reject target not in spec.Targets")
	}

	spec := norm.Spec{
		Module:  "m",
		Targets: []string{"sqlite", "postgres"},
		Tables: map[string]norm.Table{
			"t": {Columns: map[string]norm.Column{"id": {Type: norm.TypeText, PrimaryKey: true}}},
		},
		Operations: map[string]norm.Operation{
			"pg_only_custom": {Kind: norm.OpWrite, Custom: true, Targets: []string{"postgres"}},
		},
	}
	if norm.NeedsLowerer(spec, "sqlite") {
		t.Error("NeedsLowerer(spec, sqlite) = true, want false")
	}
	if !norm.NeedsLowerer(spec, "postgres") {
		t.Error("NeedsLowerer(spec, postgres) = false, want true")
	}
}

func TestCompileRejectsLockWithoutMigrationsAndMissingManifestMigration(t *testing.T) {
	t.Run("prevLock exists with empty migrations dir", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleDeterministicSpec))
		eng := &fakeEngine{name: "sqlite"}
		reg := norm.NewRegistry(eng)

		if _, err := norm.Compile(context.Background(), norm.CompileInput{
			Dir:      dir,
			Registry: reg,
			Options:  norm.CompileOptions{Target: "sqlite"},
		}); err != nil {
			t.Fatalf("initial Compile failed: %v", err)
		}

		if err := os.Remove(filepath.Join(dir, "migrations", "0001_init.sql")); err != nil {
			t.Fatalf("remove migration: %v", err)
		}

		_, err := norm.Compile(context.Background(), norm.CompileInput{
			Dir:      dir,
			Registry: reg,
			Options:  norm.CompileOptions{Target: "sqlite"},
		})
		if err == nil {
			t.Fatal("expected Compile to fail when schema.lock.json exists but migrations/ is empty")
		}
		if !strings.Contains(err.Error(), "migrations/") {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("manifest references missing migration", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleDeterministicSpec))
		eng := &fakeEngine{name: "sqlite"}
		reg := norm.NewRegistry(eng)

		if _, err := norm.Compile(context.Background(), norm.CompileInput{
			Dir:      dir,
			Registry: reg,
			Options:  norm.CompileOptions{Target: "sqlite"},
		}); err != nil {
			t.Fatalf("initial Compile failed: %v", err)
		}

		// Add a second migration file entry to manifest without creating it on disk.
		manifestPath := filepath.Join(dir, "gen", "manifest.json")
		mBytes, err := os.ReadFile(manifestPath)
		if err != nil {
			t.Fatalf("read manifest: %v", err)
		}
		updated := strings.Replace(string(mBytes), `"0001_init.sql":`, `"0002_missing.sql": "sha256:deadbeef", "0001_init.sql":`, 1)
		writeFile(t, manifestPath, []byte(updated))

		_, err = norm.Compile(context.Background(), norm.CompileInput{
			Dir:      dir,
			Registry: reg,
			Options:  norm.CompileOptions{Target: "sqlite"},
		})
		if err == nil {
			t.Fatal("expected Compile to fail when manifest migration is missing")
		}
		if !strings.Contains(err.Error(), "0002_missing.sql") {
			t.Errorf("unexpected error: %v", err)
		}
	})
}
