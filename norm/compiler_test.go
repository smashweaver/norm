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

// --- Slice 2A paired stored-function plumbing ---

const sampleProcSpecV1 = `{
	"module": "ledger",
	"targets": ["postgres"],
	"tables": {
		"accounts": {
			"columns": {
				"id": { "type": "text", "primary_key": true, "not_null": true },
				"balance_cents": { "type": "int", "not_null": true }
			}
		}
	},
	"operations": {
		"transfer": {
			"kind": "write",
			"custom": true,
			"targets": ["postgres"],
			"description": "transfer v1",
			"errors": ["InsufficientFunds"]
		}
	}
}`

const sampleProcSpecV2 = `{
	"module": "ledger",
	"targets": ["postgres"],
	"tables": {
		"accounts": {
			"columns": {
				"id": { "type": "text", "primary_key": true, "not_null": true },
				"balance_cents": { "type": "int", "not_null": true }
			}
		}
	},
	"operations": {
		"transfer": {
			"kind": "write",
			"custom": true,
			"targets": ["postgres"],
			"description": "transfer v2",
			"errors": ["InsufficientFunds", "AccountNotFound"]
		}
	}
}`

const procSQLV1 = "CREATE OR REPLACE FUNCTION transfer_money() RETURNS void AS $$ BEGIN RAISE NOTICE 'v1'; END; $$ LANGUAGE plpgsql;\n\n\n"
const procSQLV2 = "CREATE OR REPLACE FUNCTION transfer_money() RETURNS void AS $$ BEGIN RAISE NOTICE 'v2'; END; $$ LANGUAGE plpgsql;"

func migrationNames(migs []norm.MigrationFile) []string {
	names := make([]string, 0, len(migs))
	for _, m := range migs {
		names = append(names, m.Name)
	}
	return names
}

func assertNoProcFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "migrations"))
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		t.Fatalf("read migrations dir: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), "_procs.sql") {
			t.Errorf("expected no proc migration written, found %s", e.Name())
		}
	}
}

func TestCompilePairedProcsDay1AndDay2(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleProcSpecV1))

	var gotCaps []bool
	var verifyMigs [][]string
	var verifyExisting [][]string
	eng := &fakeEngine{
		name: "postgres",
		caps: norm.Capabilities{SupportsStoredFunctions: true},
		verifyFn: func(_ context.Context, req norm.VerifyRequest) (norm.VerifyResult, error) {
			verifyMigs = append(verifyMigs, migrationNames(req.Artifacts.Migrations))
			verifyExisting = append(verifyExisting, migrationNames(req.Artifacts.ExistingMigrations))
			return norm.VerifyResult{Passed: true, Summary: "ok"}, nil
		},
	}
	stage := 1
	low := &fakeLowerer{
		fn: func(_ context.Context, req norm.LowerRequest) (norm.LowerResult, error) {
			gotCaps = append(gotCaps, req.Capabilities.SupportsStoredFunctions)
			proc := procSQLV1
			if stage == 2 {
				proc = procSQLV2
			}
			return norm.LowerResult{
				StoreGo: []byte("package store\n\nimport \"context\"\n\ntype Store struct{}\n\nfunc (s *Store) Ping(_ context.Context) error { return nil }\n"),
				ProcSQL: []byte(proc),
			}, nil
		},
	}
	reg := norm.NewRegistry(eng)

	report, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, Registry: reg, Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres"},
	})
	if err != nil {
		t.Fatalf("Day1 Compile failed: %v", err)
	}
	if len(gotCaps) != 1 || !gotCaps[0] {
		t.Fatalf("LowerRequest.Capabilities.SupportsStoredFunctions = %v, want [true]", gotCaps)
	}
	initBytes, err := os.ReadFile(filepath.Join(dir, "migrations", "0001_init.sql"))
	if err != nil {
		t.Fatalf("read 0001_init.sql: %v", err)
	}
	procBytes, err := os.ReadFile(filepath.Join(dir, "migrations", "0002_procs.sql"))
	if err != nil {
		t.Fatalf("read 0002_procs.sql: %v", err)
	}
	wantProc := strings.TrimRight(procSQLV1, " \t\r\n") + "\n"
	if string(procBytes) != wantProc {
		t.Fatalf("0002_procs.sql content mismatch:\n got: %q\nwant: %q", string(procBytes), wantProc)
	}
	// Verify saw paired migrations; Existing stayed empty on Day1.
	if len(verifyMigs) != 1 || strings.Join(verifyMigs[0], ",") != "0001_init.sql,0002_procs.sql" {
		t.Fatalf("VerifyRequest Migrations = %v, want [0001_init.sql 0002_procs.sql]", verifyMigs)
	}
	if len(verifyExisting) != 1 || len(verifyExisting[0]) != 0 {
		t.Fatalf("VerifyRequest ExistingMigrations = %v, want empty on Day1", verifyExisting)
	}
	// Manifest hashes include both.
	manifest, err := norm.ReadManifest(filepath.Join(dir, "gen", "manifest.json"))
	if err != nil || manifest == nil {
		t.Fatalf("read manifest: %v %v", manifest, err)
	}
	if got := manifest.MigrationHashes["0002_procs.sql"]; got != norm.HashBytes(procBytes) {
		t.Fatalf("manifest hash for 0002_procs.sql = %q, want %q", got, norm.HashBytes(procBytes))
	}
	if got := manifest.MigrationHashes["0001_init.sql"]; got != norm.HashBytes(initBytes) {
		t.Fatalf("manifest hash for 0001_init.sql = %q, want %q", got, norm.HashBytes(initBytes))
	}
	foundInit, foundProc := false, false
	for _, wf := range report.WrittenFiles {
		if wf == "migrations/0001_init.sql" {
			foundInit = true
		}
		if wf == "migrations/0002_procs.sql" {
			foundProc = true
		}
	}
	if !foundInit || !foundProc {
		t.Fatalf("WrittenFiles = %v, want both migrations", report.WrittenFiles)
	}

	// Cache: unchanged recompile is zero-call.
	callsBefore := low.calls
	cached, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, Registry: reg, Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres"},
	})
	if err != nil {
		t.Fatalf("cached recompile failed: %v", err)
	}
	if !cached.Cached || cached.Attempts != 0 {
		t.Fatalf("unchanged recompile = cached=%v attempts=%d, want true/0", cached.Cached, cached.Attempts)
	}
	if low.calls != callsBefore {
		t.Fatalf("lowerer called on cached recompile: calls %d -> %d", callsBefore, low.calls)
	}

	// VerifyCommitted passes clean, then catches manual edit to 0002_procs.sql.
	if err := norm.VerifyCommitted(context.Background(), norm.VerifyInput{Dir: dir, Registry: reg}); err != nil {
		t.Fatalf("VerifyCommitted clean failed: %v", err)
	}
	writeFile(t, filepath.Join(dir, "migrations", "0002_procs.sql"), append(procBytes, []byte("-- tampered\n")...))
	if err := norm.VerifyCommitted(context.Background(), norm.VerifyInput{Dir: dir, Registry: reg}); err == nil {
		t.Fatal("expected VerifyCommitted to catch manual edit to 0002_procs.sql")
	}
	writeFile(t, filepath.Join(dir, "migrations", "0002_procs.sql"), procBytes)

	// Day2: description/errors changed (SpecHash changes) but schema diff empty.
	stage = 2
	writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleProcSpecV2))
	report2, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, Registry: reg, Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres"},
	})
	if err != nil {
		t.Fatalf("Day2 Compile failed: %v", err)
	}
	if !report2.Diff.Empty() {
		t.Fatalf("Day2 diff should be Empty, got %v", report2.Diff)
	}
	initAfter, _ := os.ReadFile(filepath.Join(dir, "migrations", "0001_init.sql"))
	procAfter, _ := os.ReadFile(filepath.Join(dir, "migrations", "0002_procs.sql"))
	if string(initAfter) != string(initBytes) {
		t.Fatalf("0001_init.sql changed on Day2:\n got %q\nwant %q", string(initAfter), string(initBytes))
	}
	if string(procAfter) != string(procBytes) {
		t.Fatalf("0002_procs.sql changed on Day2:\n got %q\nwant %q", string(procAfter), string(procBytes))
	}
	updateBytes, err := os.ReadFile(filepath.Join(dir, "migrations", "0003_update_procs.sql"))
	if err != nil {
		t.Fatalf("read 0003_update_procs.sql: %v", err)
	}
	wantUpdate := strings.TrimRight(procSQLV2, " \t\r\n") + "\n"
	if string(updateBytes) != wantUpdate {
		t.Fatalf("0003_update_procs.sql mismatch:\n got: %q\nwant: %q", string(updateBytes), wantUpdate)
	}
	// Day2 verify saw all three, Existing = first two.
	lastMigs := verifyMigs[len(verifyMigs)-1]
	if strings.Join(lastMigs, ",") != "0001_init.sql,0002_procs.sql,0003_update_procs.sql" {
		t.Fatalf("Day2 Verify Migrations = %v", lastMigs)
	}
	lastExisting := verifyExisting[len(verifyExisting)-1]
	if strings.Join(lastExisting, ",") != "0001_init.sql,0002_procs.sql" {
		t.Fatalf("Day2 Verify ExistingMigrations = %v", lastExisting)
	}
	manifest2, _ := norm.ReadManifest(filepath.Join(dir, "gen", "manifest.json"))
	if manifest2 == nil || manifest2.MigrationHashes["0003_update_procs.sql"] != norm.HashBytes(updateBytes) {
		t.Fatalf("Day2 manifest missing/incorrect 0003 hash: %+v", manifest2)
	}
	if manifest2.MigrationHashes["0002_procs.sql"] != norm.HashBytes(procBytes) {
		t.Fatalf("Day2 manifest 0002 hash changed")
	}
	// And recompile now caches, VerifyCommitted passes.
	cached2, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, Registry: reg, Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres"},
	})
	if err != nil || !cached2.Cached || cached2.Attempts != 0 {
		t.Fatalf("Day2 cached recompile = %+v err=%v", cached2, err)
	}
	if err := norm.VerifyCommitted(context.Background(), norm.VerifyInput{Dir: dir, Registry: reg}); err != nil {
		t.Fatalf("Day2 VerifyCommitted failed: %v", err)
	}
}

func TestCompileProcSQLRetryDoesNotLeak(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleProcSpecV1))

	var verifyContents [][]string
	eng := &fakeEngine{
		name: "postgres",
		caps: norm.Capabilities{SupportsStoredFunctions: true},
		verifyFn: func(_ context.Context, req norm.VerifyRequest) (norm.VerifyResult, error) {
			var contents []string
			for _, m := range req.Artifacts.Migrations {
				contents = append(contents, m.Name+"="+string(m.Content))
			}
			verifyContents = append(verifyContents, contents)
			for _, c := range contents {
				if strings.Contains(c, "BAD_PROC") {
					return norm.VerifyResult{Passed: false, Stderr: "FAIL: bad proc"}, nil
				}
			}
			return norm.VerifyResult{Passed: true, Summary: "ok"}, nil
		},
	}
	low := &fakeLowerer{
		fn: func(_ context.Context, req norm.LowerRequest) (norm.LowerResult, error) {
			// LowerRequest migrations must never contain a proc leak from prior attempt.
			for _, m := range req.Migrations {
				if strings.Contains(string(m.Content), "BAD_PROC") {
					t.Errorf("attempt %d LowerRequest leaked BAD_PROC in %s", req.Attempt, m.Name)
				}
			}
			if req.Attempt == 1 {
				return norm.LowerResult{
					StoreGo: []byte("package store\n\nfunc V1() {}\n"),
					ProcSQL: []byte("BAD_PROC v1\n"),
				}, nil
			}
			return norm.LowerResult{
				StoreGo: []byte("package store\n\nimport \"context\"\n\nfunc V2(_ context.Context) error { return nil }\n"),
				ProcSQL: []byte("GOOD_PROC v2\n"),
			}, nil
		},
	}
	report, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, Registry: norm.NewRegistry(eng), Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres", MaxAttempts: 3},
	})
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}
	if report.Attempts != 2 {
		t.Fatalf("Attempts = %d, want 2", report.Attempts)
	}
	if len(verifyContents) != 2 {
		t.Fatalf("verify calls captured = %d, want 2", len(verifyContents))
	}
	for _, c := range verifyContents[1] {
		if strings.Contains(c, "BAD_PROC") {
			t.Fatalf("attempt 2 verify leaked BAD_PROC: %v", verifyContents[1])
		}
	}
	procBytes, err := os.ReadFile(filepath.Join(dir, "migrations", "0002_procs.sql"))
	if err != nil {
		t.Fatalf("read 0002_procs.sql: %v", err)
	}
	if !strings.Contains(string(procBytes), "GOOD_PROC") || strings.Contains(string(procBytes), "BAD_PROC") {
		t.Fatalf("written proc leaked: %q", string(procBytes))
	}
	// No duplicate proc files from retry.
	entries, _ := os.ReadDir(filepath.Join(dir, "migrations"))
	if len(entries) != 2 {
		t.Fatalf("migrations entries = %v, want 2 files", entries)
	}
}

func TestCompileProcSQLFinalFailureWritesNoFiles(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleProcSpecV1))
	eng := &fakeEngine{
		name: "postgres",
		caps: norm.Capabilities{SupportsStoredFunctions: true},
		verifyFn: func(_ context.Context, _ norm.VerifyRequest) (norm.VerifyResult, error) {
			return norm.VerifyResult{Passed: false, Stderr: "FAIL: always"}, nil
		},
	}
	low := &fakeLowerer{
		fn: func(_ context.Context, _ norm.LowerRequest) (norm.LowerResult, error) {
			return norm.LowerResult{
				StoreGo: []byte("package store\n\nfunc V() {}\n"),
				ProcSQL: []byte("SOME_PROC\n"),
			}, nil
		},
	}
	_, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, Registry: norm.NewRegistry(eng), Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres", MaxAttempts: 2},
	})
	if err == nil {
		t.Fatal("expected verification failure")
	}
	assertNoGeneratedFiles(t, dir)
	assertNoProcFiles(t, dir)
}

func TestCompileProcSQLRejectedWhenUnsupported(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleProcSpecV1))
	eng := &fakeEngine{
		name: "postgres",
		caps: norm.Capabilities{SupportsStoredFunctions: false},
	}
	low := &fakeLowerer{
		fn: func(_ context.Context, req norm.LowerRequest) (norm.LowerResult, error) {
			if req.Capabilities.SupportsStoredFunctions {
				t.Error("Capabilities.SupportsStoredFunctions should be false")
			}
			return norm.LowerResult{
				StoreGo: []byte("package store\n\nfunc V() {}\n"),
				ProcSQL: []byte("CREATE OR REPLACE FUNCTION f() RETURNS void AS $$ BEGIN END; $$ LANGUAGE plpgsql;\n"),
			}, nil
		},
	}
	_, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, Registry: norm.NewRegistry(eng), Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres"},
	})
	if err == nil {
		t.Fatal("expected error for ProcSQL when SupportsStoredFunctions is false")
	}
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "stored") && !strings.Contains(msg, "procsql") {
		t.Fatalf("error should be actionable about stored functions, got: %v", err)
	}
	if eng.verifyCalls != 0 {
		t.Fatalf("Verify must not run, ran %d times", eng.verifyCalls)
	}
	assertNoGeneratedFiles(t, dir)
	assertNoProcFiles(t, dir)
}

const sampleProcSpecV1PlusColumn = `{
	"module": "ledger",
	"targets": ["postgres"],
	"tables": {
		"accounts": {
			"columns": {
				"id": { "type": "text", "primary_key": true, "not_null": true },
				"balance_cents": { "type": "int", "not_null": true },
				"nickname": { "type": "text", "not_null": true }
			}
		}
	},
	"operations": {
		"transfer": {
			"kind": "write",
			"custom": true,
			"targets": ["postgres"],
			"description": "transfer v3 schema",
			"errors": ["InsufficientFunds"]
		}
	}
}`

func TestCompilePairedProcsDay2SchemaAndProc(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleProcSpecV1))

	var verifyMigs [][]string
	eng := &fakeEngine{
		name: "postgres",
		caps: norm.Capabilities{SupportsStoredFunctions: true},
		emitMigration: func(_ norm.Spec, _ norm.SchemaDiff, existingCount int) (norm.MigrationFile, error) {
			if existingCount == 0 {
				return norm.MigrationFile{Name: "0001_init.sql", Content: []byte("CREATE TABLE IF NOT EXISTS accounts (id TEXT PRIMARY KEY);\n")}, nil
			}
			return norm.MigrationFile{Name: fmt.Sprintf("%04d_update.sql", existingCount+1), Content: []byte("ALTER TABLE accounts ADD COLUMN nickname TEXT NOT NULL;\n")}, nil
		},
		verifyFn: func(_ context.Context, req norm.VerifyRequest) (norm.VerifyResult, error) {
			verifyMigs = append(verifyMigs, migrationNames(req.Artifacts.Migrations))
			return norm.VerifyResult{Passed: true, Summary: "ok"}, nil
		},
	}
	stage := 1
	low := &fakeLowerer{
		fn: func(_ context.Context, _ norm.LowerRequest) (norm.LowerResult, error) {
			proc := procSQLV1
			if stage == 2 {
				proc = procSQLV2
			}
			return norm.LowerResult{
				StoreGo: []byte("package store\n\nimport \"context\"\n\ntype Store struct{}\n\nfunc (s *Store) Ping(_ context.Context) error { return nil }\n"),
				ProcSQL: []byte(proc),
			}, nil
		},
	}
	reg := norm.NewRegistry(eng)
	if _, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, Registry: reg, Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres"},
	}); err != nil {
		t.Fatalf("Day1 Compile failed: %v", err)
	}
	initBytes, _ := os.ReadFile(filepath.Join(dir, "migrations", "0001_init.sql"))
	procBytes, _ := os.ReadFile(filepath.Join(dir, "migrations", "0002_procs.sql"))

	stage = 2
	writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleProcSpecV1PlusColumn))
	report2, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, Registry: reg, Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres"},
	})
	if err != nil {
		t.Fatalf("Day2 schema+proc Compile failed: %v", err)
	}
	if report2.Diff.Empty() {
		t.Fatalf("Day2 schema+proc diff should be non-empty, got empty: %v", report2.Diff)
	}
	initAfter, _ := os.ReadFile(filepath.Join(dir, "migrations", "0001_init.sql"))
	procAfter, _ := os.ReadFile(filepath.Join(dir, "migrations", "0002_procs.sql"))
	if string(initAfter) != string(initBytes) || string(procAfter) != string(procBytes) {
		t.Fatal("Day2 schema+proc changed prior migrations byte content")
	}
	updateBytes, err := os.ReadFile(filepath.Join(dir, "migrations", "0003_update.sql"))
	if err != nil {
		t.Fatalf("read 0003_update.sql: %v", err)
	}
	if string(updateBytes) != "ALTER TABLE accounts ADD COLUMN nickname TEXT NOT NULL;\n" {
		t.Fatalf("0003_update.sql mismatch: %q", string(updateBytes))
	}
	updateProcBytes, err := os.ReadFile(filepath.Join(dir, "migrations", "0004_update_procs.sql"))
	if err != nil {
		t.Fatalf("read 0004_update_procs.sql: %v", err)
	}
	wantUpdateProc := strings.TrimSpace(procSQLV2) + "\n"
	if string(updateProcBytes) != wantUpdateProc {
		t.Fatalf("0004_update_procs.sql mismatch:\n got: %q\nwant: %q", string(updateProcBytes), wantUpdateProc)
	}
	lastMigs := verifyMigs[len(verifyMigs)-1]
	if strings.Join(lastMigs, ",") != "0001_init.sql,0002_procs.sql,0003_update.sql,0004_update_procs.sql" {
		t.Fatalf("Day2 Verify Migrations = %v", lastMigs)
	}
	manifest2, err := norm.ReadManifest(filepath.Join(dir, "gen", "manifest.json"))
	if err != nil || manifest2 == nil {
		t.Fatalf("read manifest2: %v %v", manifest2, err)
	}
	if got := manifest2.MigrationHashes["0001_init.sql"]; got != norm.HashBytes(initBytes) {
		t.Fatalf("manifest2 0001_init.sql hash = %q, want %q", got, norm.HashBytes(initBytes))
	}
	if got := manifest2.MigrationHashes["0002_procs.sql"]; got != norm.HashBytes(procBytes) {
		t.Fatalf("manifest2 0002_procs.sql hash = %q, want %q", got, norm.HashBytes(procBytes))
	}
	if got := manifest2.MigrationHashes["0003_update.sql"]; got != norm.HashBytes(updateBytes) {
		t.Fatalf("manifest2 0003_update.sql hash = %q, want %q", got, norm.HashBytes(updateBytes))
	}
	if got := manifest2.MigrationHashes["0004_update_procs.sql"]; got != norm.HashBytes(updateProcBytes) {
		t.Fatalf("manifest2 0004_update_procs.sql hash = %q, want %q", got, norm.HashBytes(updateProcBytes))
	}
	if err := norm.VerifyCommitted(context.Background(), norm.VerifyInput{Dir: dir, Registry: reg}); err != nil {
		t.Fatalf("Day2 schema+proc VerifyCommitted failed: %v", err)
	}
}

func TestCompileProcSQLRetryAttempt2OmitsProcSQL(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleProcSpecV1))

	var verifyMigs [][]string
	eng := &fakeEngine{
		name: "postgres",
		caps: norm.Capabilities{SupportsStoredFunctions: true},
		verifyFn: func(_ context.Context, req norm.VerifyRequest) (norm.VerifyResult, error) {
			verifyMigs = append(verifyMigs, migrationNames(req.Artifacts.Migrations))
			if strings.Contains(string(req.Artifacts.StoreGo), "v1Bug") {
				return norm.VerifyResult{Passed: false, Stderr: "FAIL: v1 bug"}, nil
			}
			return norm.VerifyResult{Passed: true, Summary: "ok"}, nil
		},
	}
	low := &fakeLowerer{
		fn: func(_ context.Context, req norm.LowerRequest) (norm.LowerResult, error) {
			if req.Attempt == 1 {
				return norm.LowerResult{
					StoreGo: []byte("package store\n\nfunc v1Bug() {}\n"),
					ProcSQL: []byte("CREATE OR REPLACE FUNCTION f() RETURNS void AS $$ BEGIN END; $$ LANGUAGE plpgsql;\n"),
				}, nil
			}
			return norm.LowerResult{
				StoreGo: []byte("package store\n\nimport \"context\"\n\nfunc V2(_ context.Context) error { return nil }\n"),
			}, nil
		},
	}
	report, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, Registry: norm.NewRegistry(eng), Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres", MaxAttempts: 3},
	})
	if err != nil {
		t.Fatalf("Compile failed: %v", err)
	}
	if report.Attempts != 2 {
		t.Fatalf("Attempts = %d, want 2", report.Attempts)
	}
	if len(verifyMigs) != 2 {
		t.Fatalf("verify calls = %d, want 2 (%v)", len(verifyMigs), verifyMigs)
	}
	if strings.Join(verifyMigs[0], ",") != "0001_init.sql,0002_procs.sql" {
		t.Fatalf("attempt1 Verify Migrations = %v", verifyMigs[0])
	}
	if strings.Join(verifyMigs[1], ",") != "0001_init.sql" {
		t.Fatalf("attempt2 Verify Migrations must omit leaked proc, got %v", verifyMigs[1])
	}
	assertNoProcFiles(t, dir)
	manifest, err := norm.ReadManifest(filepath.Join(dir, "gen", "manifest.json"))
	if err != nil || manifest == nil {
		t.Fatalf("read manifest: %v %v", manifest, err)
	}
	if len(manifest.MigrationHashes) != 1 {
		t.Fatalf("manifest hashes = %v, want only 0001_init.sql", manifest.MigrationHashes)
	}
	if _, ok := manifest.MigrationHashes["0002_procs.sql"]; ok {
		t.Fatalf("manifest must not contain leaked 0002_procs.sql: %v", manifest.MigrationHashes)
	}
}

func TestCompileProcNextNumNonContiguousAndTrim(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleProcSpecV1))
	eng := &fakeEngine{
		name: "postgres",
		caps: norm.Capabilities{SupportsStoredFunctions: true},
	}
	stage := 1
	low := &fakeLowerer{
		fn: func(_ context.Context, _ norm.LowerRequest) (norm.LowerResult, error) {
			if stage == 1 {
				return norm.LowerResult{
					StoreGo: []byte("package store\n\nimport \"context\"\n\ntype Store struct{}\n\nfunc (s *Store) Ping(_ context.Context) error { return nil }\n"),
					ProcSQL: []byte(procSQLV1),
				}, nil
			}
			return norm.LowerResult{
				StoreGo: []byte("package store\n\nimport \"context\"\n\ntype Store struct{}\n\nfunc (s *Store) Ping(_ context.Context) error { return nil }\n"),
				ProcSQL: []byte("\n\n  " + procSQLV2 + "  \n\n"),
			}, nil
		},
	}
	reg := norm.NewRegistry(eng)
	if _, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, Registry: reg, Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres"},
	}); err != nil {
		t.Fatalf("Day1 Compile failed: %v", err)
	}
	if err := os.Rename(filepath.Join(dir, "migrations", "0001_init.sql"), filepath.Join(dir, "migrations", "0005_init.sql")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "migrations", "0002_procs.sql"), filepath.Join(dir, "migrations", "0007_procs.sql")); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(dir, "gen", "manifest.json")
	m0, err := norm.ReadManifest(manifestPath)
	if err != nil || m0 == nil {
		t.Fatalf("read manifest: %v %v", m0, err)
	}
	m0.MigrationHashes["0005_init.sql"] = m0.MigrationHashes["0001_init.sql"]
	m0.MigrationHashes["0007_procs.sql"] = m0.MigrationHashes["0002_procs.sql"]
	delete(m0.MigrationHashes, "0001_init.sql")
	delete(m0.MigrationHashes, "0002_procs.sql")
	mBytes, err := norm.MarshalJSONDeterministic(*m0)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, manifestPath, mBytes)

	stage = 2
	writeFile(t, filepath.Join(dir, "norm.jsonc"), []byte(sampleProcSpecV2))
	if _, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, Registry: reg, Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres"},
	}); err != nil {
		t.Fatalf("non-contiguous Compile failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "migrations", "0008_update_procs.sql"))
	if err != nil {
		t.Fatalf("expected 0008_update_procs.sql (max prefix 7 + 1): %v", err)
	}
	want := strings.TrimSpace(procSQLV2) + "\n"
	if string(got) != want {
		t.Fatalf("0008_update_procs.sql content (leading/trailing trim + single newline) mismatch:\n got: %q\nwant: %q", string(got), want)
	}
	if _, err := os.Stat(filepath.Join(dir, "migrations", "0003_update_procs.sql")); err == nil {
		t.Fatal("colliding 0003_update_procs.sql must not be written for non-contiguous prefixes")
	}
}
