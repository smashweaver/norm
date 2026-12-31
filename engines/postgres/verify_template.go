package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"

	"github.com/smashweaver/norm/internal/sqlsplit"
	"github.com/smashweaver/norm/norm"
)

type verifyMeta struct {
	Module             string
	StorePackage       string
	PrimaryTable       string
	SecondaryTable     string
	Tables             []verifyTableMeta
	PrevTables         []verifyTableMeta
	HasExisting        bool
	ExistingCount      int
	Migrations         []verifyMigMeta
	ExistingMigrations []verifyMigMeta
	SeedStatements     []string
	CustomOps          []verifyOpMeta
}

type verifyMigMeta struct {
	Name       string
	Statements []string
}

type verifyTableMeta struct {
	Name       string
	StructName string
	PluralName string
	PKCol      string
	PKField    string
	PKType     string
	BalanceCol string
	Columns    []verifyColMeta
}

type verifyColMeta struct {
	Name       string
	Field      string
	Type       string
	PrimaryKey bool
	NotNull    bool
	Unique     bool
	RefTable   string
	RefCol     string
}

type verifyParamMeta struct {
	Name    string
	Type    string
	NotNull bool
}

type verifyOpMeta struct {
	Name   string
	Method string
	Kind   string
	Tables []string
	Params []verifyParamMeta
	Errors []string
}

func tableMetaFromTables(tables map[string]norm.Table, order []string) []verifyTableMeta {
	out := make([]verifyTableMeta, 0, len(order))
	for _, tName := range order {
		tbl := tables[tName]
		colNames := norm.SortedColumnNames(tbl)
		pkCol := findSinglePK(tbl, colNames)
		tm := verifyTableMeta{
			Name:       tName,
			StructName: singularize(toPascal(tName)),
			PluralName: toPascal(tName),
			PKCol:      pkCol,
		}
		if pkCol != "" {
			tm.PKField = toPascal(pkCol)
			tm.PKType = tbl.Columns[pkCol].Type
		}
		for _, cName := range colNames {
			c := tbl.Columns[cName]
			cm := verifyColMeta{
				Name:       cName,
				Field:      toPascal(cName),
				Type:       c.Type,
				PrimaryKey: c.PrimaryKey,
				NotNull:    c.NotNull,
				Unique:     c.Unique,
			}
			if c.References != nil {
				cm.RefTable = c.References.Table
				cm.RefCol = c.References.Column
			}
			tm.Columns = append(tm.Columns, cm)
			if tm.BalanceCol == "" && c.Type == norm.TypeInt && !c.PrimaryKey {
				tm.BalanceCol = cName
			}
		}
		out = append(out, tm)
	}
	return out
}

func splitMigrations(migs []norm.MigrationFile) ([]verifyMigMeta, error) {
	out := make([]verifyMigMeta, 0, len(migs))
	for _, m := range migs {
		stmts, err := sqlsplit.Split(string(m.Content))
		if err != nil {
			return nil, fmt.Errorf("split migration %s: %w", m.Name, err)
		}
		if stmts == nil {
			stmts = []string{}
		}
		out = append(out, verifyMigMeta{Name: m.Name, Statements: stmts})
	}
	return out, nil
}

func buildVerifyMeta(req norm.VerifyRequest, pkgName string) (verifyMeta, error) {
	order, err := norm.TopoSort(req.Spec.Tables)
	if err != nil {
		order = norm.SortedTableNames(req.Spec)
	}
	tables := tableMetaFromTables(req.Spec.Tables, order)

	primary, secondary := "", ""
	if len(order) > 0 {
		primary = order[0]
	}
	if len(order) > 1 {
		secondary = order[1]
	}

	var prevTables []verifyTableMeta
	if req.PrevLock != nil && len(req.PrevLock.Tables) > 0 {
		prevOrder, pErr := norm.TopoSort(req.PrevLock.Tables)
		if pErr != nil {
			prevOrder = make([]string, 0, len(req.PrevLock.Tables))
			for k := range req.PrevLock.Tables {
				prevOrder = append(prevOrder, k)
			}
			sort.Strings(prevOrder)
		}
		prevTables = tableMetaFromTables(req.PrevLock.Tables, prevOrder)
	}

	migs, err := splitMigrations(req.Artifacts.Migrations)
	if err != nil {
		return verifyMeta{}, err
	}
	existing, err := splitMigrations(req.Artifacts.ExistingMigrations)
	if err != nil {
		return verifyMeta{}, err
	}
	var seedStmts []string
	if strings.TrimSpace(req.Artifacts.SeedSQL) != "" {
		seedStmts, err = sqlsplit.Split(req.Artifacts.SeedSQL)
		if err != nil {
			return verifyMeta{}, fmt.Errorf("split SeedSQL: %w", err)
		}
	}

	var ops []verifyOpMeta
	for _, opName := range norm.SortedOperationNames(req.Spec) {
		op := req.Spec.Operations[opName]
		if !op.Custom || !op.AppliesToTarget("postgres") {
			continue
		}
		om := verifyOpMeta{
			Name:   opName,
			Method: toPascal(opName),
			Kind:   op.Kind,
			Tables: append([]string(nil), op.Tables...),
			Errors: append([]string(nil), op.Errors...),
		}
		if om.Tables == nil {
			om.Tables = []string{}
		}
		if om.Errors == nil {
			om.Errors = []string{}
		}
		for _, p := range op.Params {
			om.Params = append(om.Params, verifyParamMeta{Name: p.Name, Type: p.Type, NotNull: p.NotNull})
		}
		if om.Params == nil {
			om.Params = []verifyParamMeta{}
		}
		ops = append(ops, om)
	}
	if ops == nil {
		ops = []verifyOpMeta{}
	}
	if migs == nil {
		migs = []verifyMigMeta{}
	}
	if existing == nil {
		existing = []verifyMigMeta{}
	}
	if prevTables == nil {
		prevTables = []verifyTableMeta{}
	}

	return verifyMeta{
		Module:             req.Module,
		StorePackage:       pkgName,
		PrimaryTable:       primary,
		SecondaryTable:     secondary,
		Tables:             tables,
		PrevTables:         prevTables,
		HasExisting:        len(req.Artifacts.ExistingMigrations) > 0,
		ExistingCount:      len(req.Artifacts.ExistingMigrations),
		Migrations:         migs,
		ExistingMigrations: existing,
		SeedStatements:     seedStmts,
		CustomOps:          ops,
	}, nil
}

func parsePackageName(src []byte) string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "store.go", src, parser.PackageClauseOnly)
	if err != nil || f.Name == nil || f.Name.Name == "" {
		return "store"
	}
	return f.Name.Name
}

var packageLineRe = regexp.MustCompile(`(?m)^[ \t]*package[ \t]+\w+[ \t]*$`)

// rewriteStorePackage rewrites the package line to "package store" when the
// candidate declares a different package name, matching the staged layout.
func rewriteStorePackage(src []byte) []byte {
	if parsePackageName(src) == "store" {
		return src
	}
	loc := packageLineRe.FindIndex(src)
	if loc == nil {
		return src
	}
	out := make([]byte, 0, len(src))
	out = append(out, src[:loc[0]]...)
	out = append(out, []byte("package store")...)
	out = append(out, src[loc[1]:]...)
	return out
}

func parseSemver(ver string) (major, minor, patch int, ok bool) {
	v := strings.TrimPrefix(ver, "v")
	if i := strings.IndexByte(v, '-'); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 3 {
		return 0, 0, 0, false
	}
	maj, e1 := strconv.Atoi(parts[0])
	min, e2 := strconv.Atoi(parts[1])
	pat, e3 := strconv.Atoi(parts[2])
	if e1 != nil || e2 != nil || e3 != nil {
		return 0, 0, 0, false
	}
	return maj, min, pat, true
}

func compareSemver(a, b string) int {
	aMaj, aMin, aPat, aOK := parseSemver(a)
	bMaj, bMin, bPat, bOK := parseSemver(b)
	if !aOK || !bOK {
		return strings.Compare(a, b)
	}
	if aMaj != bMaj {
		return aMaj - bMaj
	}
	if aMin != bMin {
		return aMin - bMin
	}
	return aPat - bPat
}

func escapeModulePath(path string) string {
	var b strings.Builder
	for _, r := range path {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('!')
			b.WriteRune(r - 'A' + 'a')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

type modDep struct {
	Path    string
	Version string
	Dir     string
}

// pgxRuntimeDeps lists pgx v5 and its runtime transitive dependencies that
// must be resolved locally so the ephemeral module runs 100% offline.
var pgxRuntimeDeps = []string{
	"github.com/jackc/pgx/v5",
	"github.com/jackc/pgpassfile",
	"github.com/jackc/pgservicefile",
	"github.com/jackc/puddle/v2",
	"golang.org/x/sync",
	"golang.org/x/text",
}

// goModCache resolves the module cache root once per Verify instead of once
// per dependency.
func goModCache(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "go", "env", "GOMODCACHE").Output()
	if err != nil {
		return "", fmt.Errorf("locate GOMODCACHE: %w", err)
	}
	modCache := strings.TrimSpace(string(out))
	if modCache == "" {
		return "", fmt.Errorf("go env GOMODCACHE returned an empty path")
	}
	return modCache, nil
}

func findModule(modCache, path string) (modDep, error) {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range info.Deps {
			if dep.Path != path {
				continue
			}
			ver := dep.Version
			if dep.Replace != nil {
				if dep.Replace.Version == "" && dep.Replace.Path != "" {
					return modDep{Path: path, Version: ver, Dir: dep.Replace.Path}, nil
				}
				if dep.Replace.Version != "" {
					ver = dep.Replace.Version
				}
			}
			candidate := filepath.Join(modCache, filepath.FromSlash(escapeModulePath(path))+"@"+ver)
			if fi, statErr := os.Stat(candidate); statErr == nil && fi.IsDir() {
				return modDep{Path: path, Version: ver, Dir: candidate}, nil
			}
		}
	}

	matches, gErr := filepath.Glob(filepath.Join(modCache, filepath.FromSlash(escapeModulePath(path))+"@*"))
	if gErr != nil || len(matches) == 0 {
		return modDep{}, fmt.Errorf("module %s not found in GOMODCACHE %s", path, modCache)
	}
	sort.Slice(matches, func(i, j int) bool {
		vi := strings.TrimPrefix(filepath.Base(matches[i]), filepath.Base(filepath.FromSlash(escapeModulePath(path)))+"@")
		vj := strings.TrimPrefix(filepath.Base(matches[j]), filepath.Base(filepath.FromSlash(escapeModulePath(path)))+"@")
		return compareSemver(vi, vj) < 0
	})
	chosen := matches[len(matches)-1]
	base := filepath.Base(filepath.FromSlash(escapeModulePath(path)))
	ver := strings.TrimPrefix(filepath.Base(chosen), base+"@")
	return modDep{Path: path, Version: ver, Dir: chosen}, nil
}

func (e *Engine) verifyInSandbox(ctx context.Context, req norm.VerifyRequest) (norm.VerifyResult, error) {
	if err := norm.ValidateGeneratedGo(req.Artifacts.StoreGo); err != nil {
		return norm.VerifyResult{
			Passed:  false,
			Stderr:  err.Error(),
			Summary: "AST validation failed before sandbox execution",
		}, nil
	}

	// Resolve every local module dependency BEFORE starting the embedded
	// PostgreSQL sandbox so a missing module fails fast without booting
	// PostgreSQL. GOMODCACHE is resolved once, not once per dependency.
	modCache, err := goModCache(ctx)
	if err != nil {
		return norm.VerifyResult{}, err
	}
	deps := make([]modDep, 0, len(pgxRuntimeDeps))
	for _, path := range pgxRuntimeDeps {
		dep, err := findModule(modCache, path)
		if err != nil {
			return norm.VerifyResult{}, err
		}
		deps = append(deps, dep)
	}

	// Start the shared embedded PostgreSQL instance on first Verify. The
	// per-test schemas (CREATE SCHEMA / DROP SCHEMA ... CASCADE with a
	// bounded timeout) are created and dropped by the generated test
	// template itself, so no engine-level schema is needed here.
	dsn, err := e.baseAdminDSN()
	if err != nil {
		return norm.VerifyResult{}, err
	}

	tmpDir, err := os.MkdirTemp("", "norm-postgres-verify-*")
	if err != nil {
		return norm.VerifyResult{}, fmt.Errorf("create temp sandbox dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	var goMod strings.Builder
	goMod.WriteString("module verifyapp\n\ngo 1.27\n\nrequire (\n")
	for _, d := range deps {
		fmt.Fprintf(&goMod, "\t%s %s\n", d.Path, d.Version)
	}
	goMod.WriteString(")\n\n")
	for _, d := range deps {
		fmt.Fprintf(&goMod, "replace %s => %s\n", d.Path, d.Dir)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte(goMod.String()), 0o644); err != nil {
		return norm.VerifyResult{}, err
	}

	pkgName := parsePackageName(req.Artifacts.StoreGo)
	storeDir := filepath.Join(tmpDir, "store")
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		return norm.VerifyResult{}, err
	}
	if err := os.WriteFile(filepath.Join(storeDir, "store.go"), rewriteStorePackage(req.Artifacts.StoreGo), 0o644); err != nil {
		return norm.VerifyResult{}, err
	}

	meta, err := buildVerifyMeta(req, pkgName)
	if err != nil {
		return norm.VerifyResult{}, err
	}
	testSrc, err := renderVerifyTest(meta)
	if err != nil {
		return norm.VerifyResult{}, err
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "verify_test.go"), testSrc, 0o644); err != nil {
		return norm.VerifyResult{}, err
	}

	cmd := exec.CommandContext(ctx, "go", "test", "-v", "-race", "-count=1", "./...")
	cmd.Dir = tmpDir
	cmd.Env = append(os.Environ(), "GOPROXY=off", "GOSUMDB=off", "CGO_ENABLED=1", "NORM_PG_DSN="+dsn)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	if runErr != nil {
		combinedErr := strings.TrimSpace(stderr.String())
		if combinedErr == "" {
			combinedErr = strings.TrimSpace(stdout.String())
		} else if strings.TrimSpace(stdout.String()) != "" {
			combinedErr = strings.TrimSpace(stdout.String()) + "\n" + combinedErr
		}
		return norm.VerifyResult{
			Passed:  false,
			Stdout:  stdout.String(),
			Stderr:  combinedErr,
			Summary: fmt.Sprintf("postgres sandbox verification failed: %v", runErr),
		}, nil
	}

	return norm.VerifyResult{
		Passed:  true,
		Stdout:  stdout.String(),
		Stderr:  stderr.String(),
		Summary: "postgres sandbox verification passed (migrations, golden, sqlstate, single-round-trip, rollback, concurrent -race)",
	}, nil
}

func findTableMeta(meta verifyMeta, name string) (verifyTableMeta, bool) {
	for _, t := range meta.Tables {
		if t.Name == name {
			return t, true
		}
	}
	return verifyTableMeta{}, false
}

func isTransferLike(op verifyOpMeta) bool {
	textParams, intParams := 0, 0
	for _, p := range op.Params {
		switch p.Type {
		case norm.TypeText:
			textParams++
		case norm.TypeInt:
			intParams++
		}
	}
	return textParams >= 2 && intParams >= 1
}

func firstTransferLikeOp(meta verifyMeta) (verifyOpMeta, bool) {
	for _, op := range meta.CustomOps {
		if op.Kind == norm.OpWrite && isTransferLike(op) {
			return op, true
		}
	}
	return verifyOpMeta{}, false
}

func firstCustomWriteOp(meta verifyMeta) (verifyOpMeta, bool) {
	if op, ok := firstTransferLikeOp(meta); ok {
		return op, true
	}
	for _, op := range meta.CustomOps {
		if op.Kind == norm.OpWrite {
			return op, true
		}
	}
	return verifyOpMeta{}, false
}

func sampleLiteralForType(typ string) string {
	switch typ {
	case norm.TypeInt:
		return "int64(1)"
	case norm.TypeBool:
		return "true"
	case norm.TypeJSON:
		return `"{}"`
	case norm.TypeTimestamp:
		return `"2026-01-01T00:00:00Z"`
	case norm.TypeBlob:
		return `[]byte("x")`
	default:
		return `"x"`
	}
}

func transferCallArgs(op verifyOpMeta, fromExpr, toExpr, amountExpr string) string {
	parts := make([]string, 0, len(op.Params))
	for _, p := range op.Params {
		lname := strings.ToLower(p.Name)
		switch {
		case strings.Contains(lname, "from"):
			parts = append(parts, fromExpr)
		case p.Type == norm.TypeInt:
			parts = append(parts, amountExpr)
		case strings.Contains(lname, "to"):
			parts = append(parts, toExpr)
		default:
			parts = append(parts, sampleLiteralForType(p.Type))
		}
	}
	return strings.Join(parts, ", ")
}

func pkArgExpr(pkType string) string {
	switch pkType {
	case norm.TypeInt:
		return "int64(1)"
	case norm.TypeBool:
		return "true"
	case norm.TypeBlob:
		return `[]byte("g-1")`
	default:
		return `"g-1"`
	}
}

// tableHasNullable reports whether the golden test inserts a second
// nullable-fields-nil row ("g-nil") for this table.
func tableHasNullable(tbl verifyTableMeta) bool {
	for _, c := range tbl.Columns {
		if !c.PrimaryKey && !c.NotNull {
			return true
		}
	}
	return false
}

// nilRowPKExpr is the primary-key expression of the golden "g-nil" row.
// For int primary keys that row's key is the outer seq (2), not "g-1"'s 1.
func nilRowPKExpr(pkType string) string {
	switch pkType {
	case norm.TypeInt:
		return "seq"
	case norm.TypeBool:
		return "true"
	case norm.TypeBlob:
		return `[]byte("g-nil")`
	default:
		return `"g-nil"`
	}
}

// pkFidelityCond compares the struct returned by Get<Struct>ByID against
// the expected primary-key argument.
func pkFidelityCond(pkType, field, argExpr string) string {
	switch pkType {
	case norm.TypeBlob:
		return fmt.Sprintf("string(got.%s) != string(%s)", field, argExpr)
	default:
		return fmt.Sprintf("got.%s != %s", field, argExpr)
	}
}

// updatedColFidelityCond compares the read-back updated column against the
// value written by Update. JSON compares whitespace-stripped because
// PostgreSQL normalizes jsonb spacing ('{"a":1}' -> '{"a": 1}').
func updatedColFidelityCond(col verifyColMeta) string {
	f := "got2." + col.Field
	u := "upd." + col.Field
	strip := func(expr string) string {
		return fmt.Sprintf("strings.Join(strings.Fields(%s), \"\")", expr)
	}
	switch col.Type {
	case norm.TypeJSON:
		if col.NotNull {
			return fmt.Sprintf("%s != %s", strip(f), strip(u))
		}
		return fmt.Sprintf("%s == nil || %s == nil || %s != %s", f, u, strip("*"+f), strip("*"+u))
	case norm.TypeBlob:
		return fmt.Sprintf("string(%s) != string(%s)", f, u)
	default:
		if col.NotNull {
			return fmt.Sprintf("%s != %s", f, u)
		}
		return fmt.Sprintf("%s == nil || %s == nil || *%s != *%s", f, u, f, u)
	}
}

func buildSampleStructExpr(tbl verifyTableMeta, idVar string, populateNullable bool) string {
	var parts []string
	for _, col := range tbl.Columns {
		required := col.PrimaryKey || col.NotNull
		if col.PrimaryKey {
			switch col.Type {
			case norm.TypeInt:
				parts = append(parts, fmt.Sprintf("%s: seq", col.Field))
			case norm.TypeBool:
				parts = append(parts, fmt.Sprintf("%s: true", col.Field))
			case norm.TypeBlob:
				parts = append(parts, fmt.Sprintf("%s: []byte(%s)", col.Field, idVar))
			default:
				parts = append(parts, fmt.Sprintf("%s: %s", col.Field, idVar))
			}
			continue
		}
		if !required && !populateNullable {
			continue
		}
		if !required && col.RefTable != "" {
			continue
		}
		if required && col.RefTable != "" {
			switch col.Type {
			case norm.TypeInt:
				parts = append(parts, fmt.Sprintf("%s: int64(1)", col.Field))
			case norm.TypeBool:
				parts = append(parts, fmt.Sprintf("%s: true", col.Field))
			case norm.TypeBlob:
				parts = append(parts, fmt.Sprintf("%s: []byte(\"g-1\")", col.Field))
			default:
				parts = append(parts, fmt.Sprintf("%s: \"g-1\"", col.Field))
			}
			continue
		}
		switch col.Type {
		case norm.TypeInt:
			if required {
				if col.Unique {
					parts = append(parts, fmt.Sprintf("%s: seq + 100", col.Field))
				} else {
					parts = append(parts, fmt.Sprintf("%s: 100", col.Field))
				}
			} else if col.Unique {
				parts = append(parts, fmt.Sprintf("%s: func() *int64 { v := seq + 100; return &v }()", col.Field))
			} else {
				parts = append(parts, fmt.Sprintf("%s: func() *int64 { v := int64(42); return &v }()", col.Field))
			}
		case norm.TypeBool:
			if required {
				parts = append(parts, fmt.Sprintf("%s: true", col.Field))
			} else {
				parts = append(parts, fmt.Sprintf("%s: func() *bool { v := true; return &v }()", col.Field))
			}
		case norm.TypeJSON:
			if required {
				if col.Unique {
					parts = append(parts, fmt.Sprintf(`%s: fmt.Sprintf("{\"id\":%%q}", %s)`, col.Field, idVar))
				} else {
					parts = append(parts, fmt.Sprintf(`%s: "{\"ok\":true}"`, col.Field))
				}
			} else {
				parts = append(parts, fmt.Sprintf(`%s: func() *string { v := "{\"ok\":true}"; return &v }()`, col.Field))
			}
		case norm.TypeTimestamp:
			if required {
				parts = append(parts, fmt.Sprintf(`%s: "2026-12-30T00:00:00Z"`, col.Field))
			} else {
				parts = append(parts, fmt.Sprintf(`%s: func() *string { v := "2026-12-30T00:00:00Z"; return &v }()`, col.Field))
			}
		case norm.TypeBlob:
			if col.Unique {
				parts = append(parts, fmt.Sprintf(`%s: []byte("blob-" + %s)`, col.Field, idVar))
			} else {
				parts = append(parts, fmt.Sprintf(`%s: []byte("blob-data")`, col.Field))
			}
		default:
			if required {
				if col.Unique {
					parts = append(parts, fmt.Sprintf(`%s: "%s-" + %s`, col.Field, col.Name, idVar))
				} else {
					parts = append(parts, fmt.Sprintf(`%s: "sample-" + %s`, col.Field, idVar))
				}
			} else if col.Unique {
				parts = append(parts, fmt.Sprintf(`%s: func() *string { v := "%s-" + %s; return &v }()`, col.Field, col.Name, idVar))
			} else {
				parts = append(parts, fmt.Sprintf(`%s: func() *string { v := "sample"; return &v }()`, col.Field))
			}
		}
	}
	return fmt.Sprintf("storepkg.%s{%s}", tbl.StructName, strings.Join(parts, ", "))
}

// updateValueForCol returns the golden-update value for a column. JSON
// columns must get valid JSON and timestamp columns a valid RFC3339 UTC
// timestamp, otherwise the UPDATE fails the jsonb / timestamptz parse.
func updateValueForCol(col verifyColMeta) (field, value string, ok bool) {
	required := col.PrimaryKey || col.NotNull
	switch col.Type {
	case norm.TypeInt:
		if required {
			return col.Field, "int64(999)", true
		}
		return col.Field, "func() *int64 { v := int64(999); return &v }()", true
	case norm.TypeText:
		if required {
			return col.Field, `"updated-row"`, true
		}
		return col.Field, `func() *string { v := "updated-row"; return &v }()`, true
	case norm.TypeJSON:
		if required {
			return col.Field, `"{\"updated\":true}"`, true
		}
		return col.Field, `func() *string { v := "{\"updated\":true}"; return &v }()`, true
	case norm.TypeTimestamp:
		if required {
			return col.Field, `"2026-01-02T03:04:05Z"`, true
		}
		return col.Field, `func() *string { v := "2026-01-02T03:04:05Z"; return &v }()`, true
	case norm.TypeBool:
		if required {
			return col.Field, "false", true
		}
		return col.Field, "func() *bool { v := false; return &v }()", true
	case norm.TypeBlob:
		return col.Field, `[]byte("updated-blob")`, true
	}
	return "", "", false
}

func genSamples(meta verifyMeta) string {
	var b strings.Builder
	for _, tbl := range meta.Tables {
		expr := buildSampleStructExpr(tbl, "idVal", true)
		fmt.Fprintf(&b, "func sample%sRow(id string, seq int64) storepkg.%s {\n\tidVal := id\n\treturn %s\n}\n\n", tbl.StructName, tbl.StructName, expr)
	}
	return b.String()
}

func genGolden(meta verifyMeta) string {
	var b strings.Builder
	b.WriteString("func TestGoldenHappyPath(t *testing.T) {\n")
	b.WriteString("\tmeta := loadMeta(t)\n")
	b.WriteString("\tdb, _ := openPostgres(t, 4)\n")
	b.WriteString("\tapplyMigrationList(t, db, meta.Migrations)\n")
	b.WriteString("\ts := storepkg.NewStore(db)\n")
	b.WriteString("\tctx := context.Background()\n")
	b.WriteString("\tseq := int64(2)\n\t_ = seq\n")

	for _, tbl := range meta.Tables {
		fmt.Fprintf(&b, "\t{\n\t\trow := sample%sRow(\"g-1\", 1)\n", tbl.StructName)
		fmt.Fprintf(&b, "\t\tif err := s.Insert%s(ctx, row); err != nil {\n\t\t\tt.Fatalf(\"Insert%s failed: %%v\", err)\n\t\t}\n", tbl.StructName, tbl.StructName)

		if tableHasNullable(tbl) {
			nilExpr := buildSampleStructExpr(tbl, `"g-nil"`, false)
			fmt.Fprintf(&b, "\t\tnilRow := %s\n", nilExpr)
			fmt.Fprintf(&b, "\t\tif err := s.Insert%s(ctx, nilRow); err != nil {\n\t\t\tt.Fatalf(\"Insert%s (nullable fields nil) failed: %%v\", err)\n\t\t}\n", tbl.StructName, tbl.StructName)
		}

		if tbl.PKCol != "" {
			fmt.Fprintf(&b, "\t\tgot, err := s.Get%sByID(ctx, %s)\n", tbl.StructName, pkArgExpr(tbl.PKType))
			b.WriteString("\t\tif err != nil {\n")
			fmt.Fprintf(&b, "\t\t\tt.Fatalf(\"Get%sByID failed: %%v\", err)\n", tbl.StructName)
			b.WriteString("\t\t}\n")
			fmt.Fprintf(&b, "\t\tif %s {\n", pkFidelityCond(tbl.PKType, tbl.PKField, pkArgExpr(tbl.PKType)))
			fmt.Fprintf(&b, "\t\t\tt.Fatalf(\"Get%sByID primary key fidelity: got %%v, want %%v\", got.%s, %s)\n", tbl.StructName, tbl.PKField, pkArgExpr(tbl.PKType))
			b.WriteString("\t\t}\n")

			// Update round-trip on first updatable column (prefer int).
			var updCol *verifyColMeta
			for _, pref := range []string{norm.TypeInt, norm.TypeText, norm.TypeBool, norm.TypeJSON, norm.TypeTimestamp, norm.TypeBlob} {
				for i := range tbl.Columns {
					c := tbl.Columns[i]
					if !c.PrimaryKey && c.Type == pref {
						updCol = &tbl.Columns[i]
						break
					}
				}
				if updCol != nil {
					break
				}
			}
			if updCol != nil {
				field, val, _ := updateValueForCol(*updCol)
				fmt.Fprintf(&b, "\t\tupd := sample%sRow(\"g-1\", 1)\n\t\tupd.%s = %s\n", tbl.StructName, field, val)
				fmt.Fprintf(&b, "\t\tif err := s.Update%s(ctx, upd); err != nil {\n\t\t\tt.Fatalf(\"Update%s failed: %%v\", err)\n\t\t}\n", tbl.StructName, tbl.StructName)
				fmt.Fprintf(&b, "\t\tgot2, err := s.Get%sByID(ctx, %s)\n", tbl.StructName, pkArgExpr(tbl.PKType))
				b.WriteString("\t\tif err != nil {\n")
				fmt.Fprintf(&b, "\t\t\tt.Fatalf(\"Get%sByID after update failed: %%v\", err)\n", tbl.StructName)
				b.WriteString("\t\t}\n")
				fmt.Fprintf(&b, "\t\tif %s {\n", updatedColFidelityCond(*updCol))
				fmt.Fprintf(&b, "\t\t\tt.Fatalf(\"Get%sByID updated column fidelity on %s: got %%v, want %%v\", got2.%s, upd.%s)\n", tbl.StructName, updCol.Name, updCol.Field, updCol.Field)
				b.WriteString("\t\t}\n")
			}
		}

		fmt.Fprintf(&b, "\t\tlisted, err := s.List%s(ctx)\n\t\tif err != nil {\n\t\t\tt.Fatalf(\"List%s failed: %%v\", err)\n\t\t}\n", tbl.PluralName, tbl.PluralName)
		b.WriteString("\t\tif len(listed) < 1 {\n\t\t\tt.Fatalf(\"List returned 0 rows\")\n\t\t}\n")
		b.WriteString("\t}\n")
	}

	// Native PostgreSQL column type checks for every table/column.
	b.WriteString("\twantTypes := map[string]string{\"text\": \"text\", \"int\": \"bigint\", \"bool\": \"boolean\", \"json\": \"jsonb\", \"timestamp\": \"timestamp with time zone\", \"blob\": \"bytea\"}\n")
	b.WriteString("\tfor _, tbl := range meta.Tables {\n\t\tfor _, col := range tbl.Columns {\n")
	b.WriteString("\t\t\tvar dt string\n")
	b.WriteString("\t\t\tif err := db.QueryRow(\"SELECT data_type FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2\", tbl.Name, col.Name).Scan(&dt); err != nil {\n")
	b.WriteString("\t\t\t\tt.Fatalf(\"column type lookup %s.%s: %v\", tbl.Name, col.Name, err)\n\t\t\t}\n")
	b.WriteString("\t\t\tif want := wantTypes[col.Type]; dt != want {\n")
	b.WriteString("\t\t\t\tt.Fatalf(\"column %s.%s has PostgreSQL type %q, want %q\", tbl.Name, col.Name, dt, want)\n\t\t\t}\n")
	b.WriteString("\t\t}\n\t}\n")

	// Delete phase in reverse topological order (FK-safe). Both the golden
	// "g-1" row and the nullable-fields "g-nil" row are deleted per table
	// (children first) so remaining child FK rows never block parent
	// deletes.
	for i := len(meta.Tables) - 1; i >= 0; i-- {
		tbl := meta.Tables[i]
		if tbl.PKCol == "" {
			continue
		}
		deleteIDs := []string{pkArgExpr(tbl.PKType)}
		if tableHasNullable(tbl) {
			deleteIDs = append(deleteIDs, nilRowPKExpr(tbl.PKType))
		}
		for _, idExpr := range deleteIDs {
			fmt.Fprintf(&b, "\tif err := s.Delete%s(ctx, %s); err != nil {\n\t\tt.Fatalf(\"Delete%s failed: %%v\", err)\n\t}\n", tbl.StructName, idExpr, tbl.StructName)
			fmt.Fprintf(&b, "\tif _, err := s.Get%sByID(ctx, %s); err == nil {\n\t\tt.Fatalf(\"Get%sByID after delete must fail\")\n\t}\n", tbl.StructName, idExpr, tbl.StructName)
		}
	}
	b.WriteString("}\n\n")
	return b.String()
}

func genConcurrentDoubleSpend(meta verifyMeta) string {
	primary, _ := findTableMeta(meta, meta.PrimaryTable)
	var b strings.Builder
	b.WriteString("func TestConcurrentDoubleSpend(t *testing.T) {\n")
	b.WriteString("\tdb, _ := openPostgres(t, 4)\n")
	b.WriteString("\tmeta := loadMeta(t)\n")
	b.WriteString("\tapplyMigrationList(t, db, meta.Migrations)\n")
	b.WriteString("\ts := storepkg.NewStore(db)\n")
	b.WriteString("\tconst workers = 20\n")
	b.WriteString("\tstart := make(chan struct{})\n")
	b.WriteString("\terrs := make(chan error, workers)\n")
	b.WriteString("\tvar wg sync.WaitGroup\n\twg.Add(workers)\n")
	b.WriteString("\tfor i := 0; i < workers; i++ {\n\t\tgo func(idx int) {\n\t\t\tdefer wg.Done()\n\t\t\t<-start\n")
	fmt.Fprintf(&b, "\t\t\tid := fmt.Sprintf(\"conc-%%d\", idx)\n\t\t\terrs <- s.Insert%s(context.Background(), sample%sRow(id, int64(idx)))\n\t\t}(i)\n\t}\n", primary.StructName, primary.StructName)
	b.WriteString("\tclose(start)\n\twg.Wait()\n\tclose(errs)\n")
	b.WriteString("\tfor err := range errs {\n\t\tif err != nil {\n\t\t\tt.Fatalf(\"concurrent write failed: %v\", err)\n\t\t}\n\t}\n")
	b.WriteString("}\n\n")
	return b.String()
}

func genSQLState(meta verifyMeta) string {
	op, ok := firstTransferLikeOp(meta)
	if !ok {
		return ""
	}
	hasScenario := false
	for _, e := range op.Errors {
		switch e {
		case "insufficient_funds", "account_not_found", "same_account", "invalid_amount":
			hasScenario = true
		}
	}
	if !hasScenario {
		return ""
	}
	primary, _ := findTableMeta(meta, meta.PrimaryTable)
	var b strings.Builder
	b.WriteString("func TestSQLStateErrorMapping(t *testing.T) {\n")
	b.WriteString("\tdb, _ := openPostgres(t, 4)\n")
	b.WriteString("\tmeta := loadMeta(t)\n")
	b.WriteString("\tapplyMigrationList(t, db, meta.Migrations)\n")
	b.WriteString("\ts := storepkg.NewStore(db)\n")
	b.WriteString("\tctx := context.Background()\n")
	fmt.Fprintf(&b, "\tif err := s.Insert%s(ctx, sample%sRow(\"acc-a\", 100)); err != nil {\n\t\tt.Fatalf(\"seed acc-a: %%v\", err)\n\t}\n", primary.StructName, primary.StructName)
	fmt.Fprintf(&b, "\tif err := s.Insert%s(ctx, sample%sRow(\"acc-b\", 101)); err != nil {\n\t\tt.Fatalf(\"seed acc-b: %%v\", err)\n\t}\n", primary.StructName, primary.StructName)
	for _, e := range op.Errors {
		var fromE, toE, amtE string
		switch e {
		case "insufficient_funds":
			fromE, toE, amtE = `"acc-a"`, `"acc-b"`, "int64(1000)"
		case "account_not_found":
			fromE, toE, amtE = `"acc-a"`, `"acc-missing"`, "int64(1)"
		case "same_account":
			fromE, toE, amtE = `"acc-a"`, `"acc-a"`, "int64(1)"
		case "invalid_amount":
			fromE, toE, amtE = `"acc-a"`, `"acc-b"`, "int64(0)"
		default:
			continue
		}
		sentinel := "Err" + toPascal(e)
		args := transferCallArgs(op, fromE, toE, amtE)
		fmt.Fprintf(&b, "\tif _, err := s.%s(ctx, %s); !errors.Is(err, storepkg.%s) {\n\t\tt.Fatalf(\"expected %s to map to storepkg.%s, got: %%v\", err)\n\t}\n", op.Method, args, sentinel, e, sentinel)
	}
	b.WriteString("}\n\n")
	return b.String()
}

func genSingleRoundTrip(meta verifyMeta) string {
	op, ok := firstCustomWriteOp(meta)
	if !ok {
		return ""
	}
	primary, _ := findTableMeta(meta, meta.PrimaryTable)
	var b strings.Builder
	b.WriteString("func TestSingleRoundTrip(t *testing.T) {\n")
	b.WriteString("\tdb, dsn := openPostgres(t, 4)\n")
	b.WriteString("\tmeta := loadMeta(t)\n")
	b.WriteString("\tapplyMigrationList(t, db, meta.Migrations)\n")
	b.WriteString("\tctx := context.Background()\n")
	b.WriteString("\tplain := storepkg.NewStore(db)\n")
	fmt.Fprintf(&b, "\tif err := plain.Insert%s(ctx, sample%sRow(\"acc-a\", 100)); err != nil {\n\t\tt.Fatalf(\"seed acc-a: %%v\", err)\n\t}\n", primary.StructName, primary.StructName)
	fmt.Fprintf(&b, "\tif err := plain.Insert%s(ctx, sample%sRow(\"acc-b\", 101)); err != nil {\n\t\tt.Fatalf(\"seed acc-b: %%v\", err)\n\t}\n", primary.StructName, primary.StructName)
	b.WriteString("\tcounter := &atomic.Int64{}\n")
	b.WriteString("\tcdb := openCountingDB(t, dsn, counter)\n")
	b.WriteString("\ts := storepkg.NewStore(cdb)\n")
	b.WriteString("\tcounter.Store(0)\n")
	args := transferCallArgs(op, `"acc-a"`, `"acc-b"`, "int64(1)")
	fmt.Fprintf(&b, "\tif _, err := s.%s(ctx, %s); err != nil {\n\t\tt.Fatalf(\"single round-trip call failed: %%v\", err)\n\t}\n", op.Method, args)
	b.WriteString("\tif got := counter.Load(); got != 1 {\n\t\tt.Fatalf(\"single round-trip violated: roundTrips=%d, want 1\", got)\n\t}\n")
	b.WriteString("}\n\n")
	return b.String()
}

func genBidirectional(meta verifyMeta) string {
	op, ok := firstTransferLikeOp(meta)
	if !ok {
		return ""
	}
	primary, _ := findTableMeta(meta, meta.PrimaryTable)
	var b strings.Builder
	b.WriteString("func TestConcurrentBidirectionalNoDeadlock(t *testing.T) {\n")
	b.WriteString("\tdb, _ := openPostgres(t, 4)\n")
	b.WriteString("\tmeta := loadMeta(t)\n")
	b.WriteString("\tapplyMigrationList(t, db, meta.Migrations)\n")
	b.WriteString("\ts := storepkg.NewStore(db)\n")
	b.WriteString("\tctx := context.Background()\n")
	b.WriteString("\tfor round := 0; round < 5; round++ {\n")
	b.WriteString("\t\taID := fmt.Sprintf(\"bidir-a-%d\", round)\n")
	b.WriteString("\t\tbID := fmt.Sprintf(\"bidir-b-%d\", round)\n")
	fmt.Fprintf(&b, "\t\tif err := s.Insert%s(ctx, sample%sRow(aID, 100)); err != nil {\n\t\t\tt.Fatalf(\"seed A round %%d: %%v\", round, err)\n\t\t}\n", primary.StructName, primary.StructName)
	fmt.Fprintf(&b, "\t\tif err := s.Insert%s(ctx, sample%sRow(bID, 101)); err != nil {\n\t\t\tt.Fatalf(\"seed B round %%d: %%v\", round, err)\n\t\t}\n", primary.StructName, primary.StructName)
	b.WriteString("\t\tstart := make(chan struct{})\n")
	b.WriteString("\t\terrs := make(chan error, 20)\n")
	b.WriteString("\t\tvar wg sync.WaitGroup\n\t\twg.Add(20)\n")
	b.WriteString("\t\tfor i := 0; i < 20; i++ {\n\t\t\tgo func(idx int) {\n\t\t\t\tdefer wg.Done()\n\t\t\t\t<-start\n")
	b.WriteString("\t\t\t\tfromID, toID := aID, bID\n\t\t\t\tif idx%2 == 1 {\n\t\t\t\t\tfromID, toID = bID, aID\n\t\t\t\t}\n")
	args := transferCallArgs(op, "fromID", "toID", "int64(1)")
	fmt.Fprintf(&b, "\t\t\t\t_, err := s.%s(ctx, %s)\n\t\t\t\terrs <- err\n\t\t\t}(i)\n\t\t}\n", op.Method, args)
	b.WriteString("\t\tclose(start)\n\t\twg.Wait()\n\t\tclose(errs)\n")
	b.WriteString("\t\tfor err := range errs {\n\t\t\tif err != nil {\n\t\t\t\tt.Fatalf(\"concurrent bidirectional transfer failed in round %d (deadlock_timeout=50ms): %v\", round, err)\n\t\t\t}\n\t\t}\n")
	if primary.BalanceCol != "" && primary.PKType == norm.TypeText && primary.PKCol != "" {
		balQ := fmt.Sprintf("SELECT %s FROM %s WHERE %s = $1", quoteIdent(primary.BalanceCol), quoteIdent(primary.Name), quoteIdent(primary.PKCol))
		fmt.Fprintf(&b, "\t\tvar balA, balB int64\n")
		fmt.Fprintf(&b, "\t\tif err := db.QueryRow(%q, aID).Scan(&balA); err != nil {\n\t\t\tt.Fatalf(\"read balance A round %%d: %%v\", round, err)\n\t\t}\n", balQ)
		fmt.Fprintf(&b, "\t\tif err := db.QueryRow(%q, bID).Scan(&balB); err != nil {\n\t\t\tt.Fatalf(\"read balance B round %%d: %%v\", round, err)\n\t\t}\n", balQ)
		b.WriteString("\t\tif balA+balB != 200 {\n\t\t\tt.Fatalf(\"balance invariant drift in round %d: A=%d B=%d sum=%d want 200\", round, balA, balB, balA+balB)\n\t\t}\n")
	}
	b.WriteString("\t}\n")
	b.WriteString("}\n\n")
	return b.String()
}

func genV1Transfer(meta verifyMeta) string {
	op, ok := firstTransferLikeOp(meta)
	if !ok {
		return ""
	}
	primary, found := findTableMeta(meta, meta.PrimaryTable)
	if !found || primary.PKType != norm.TypeText || primary.PKCol == "" {
		return ""
	}
	fromSeed := fmt.Sprintf("%q", "seed-"+primary.Name+"-"+primary.PKCol+"-1")
	toSeed := fmt.Sprintf("%q", "seed-"+primary.Name+"-"+primary.PKCol+"-2")
	args := transferCallArgs(op, fromSeed, toSeed, "int64(1)")
	var b strings.Builder
	b.WriteString("\t\t{\n\t\t\ts2 := storepkg.NewStore(db2)\n")
	fmt.Fprintf(&b, "\t\t\tif _, err := s2.%s(context.Background(), %s); err != nil {\n\t\t\t\tt.Fatalf(\"execute V1 stored function in seeded Day-2 replay: %%v\", err)\n\t\t\t}\n\t\t}\n", op.Method, args)
	return b.String()
}

const verifyTestTemplate = `package verifyapp

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	storepkg "verifyapp/store"
)

var _ = errors.Is
var _ = time.RFC3339Nano

const rawVerifyMeta = __META_JSON__

type metaInfo struct {
	Module             string
	StorePackage       string
	PrimaryTable       string
	SecondaryTable     string
	Tables             []tableInfo
	PrevTables         []tableInfo
	HasExisting        bool
	ExistingCount      int
	Migrations         []migInfo
	ExistingMigrations []migInfo
	SeedStatements     []string
	CustomOps          []opInfo
}

type migInfo struct {
	Name       string
	Statements []string
}

type tableInfo struct {
	Name       string
	StructName string
	PluralName string
	PKCol      string
	PKField    string
	PKType     string
	BalanceCol string
	Columns    []colInfo
}

type colInfo struct {
	Name       string
	Field      string
	Type       string
	PrimaryKey bool
	NotNull    bool
	Unique     bool
	RefTable   string
	RefCol     string
}

type opInfo struct {
	Name   string
	Method string
	Kind   string
	Tables []string
	Params []paramInfo
	Errors []string
}

type paramInfo struct {
	Name    string
	Type    string
	NotNull bool
}

func loadMeta(t *testing.T) metaInfo {
	t.Helper()
	var m metaInfo
	if err := json.Unmarshal([]byte(rawVerifyMeta), &m); err != nil {
		t.Fatalf("unmarshal verify meta: %v", err)
	}
	return m
}

func quoteIdent(s string) string {
	return "\"" + strings.ReplaceAll(s, "\"", "\"\"") + "\""
}

func adminDSN(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	q := u.Query()
	q.Del("search_path")
	u.RawQuery = q.Encode()
	return u.String()
}

func dsnWithSchema(base, schema string) string {
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

func newSchemaName() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "norm_v_fallback"
	}
	return "norm_v_" + hex.EncodeToString(raw[:])
}

func openPostgres(t *testing.T, maxConns int) (*sql.DB, string) {
	t.Helper()
	base := os.Getenv("NORM_PG_DSN")
	if base == "" {
		t.Fatal("NORM_PG_DSN environment variable is not set")
	}
	schema := newSchemaName()
	admin, err := sql.Open("pgx", adminDSN(base))
	if err != nil {
		t.Fatalf("open admin connection: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	if _, err := admin.Exec(fmt.Sprintf("CREATE SCHEMA %s", quoteIdent(schema))); err != nil {
		t.Fatalf("create schema %s: %v", schema, err)
	}
	t.Cleanup(func() {
		dropCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = admin.ExecContext(dropCtx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", quoteIdent(schema)))
	})
	dsn := dsnWithSchema(base, schema)
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(maxConns)
	if err := db.Ping(); err != nil {
		t.Fatalf("ping postgres schema %s: %v", schema, err)
	}
	return db, dsn
}

func applyMigrationList(t *testing.T, db *sql.DB, migs []migInfo) {
	t.Helper()
	for _, m := range migs {
		for _, stmt := range m.Statements {
			if strings.TrimSpace(stmt) == "" {
				continue
			}
			if _, err := db.Exec(stmt); err != nil {
				t.Fatalf("exec migration %s: %v (statement: %s)", m.Name, err, stmt)
			}
		}
	}
}

func requireColumns(t *testing.T, db *sql.DB, tables []tableInfo) {
	t.Helper()
	for _, tbl := range tables {
		for _, col := range tbl.Columns {
			var n int
			if err := db.QueryRow("SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2", tbl.Name, col.Name).Scan(&n); err != nil {
				t.Fatalf("column lookup %s.%s: %v", tbl.Name, col.Name, err)
			}
			if n != 1 {
				t.Fatalf("column %s.%s missing after migration replay", tbl.Name, col.Name)
			}
		}
	}
}

func seedPKValue(tbl string, pk colInfo, suffix string) any {
	switch pk.Type {
	case "int":
		n, _ := strconv.Atoi(suffix)
		if n < 1 {
			n = 1
		}
		return int64(n)
	case "bool":
		return true
	case "blob":
		return []byte("seed-" + tbl + "-" + pk.Name + "-" + suffix)
	default:
		return "seed-" + tbl + "-" + pk.Name + "-" + suffix
	}
}

func seedValueFor(tblName string, col colInfo, suffix string, prev []tableInfo) any {
	switch col.Type {
	case "int":
		n, _ := strconv.Atoi(suffix)
		if n < 1 {
			n = 1
		}
		return int64(n)
	case "bool":
		return true
	case "json":
		return "{\"seed\":true}"
	case "timestamp":
		return "2026-01-01T00:00:00Z"
	case "blob":
		return []byte("seed-" + suffix)
	default:
		if col.RefTable != "" {
			if col.RefTable == tblName {
				return nil
			}
			for _, p := range prev {
				if p.Name == col.RefTable {
					for _, pc := range p.Columns {
						if pc.PrimaryKey {
							return seedPKValue(p.Name, pc, "1")
						}
					}
				}
			}
		}
		return "seed-" + tblName + "-" + col.Name + "-" + suffix
	}
}

func seedPrevTables(t *testing.T, db *sql.DB, meta metaInfo) {
	t.Helper()
	for _, tbl := range meta.PrevTables {
		rows := 1
		if tbl.Name == meta.PrimaryTable && len(meta.CustomOps) > 0 {
			rows = 2
		}
		for r := 1; r <= rows; r++ {
			suffix := fmt.Sprintf("%d", r)
			cols := make([]string, len(tbl.Columns))
			phs := make([]string, len(tbl.Columns))
			vals := make([]any, len(tbl.Columns))
			for i, c := range tbl.Columns {
				cols[i] = quoteIdent(c.Name)
				phs[i] = fmt.Sprintf("$%d", i+1)
				vals[i] = seedValueFor(tbl.Name, c, suffix, meta.PrevTables)
			}
			stmt := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", quoteIdent(tbl.Name), strings.Join(cols, ", "), strings.Join(phs, ", "))
			if _, err := db.Exec(stmt, vals...); err != nil {
				t.Fatalf("seed table %s row %s: %v", tbl.Name, suffix, err)
			}
		}
	}
}

type countingConnector struct {
	inner   driver.Connector
	counter *atomic.Int64
}

func (c *countingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &countingConn{Conn: conn, counter: c.counter}, nil
}

func (c *countingConnector) Driver() driver.Driver { return c.inner.Driver() }

type countingConn struct {
	driver.Conn
	counter *atomic.Int64
}

// countingTx wraps a driver.Tx so Commit and Rollback count as round trips
// too: a BeginTx + SELECT + Commit wrapper performs 3 round trips, not 1.
type countingTx struct {
	driver.Tx
	counter *atomic.Int64
}

func (t *countingTx) Commit() error {
	t.counter.Add(1)
	return t.Tx.Commit()
}

func (t *countingTx) Rollback() error {
	t.counter.Add(1)
	return t.Tx.Rollback()
}

func (c *countingConn) Begin() (driver.Tx, error) {
	c.counter.Add(1)
	tx, err := c.Conn.Begin()
	if err != nil {
		return nil, err
	}
	return &countingTx{Tx: tx, counter: c.counter}, nil
}

func (c *countingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.counter.Add(1)
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		tx, err := bt.BeginTx(ctx, opts)
		if err != nil {
			return nil, err
		}
		return &countingTx{Tx: tx, counter: c.counter}, nil
	}
	tx, err := c.Conn.Begin()
	if err != nil {
		return nil, err
	}
	return &countingTx{Tx: tx, counter: c.counter}, nil
}

func (c *countingConn) Prepare(query string) (driver.Stmt, error) {
	c.counter.Add(1)
	return c.Conn.Prepare(query)
}

func (c *countingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	c.counter.Add(1)
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return pc.PrepareContext(ctx, query)
	}
	return c.Conn.Prepare(query)
}

func (c *countingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.counter.Add(1)
	if ex, ok := c.Conn.(driver.ExecerContext); ok {
		return ex.ExecContext(ctx, query, args)
	}
	stmt, err := c.Conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	return stmt.Exec(argsToValues(args))
}

func (c *countingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.counter.Add(1)
	if qc, ok := c.Conn.(driver.QueryerContext); ok {
		return qc.QueryContext(ctx, query, args)
	}
	stmt, err := c.Conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	return stmt.Query(argsToValues(args))
}

func argsToValues(args []driver.NamedValue) []driver.Value {
	out := make([]driver.Value, len(args))
	for i, a := range args {
		out[i] = a.Value
	}
	return out
}

func openCountingDB(t *testing.T, dsn string, counter *atomic.Int64) *sql.DB {
	t.Helper()
	drv := stdlib.GetDefaultDriver()
	oc, ok := drv.(interface {
		OpenConnector(string) (driver.Connector, error)
	})
	if !ok {
		t.Fatalf("pgx stdlib driver does not expose OpenConnector")
	}
	inner, err := oc.OpenConnector(dsn)
	if err != nil {
		t.Fatalf("open counting connector: %v", err)
	}
	db := sql.OpenDB(&countingConnector{inner: inner, counter: counter})
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Ping(); err != nil {
		t.Fatalf("ping counting db: %v", err)
	}
	return db
}

func TestMigrationReplay(t *testing.T) {
	meta := loadMeta(t)
	db, _ := openPostgres(t, 4)
	applyMigrationList(t, db, meta.Migrations)
	requireColumns(t, db, meta.Tables)

	if meta.HasExisting {
		db2, _ := openPostgres(t, 4)
		applyMigrationList(t, db2, meta.ExistingMigrations)
		if len(meta.SeedStatements) > 0 {
			for _, stmt := range meta.SeedStatements {
				if _, err := db2.Exec(stmt); err != nil {
					t.Fatalf("exec SeedSQL: %v", err)
				}
			}
		} else {
			seedPrevTables(t, db2, meta)
		}
__V1_TRANSFER__
		if meta.ExistingCount < len(meta.Migrations) {
			applyMigrationList(t, db2, meta.Migrations[meta.ExistingCount:])
		}
		requireColumns(t, db2, meta.Tables)
		for _, tbl := range meta.PrevTables {
			var count int
			if err := db2.QueryRow("SELECT COUNT(*) FROM " + quoteIdent(tbl.Name)).Scan(&count); err != nil {
				t.Fatalf("count seeded rows in %s after Day-2 migration: %v", tbl.Name, err)
			}
			if count < 1 {
				t.Fatalf("seeded row lost in table %s after Day-2 migration", tbl.Name)
			}
		}
	}
}

__SAMPLES__
__GOLDEN__
__ROLLBACK__
__SQLSTATE__
__SINGLE__
__CONCURRENT_DOUBLE__
__BIDIRECTIONAL__
`

func renderVerifyTest(meta verifyMeta) ([]byte, error) {
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return nil, err
	}
	_, hasPrimary := findTableMeta(meta, meta.PrimaryTable)
	out := verifyTestTemplate
	out = strings.ReplaceAll(out, "__META_JSON__", fmt.Sprintf("%q", string(metaJSON)))
	out = strings.ReplaceAll(out, "__V1_TRANSFER__", genV1Transfer(meta))
	if hasPrimary {
		out = strings.ReplaceAll(out, "__SAMPLES__", genSamples(meta))
		out = strings.ReplaceAll(out, "__GOLDEN__", genGolden(meta))
		out = strings.ReplaceAll(out, "__ROLLBACK__", genRollbackReal(meta))
		out = strings.ReplaceAll(out, "__CONCURRENT_DOUBLE__", genConcurrentDoubleSpend(meta))
	} else {
		out = strings.ReplaceAll(out, "__SAMPLES__", "")
		out = strings.ReplaceAll(out, "__GOLDEN__", "")
		out = strings.ReplaceAll(out, "__ROLLBACK__", "")
		out = strings.ReplaceAll(out, "__CONCURRENT_DOUBLE__", "")
	}
	out = strings.ReplaceAll(out, "__SQLSTATE__", genSQLState(meta))
	out = strings.ReplaceAll(out, "__SINGLE__", genSingleRoundTrip(meta))
	out = strings.ReplaceAll(out, "__BIDIRECTIONAL__", genBidirectional(meta))
	return []byte(out), nil
}

func genRollbackReal(meta verifyMeta) string {
	primary, _ := findTableMeta(meta, meta.PrimaryTable)
	var b strings.Builder
	b.WriteString("func TestRollbackAtomicity(t *testing.T) {\n")
	b.WriteString("\tdb, _ := openPostgres(t, 4)\n")
	b.WriteString("\tmeta := loadMeta(t)\n")
	b.WriteString("\tapplyMigrationList(t, db, meta.Migrations)\n")
	b.WriteString("\ts := storepkg.NewStore(db)\n")
	b.WriteString("\tctx := context.Background()\n")
	b.WriteString("\tfailFn := \"CREATE OR REPLACE FUNCTION norm_fail_fn() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'norm injected failure'; END; $$ LANGUAGE plpgsql\"\n")
	b.WriteString("\tif _, err := db.Exec(failFn); err != nil {\n\t\tt.Fatalf(\"create norm_fail_fn: %v\", err)\n\t}\n")
	countPrimary := fmt.Sprintf("SELECT COUNT(*) FROM %s", quoteIdent(primary.Name))
	if meta.SecondaryTable != "" {
		secTrig := fmt.Sprintf("CREATE TRIGGER norm_fail_trigger BEFORE INSERT ON %s FOR EACH ROW EXECUTE FUNCTION norm_fail_fn()", quoteIdent(meta.SecondaryTable))
		primTrig := fmt.Sprintf("CREATE TRIGGER norm_fail_trigger_primary BEFORE INSERT ON %s FOR EACH ROW EXECUTE FUNCTION norm_fail_fn()", quoteIdent(primary.Name))
		dropSec := fmt.Sprintf("DROP TRIGGER IF EXISTS norm_fail_trigger ON %s", quoteIdent(meta.SecondaryTable))
		fmt.Fprintf(&b, "\tif _, err := db.Exec(%q); err != nil {\n\t\tt.Fatalf(\"create secondary failure trigger: %%v\", err)\n\t}\n", secTrig)
		fmt.Fprintf(&b, "\tvar beforeCount int\n\tif err := db.QueryRow(%q).Scan(&beforeCount); err != nil {\n\t\tt.Fatalf(\"count before: %%v\", err)\n\t}\n", countPrimary)
		fmt.Fprintf(&b, "\terr := s.Insert%s(ctx, sample%sRow(\"rb-1\", 1))\n", primary.StructName, primary.StructName)
		b.WriteString("\tif err != nil {\n")
		fmt.Fprintf(&b, "\t\tvar afterCount int\n\t\tif err := db.QueryRow(%q).Scan(&afterCount); err != nil {\n\t\t\tt.Fatalf(\"count after: %%v\", err)\n\t\t}\n", countPrimary)
		fmt.Fprintf(&b, "\t\tif afterCount != beforeCount {\n\t\t\tt.Fatalf(\"rollback atomicity violated: %s count went from %%d to %%d after failed insert\", beforeCount, afterCount)\n\t\t}\n", primary.Name)
		b.WriteString("\t\treturn\n\t}\n")
		fmt.Fprintf(&b, "\tif _, err := db.Exec(%q); err != nil {\n\t\tt.Fatalf(\"drop secondary trigger: %%v\", err)\n\t}\n", dropSec)
		fmt.Fprintf(&b, "\tif _, err := db.Exec(%q); err != nil {\n\t\tt.Fatalf(\"create primary failure trigger: %%v\", err)\n\t}\n", primTrig)
		fmt.Fprintf(&b, "\tif err := db.QueryRow(%q).Scan(&beforeCount); err != nil {\n\t\tt.Fatalf(\"count before primary fallback: %%v\", err)\n\t}\n", countPrimary)
		fmt.Fprintf(&b, "\tif err := s.Insert%s(ctx, sample%sRow(\"rb-2\", 2)); err == nil {\n\t\tt.Fatalf(\"expected Insert%s to fail when norm_fail_trigger_primary fires\")\n\t}\n", primary.StructName, primary.StructName, primary.StructName)
		fmt.Fprintf(&b, "\tvar afterCount int\n\tif err := db.QueryRow(%q).Scan(&afterCount); err != nil {\n\t\tt.Fatalf(\"count after primary fallback: %%v\", err)\n\t}\n", countPrimary)
		fmt.Fprintf(&b, "\tif afterCount != beforeCount {\n\t\tt.Fatalf(\"rollback atomicity violated: %s count went from %%d to %%d after failed insert\", beforeCount, afterCount)\n\t}\n", primary.Name)
	} else {
		primTrig := fmt.Sprintf("CREATE TRIGGER norm_fail_trigger BEFORE INSERT ON %s FOR EACH ROW EXECUTE FUNCTION norm_fail_fn()", quoteIdent(primary.Name))
		fmt.Fprintf(&b, "\tif _, err := db.Exec(%q); err != nil {\n\t\tt.Fatalf(\"create failure trigger: %%v\", err)\n\t}\n", primTrig)
		fmt.Fprintf(&b, "\tvar beforeCount int\n\tif err := db.QueryRow(%q).Scan(&beforeCount); err != nil {\n\t\tt.Fatalf(\"count before: %%v\", err)\n\t}\n", countPrimary)
		fmt.Fprintf(&b, "\tif err := s.Insert%s(ctx, sample%sRow(\"rb-1\", 1)); err == nil {\n\t\tt.Fatalf(\"expected Insert%s to fail when norm_fail_trigger fires\")\n\t}\n", primary.StructName, primary.StructName, primary.StructName)
		fmt.Fprintf(&b, "\tvar afterCount int\n\tif err := db.QueryRow(%q).Scan(&afterCount); err != nil {\n\t\tt.Fatalf(\"count after: %%v\", err)\n\t}\n", countPrimary)
		fmt.Fprintf(&b, "\tif afterCount != beforeCount {\n\t\tt.Fatalf(\"rollback atomicity violated: %s count went from %%d to %%d after failed insert\", beforeCount, afterCount)\n\t}\n", primary.Name)
	}
	b.WriteString("}\n\n")
	return b.String()
}
