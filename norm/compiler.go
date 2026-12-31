package norm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	defaultTarget       = "sqlite"
	defaultStorePackage = "internal/store"
	defaultMaxAttempts  = 3
)

// CompileOptions configures a single Compile invocation.
type CompileOptions struct {
	Target           string
	AllowDestructive bool
	MaxAttempts      int
	StorePackage     string
}

func (o CompileOptions) normalized() CompileOptions {
	if o.Target == "" {
		o.Target = defaultTarget
	}
	if o.StorePackage == "" {
		o.StorePackage = defaultStorePackage
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = defaultMaxAttempts
	}
	return o
}

// CompileInput supplies the module directory, engine registry, optional lowerer,
// and compilation options to Compile.
type CompileInput struct {
	Dir       string
	SpecBytes []byte
	Registry  *Registry
	Lowerer   Lowerer
	Options   CompileOptions
}

// CompileReport summarizes what Compile produced or reused.
type CompileReport struct {
	Module       string
	Target       string
	SpecHash     string
	Diff         SchemaDiff
	Cached       bool
	Attempts     int
	UsedLowerer  bool
	WrittenFiles []string
	VerifyResult VerifyResult
}

// VerifyInput configures offline verification of committed module artifacts.
type VerifyInput struct {
	Dir       string
	SpecBytes []byte
	Registry  *Registry
	Target    string
}

// NeedsLowerer reports whether any operation applying to target requires build-time lowering.
func NeedsLowerer(spec Spec, target string) bool {
	for _, op := range spec.Operations {
		if op.Custom && op.AppliesToTarget(target) {
			return true
		}
	}
	return false
}

// ValidateGeneratedGo parses src and rejects any non-stdlib import (any path
// containing a dot or "C"), any bare/parenthesized panic(...) call, and any
// log.Panic/log.Panicf/log.Panicln call.
func ValidateGeneratedGo(src []byte) error {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "store.go", src, 0)
	if err != nil {
		return fmt.Errorf("parse generated Go: %w", err)
	}

	logAliases := make(map[string]struct{})
	for _, imp := range file.Imports {
		importPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return fmt.Errorf("invalid import literal %s: %w", imp.Path.Value, err)
		}
		if importPath == "C" {
			return fmt.Errorf("generated store.go imports forbidden cgo package %q", importPath)
		}
		if strings.Contains(importPath, ".") {
			return fmt.Errorf("generated store.go imports forbidden non-stdlib package %q", importPath)
		}
		if importPath == "log" {
			alias := "log"
			if imp.Name != nil {
				alias = imp.Name.Name
			}
			if alias != "_" && alias != "." {
				logAliases[alias] = struct{}{}
			}
		}
	}

	var violation string
	ast.Inspect(file, func(n ast.Node) bool {
		if violation != "" {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		fun := call.Fun
		for {
			paren, ok := fun.(*ast.ParenExpr)
			if !ok {
				break
			}
			fun = paren.X
		}
		switch fn := fun.(type) {
		case *ast.Ident:
			if fn.Name == "panic" {
				pos := fset.Position(fn.Pos())
				violation = fmt.Sprintf("generated store.go contains forbidden panic() call at line %d:%d", pos.Line, pos.Column)
				return false
			}
		case *ast.SelectorExpr:
			if pkgIdent, ok := fn.X.(*ast.Ident); ok {
				if _, isLog := logAliases[pkgIdent.Name]; isLog {
					switch fn.Sel.Name {
					case "Panic", "Panicf", "Panicln":
						pos := fset.Position(fn.Pos())
						violation = fmt.Sprintf("generated store.go contains forbidden log.%s() call at line %d:%d", fn.Sel.Name, pos.Line, pos.Column)
						return false
					}
				}
			}
		}
		return true
	})

	if violation != "" {
		return errors.New(violation)
	}

	return nil
}

// Compile runs the full build-time pipeline:
// parse -> validate -> capability check -> hash cache check -> diff ->
// migration emit -> store emit (deterministic or lowered) -> go/format ->
// AST import/panic guard -> mandatory Engine.Verify (with bounded repair) ->
// atomic write of artifacts only after verification passes.
func Compile(ctx context.Context, in CompileInput) (CompileReport, error) {
	specBytes, err := loadSpecBytes(in.Dir, in.SpecBytes)
	if err != nil {
		return CompileReport{}, err
	}
	spec, err := ParseSpec(specBytes)
	if err != nil {
		return CompileReport{}, err
	}

	target, err := resolveTarget(in.Options.Target, spec.Targets)
	if err != nil {
		return CompileReport{}, err
	}
	opts := in.Options
	opts.Target = target
	opts = opts.normalized()

	engine, ok := in.Registry.Get(opts.Target)
	if !ok {
		return CompileReport{}, fmt.Errorf("target engine %q is not registered", opts.Target)
	}

	if err := CheckCapabilities(spec, opts.Target, engine.Capabilities()); err != nil {
		return CompileReport{}, err
	}

	specHash, err := CanonicalSpecHash(spec)
	if err != nil {
		return CompileReport{}, err
	}

	lockPath := filepath.Join(in.Dir, "schema.lock.json")
	manifestPath := filepath.Join(in.Dir, "gen", "manifest.json")
	storeRel := filepath.Join(opts.StorePackage, "store.go")
	storePath := filepath.Join(in.Dir, storeRel)
	migrationsDir := filepath.Join(in.Dir, "migrations")

	prevLock, err := ReadSchemaLock(lockPath)
	if err != nil {
		return CompileReport{}, err
	}
	prevManifest, err := ReadManifest(manifestPath)
	if err != nil {
		return CompileReport{}, err
	}

	// Zero-call hash cache check: skip compilation and verification if unchanged
	// and all committed artifacts still match recorded hashes.
	if isCacheValid(prevLock, prevManifest, spec, specHash, opts.Target, opts.StorePackage, storePath, migrationsDir) {
		return CompileReport{
			Module:   spec.Module,
			Target:   opts.Target,
			SpecHash: specHash,
			Cached:   true,
			Attempts: 0,
		}, nil
	}

	diff, err := DiffSchema(prevLock, spec)
	if err != nil {
		return CompileReport{}, err
	}
	if err := CheckDestructive(diff, opts.AllowDestructive); err != nil {
		return CompileReport{}, err
	}

	existingMigrations, err := readMigrationsDir(migrationsDir)
	if err != nil {
		return CompileReport{}, err
	}
	if prevLock != nil && len(existingMigrations) == 0 {
		return CompileReport{}, fmt.Errorf("schema.lock.json exists in %s but migrations/ contains no .sql files", in.Dir)
	}
	if prevManifest != nil {
		if err := checkManifestMigrationsPresent(prevManifest, existingMigrations); err != nil {
			return CompileReport{}, err
		}
	}

	var newMigration *MigrationFile
	if !diff.Empty() || len(existingMigrations) == 0 {
		mig, err := engine.EmitMigration(spec, diff, len(existingMigrations))
		if err != nil {
			return CompileReport{}, fmt.Errorf("emit migration: %w", err)
		}
		if mig.Name != "" {
			newMigration = &mig
		}
	}

	// baseMigrations is the clean starting point for every attempt:
	// existing migrations plus the optional schema migration. A failed
	// attempt's paired ProcSQL must never leak into this slice.
	baseMigrations := make([]MigrationFile, 0, len(existingMigrations)+1)
	baseMigrations = append(baseMigrations, existingMigrations...)
	if newMigration != nil {
		baseMigrations = append(baseMigrations, *newMigration)
	}
	allMigrations := baseMigrations

	useLowerer := NeedsLowerer(spec, opts.Target)
	if useLowerer && in.Lowerer == nil {
		return CompileReport{}, fmt.Errorf("spec %q has custom operations requiring a Lowerer", spec.Module)
	}

	maxAttempts := 1
	if useLowerer {
		maxAttempts = opts.MaxAttempts
	}

	var (
		formattedStore []byte
		verifyRes      VerifyResult
		attempts       int
		feedback       string
		procMigration  *MigrationFile
	)

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		attempts = attempt
		// Fresh per-attempt state so a failed attempt's ProcSQL never leaks.
		procMigration = nil
		attemptMigrations := make([]MigrationFile, 0, len(baseMigrations)+1)
		attemptMigrations = append(attemptMigrations, baseMigrations...)
		allMigrations = attemptMigrations

		var rawStore []byte
		if useLowerer {
			attemptCtx := ctx
			if feedback != "" {
				attemptCtx = WithFeedback(ctx, feedback)
			}
			lowRes, err := in.Lowerer.Lower(attemptCtx, LowerRequest{
				Module:       spec.Module,
				Target:       opts.Target,
				Spec:         spec,
				Diff:         diff,
				Migrations:   baseMigrations,
				StorePackage: opts.StorePackage,
				DialectRules: engine.DialectRules(spec),
				Attempt:      attempt,
				Capabilities: engine.Capabilities(),
			})
			if err != nil {
				return CompileReport{}, fmt.Errorf("lowerer attempt %d failed: %w", attempt, err)
			}
			rawStore = lowRes.StoreGo
			if len(bytes.TrimSpace(lowRes.ProcSQL)) > 0 {
				if !engine.Capabilities().SupportsStoredFunctions {
					return CompileReport{}, fmt.Errorf("lowerer returned ProcSQL (stored function SQL) on attempt %d, but target engine %q does not support stored functions (SupportsStoredFunctions is false); remove the paired sql block or choose a stored-functions engine", attempt, opts.Target)
				}
				nextNum := max(maxNumericPrefix(baseMigrations), len(baseMigrations)) + 1
				hasPriorProc := false
				for _, m := range existingMigrations {
					if strings.HasSuffix(m.Name, "_procs.sql") || strings.HasSuffix(m.Name, "_update_procs.sql") {
						hasPriorProc = true
						break
					}
				}
				procName := fmt.Sprintf("%04d_procs.sql", nextNum)
				if hasPriorProc {
					procName = fmt.Sprintf("%04d_update_procs.sql", nextNum)
				}
				trimmed := bytes.TrimSpace(lowRes.ProcSQL)
				procBytes := make([]byte, len(trimmed)+1)
				copy(procBytes, trimmed)
				procBytes[len(trimmed)] = '\n'
				pm := MigrationFile{Name: procName, Content: procBytes}
				procMigration = &pm
				attemptMigrations = append(attemptMigrations, pm)
				allMigrations = attemptMigrations
			}
		} else {
			rawStore, err = engine.EmitDeterministicStore(spec, opts.StorePackage)
			if err != nil {
				return CompileReport{}, fmt.Errorf("emit deterministic store: %w", err)
			}
		}

		formatted, err := format.Source(rawStore)
		if err != nil {
			if useLowerer && attempt < maxAttempts {
				feedback = fmt.Sprintf("go/format.Source failed: %v", err)
				continue
			}
			return CompileReport{}, fmt.Errorf("format generated store.go: %w", err)
		}

		// Security/isolation gate: reject forbidden imports or panic() immediately with 0 files written.
		if err := ValidateGeneratedGo(formatted); err != nil {
			return CompileReport{}, err
		}

		verifyRes, err = engine.Verify(ctx, VerifyRequest{
			Module:   spec.Module,
			Target:   opts.Target,
			Spec:     spec,
			PrevLock: prevLock,
			Diff:     diff,
			Artifacts: ArtifactSet{
				StoreGo:            formatted,
				Migrations:         attemptMigrations,
				ExistingMigrations: existingMigrations,
			},
			Dir:          in.Dir,
			StorePackage: opts.StorePackage,
		})
		if err != nil {
			return CompileReport{}, fmt.Errorf("verify attempt %d error: %w", attempt, err)
		}

		if verifyRes.Passed {
			formattedStore = formatted
			break
		}

		feedback = formatVerifyFeedback(verifyRes)
		if !useLowerer || attempt == maxAttempts {
			return CompileReport{}, fmt.Errorf("verification failed after %d attempt(s): %s", attempts, feedback)
		}
	}

	// Write artifacts atomically ONLY after verification passes.
	var written []string
	if newMigration != nil {
		migPath := filepath.Join(migrationsDir, newMigration.Name)
		if err := writeFileAtomic(migPath, newMigration.Content); err != nil {
			return CompileReport{}, err
		}
		written = append(written, filepath.Join("migrations", newMigration.Name))
	}
	if procMigration != nil {
		migPath := filepath.Join(migrationsDir, procMigration.Name)
		if err := writeFileAtomic(migPath, procMigration.Content); err != nil {
			return CompileReport{}, err
		}
		written = append(written, filepath.Join("migrations", procMigration.Name))
	}

	if err := writeFileAtomic(storePath, formattedStore); err != nil {
		return CompileReport{}, err
	}
	written = append(written, storeRel)

	lock := BuildSchemaLock(spec, specHash)
	lockBytes, err := MarshalJSONDeterministic(lock)
	if err != nil {
		return CompileReport{}, err
	}
	if err := writeFileAtomic(lockPath, lockBytes); err != nil {
		return CompileReport{}, err
	}
	written = append(written, "schema.lock.json")

	manifest := BuildManifest(spec, opts.Target, specHash, opts.StorePackage, formattedStore, allMigrations)
	manifestBytes, err := MarshalJSONDeterministic(manifest)
	if err != nil {
		return CompileReport{}, err
	}
	if err := writeFileAtomic(manifestPath, manifestBytes); err != nil {
		return CompileReport{}, err
	}
	written = append(written, filepath.Join("gen", "manifest.json"))

	return CompileReport{
		Module:       spec.Module,
		Target:       opts.Target,
		SpecHash:     specHash,
		Diff:         diff,
		Cached:       false,
		Attempts:     attempts,
		UsedLowerer:  useLowerer,
		WrittenFiles: written,
		VerifyResult: verifyRes,
	}, nil
}

// VerifyCommitted runs strictly offline verification against committed artifacts.
// It never invokes a lowerer or modifies files.
func VerifyCommitted(ctx context.Context, in VerifyInput) error {
	specBytes, err := loadSpecBytes(in.Dir, in.SpecBytes)
	if err != nil {
		return err
	}
	spec, err := ParseSpec(specBytes)
	if err != nil {
		return err
	}

	specHash, err := CanonicalSpecHash(spec)
	if err != nil {
		return err
	}

	manifest, err := ReadManifest(filepath.Join(in.Dir, "gen", "manifest.json"))
	if err != nil {
		return err
	}
	if manifest == nil {
		return fmt.Errorf("missing gen/manifest.json in %s", in.Dir)
	}

	lock, err := ReadSchemaLock(filepath.Join(in.Dir, "schema.lock.json"))
	if err != nil {
		return err
	}
	if lock == nil {
		return fmt.Errorf("missing schema.lock.json in %s", in.Dir)
	}

	if manifest.SpecHash != specHash {
		return fmt.Errorf("spec drift detected: manifest hash %s != norm.jsonc hash %s", manifest.SpecHash, specHash)
	}
	if lock.SpecHash != specHash {
		return fmt.Errorf("spec drift detected: schema.lock.json hash %s != norm.jsonc hash %s", lock.SpecHash, specHash)
	}
	if lock.Module != spec.Module {
		return fmt.Errorf("schema.lock.json module %q != norm.jsonc module %q", lock.Module, spec.Module)
	}
	if manifest.StorePackage == "" {
		return fmt.Errorf("gen/manifest.json has empty store_package")
	}

	diff, err := DiffSchema(lock, spec)
	if err != nil {
		return err
	}
	if !diff.Empty() {
		return fmt.Errorf("schema.lock.json does not match norm.jsonc:\n%s", diff.String())
	}

	target := in.Target
	if target == "" {
		target = manifest.Target
	}
	target, err = resolveTarget(target, spec.Targets)
	if err != nil {
		return err
	}

	engine, ok := in.Registry.Get(target)
	if !ok {
		return fmt.Errorf("target engine %q is not registered", target)
	}
	if err := CheckCapabilities(spec, target, engine.Capabilities()); err != nil {
		return err
	}

	storePkg := manifest.StorePackage
	storePath := filepath.Join(in.Dir, storePkg, "store.go")
	storeGo, err := os.ReadFile(storePath)
	if err != nil {
		return fmt.Errorf("read committed store.go: %w", err)
	}
	if got := HashBytes(storeGo); got != manifest.StoreHash {
		return fmt.Errorf("store.go hash mismatch: committed %s != manifest %s", got, manifest.StoreHash)
	}

	if err := ValidateGeneratedGo(storeGo); err != nil {
		return err
	}

	migrations, err := readMigrationsDir(filepath.Join(in.Dir, "migrations"))
	if err != nil {
		return err
	}
	if len(migrations) != len(manifest.MigrationHashes) {
		return fmt.Errorf("migration count mismatch: found %d, manifest expects %d",
			len(migrations), len(manifest.MigrationHashes))
	}
	for _, m := range migrations {
		wantHash, ok := manifest.MigrationHashes[m.Name]
		if !ok {
			return fmt.Errorf("unexpected migration file %q not recorded in manifest", m.Name)
		}
		if got := HashBytes(m.Content); got != wantHash {
			return fmt.Errorf("migration %q hash mismatch: committed %s != manifest %s",
				m.Name, got, wantHash)
		}
	}

	res, err := engine.Verify(ctx, VerifyRequest{
		Module:   spec.Module,
		Target:   target,
		Spec:     spec,
		PrevLock: lock,
		Diff:     diff,
		Artifacts: ArtifactSet{
			StoreGo:    storeGo,
			Migrations: migrations,
		},
		Dir:          in.Dir,
		StorePackage: storePkg,
	})
	if err != nil {
		return fmt.Errorf("offline verification error: %w", err)
	}
	if !res.Passed {
		return fmt.Errorf("offline verification failed: %s", formatVerifyFeedback(res))
	}
	return nil
}

func loadSpecBytes(dir string, provided []byte) ([]byte, error) {
	if len(provided) > 0 {
		return provided, nil
	}
	path := filepath.Join(dir, "norm.jsonc")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read spec %s: %w", path, err)
	}
	return data, nil
}

func resolveTarget(requested string, specTargets []string) (string, error) {
	if requested == "" {
		switch len(specTargets) {
		case 0:
			return defaultTarget, nil
		case 1:
			return specTargets[0], nil
		default:
			return "", fmt.Errorf("spec declares multiple targets %v; specify --target explicitly", specTargets)
		}
	}
	if len(specTargets) > 0 && !slices.Contains(specTargets, requested) {
		return "", fmt.Errorf("target %q is not declared in spec.targets %v", requested, specTargets)
	}
	return requested, nil
}

func checkManifestMigrationsPresent(manifest *Manifest, existing []MigrationFile) error {
	present := make(map[string]struct{}, len(existing))
	for _, m := range existing {
		present[m.Name] = struct{}{}
	}
	missing := make([]string, 0)
	for name := range manifest.MigrationHashes {
		if _, ok := present[name]; !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Errorf("migrations/ is missing file(s) recorded in gen/manifest.json: %s",
			strings.Join(missing, ", "))
	}
	return nil
}

func isCacheValid(lock *SchemaLock, manifest *Manifest, spec Spec, specHash, target, storePackage, storePath, migrationsDir string) bool {
	if lock == nil || manifest == nil {
		return false
	}
	if lock.SpecHash != specHash || manifest.SpecHash != specHash {
		return false
	}
	if lock.Module != spec.Module {
		return false
	}
	if manifest.Target != target || manifest.StorePackage != storePackage {
		return false
	}
	diff, err := DiffSchema(lock, spec)
	if err != nil || !diff.Empty() {
		return false
	}
	storeBytes, err := os.ReadFile(storePath)
	if err != nil || HashBytes(storeBytes) != manifest.StoreHash {
		return false
	}
	migrations, err := readMigrationsDir(migrationsDir)
	if err != nil || len(migrations) != len(manifest.MigrationHashes) {
		return false
	}
	for _, m := range migrations {
		want, ok := manifest.MigrationHashes[m.Name]
		if !ok || HashBytes(m.Content) != want {
			return false
		}
	}
	return true
}

// maxNumericPrefix returns the largest leading numeric prefix (digits
// before the first '_') among migration filenames, or 0 if none parse.
func maxNumericPrefix(migs []MigrationFile) int {
	max := 0
	for _, m := range migs {
		prefix, _, found := strings.Cut(m.Name, "_")
		if !found || prefix == "" {
			continue
		}
		n, err := strconv.Atoi(prefix)
		if err != nil {
			continue
		}
		if n > max {
			max = n
		}
	}
	return max
}

func readMigrationsDir(dir string) ([]MigrationFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read migrations dir %s: %w", dir, err)
	}

	var names []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		names = append(names, e.Name())
	}
	slices.Sort(names)

	files := make([]MigrationFile, 0, len(names))
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", name, err)
		}
		files = append(files, MigrationFile{Name: name, Content: data})
	}
	return files, nil
}

func formatVerifyFeedback(res VerifyResult) string {
	switch {
	case strings.TrimSpace(res.Stderr) != "":
		return strings.TrimSpace(res.Stderr)
	case strings.TrimSpace(res.Summary) != "":
		return strings.TrimSpace(res.Summary)
	case strings.TrimSpace(res.Stdout) != "":
		return strings.TrimSpace(res.Stdout)
	default:
		return "verification failed without diagnostic output"
	}
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create directory %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".norm-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", path, err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp file for %s: %w", path, err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("chmod temp file for %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp file for %s: %w", path, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename temp file to %s: %w", path, err)
	}
	return nil
}
