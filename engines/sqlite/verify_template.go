package sqlite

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
	"runtime/debug"
	"sort"
	"strconv"
	"strings"

	"github.com/smashweaver/norm/norm"
)

type verifyMeta struct {
	Module       string
	StorePackage string
	PrimaryTable string
	// SecondaryTable is a child table (if any) used to inject a failure trigger
	// so TestRollbackAtomicity catches partial multi-table writes without a tx.
	SecondaryTable string
	Tables         []verifyTableMeta
	PrevTables     []verifyTableMeta
	HasExisting    bool
	SeedSQL        string
}

type verifyTableMeta struct {
	Name       string
	StructName string
	PluralName string
	PKCol      string
	PKType     string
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

func buildVerifyMeta(req norm.VerifyRequest, pkgName string) verifyMeta {
	order, err := norm.TopoSort(req.Spec.Tables)
	if err != nil {
		order = norm.SortedTableNames(req.Spec)
	}

	tables := make([]verifyTableMeta, 0, len(order))
	for _, tName := range order {
		tbl := req.Spec.Tables[tName]
		colNames := norm.SortedColumnNames(tbl)
		pkCol := findSinglePK(tbl, colNames)
		pkType := ""
		if pkCol != "" {
			pkType = tbl.Columns[pkCol].Type
		}
		cols := make([]verifyColMeta, 0, len(colNames))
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
			cols = append(cols, cm)
		}
		tables = append(tables, verifyTableMeta{
			Name:       tName,
			StructName: singularize(toPascal(tName)),
			PluralName: toPascal(tName),
			PKCol:      pkCol,
			PKType:     pkType,
			Columns:    cols,
		})
	}

	primary := ""
	secondary := ""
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
		prevTables = make([]verifyTableMeta, 0, len(prevOrder))
		for _, tName := range prevOrder {
			tbl := req.PrevLock.Tables[tName]
			colNames := norm.SortedColumnNames(tbl)
			cols := make([]verifyColMeta, 0, len(colNames))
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
				cols = append(cols, cm)
			}
			prevTables = append(prevTables, verifyTableMeta{
				Name:    tName,
				Columns: cols,
			})
		}
	}

	return verifyMeta{
		Module:         req.Module,
		StorePackage:   pkgName,
		PrimaryTable:   primary,
		SecondaryTable: secondary,
		Tables:         tables,
		PrevTables:     prevTables,
		HasExisting:    len(req.Artifacts.ExistingMigrations) > 0,
		SeedSQL:        req.Artifacts.SeedSQL,
	}
}

func parsePackageName(src []byte) string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "store.go", src, parser.PackageClauseOnly)
	if err != nil || f.Name == nil || f.Name.Name == "" {
		return "store"
	}
	return f.Name.Name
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

func findLocalSQLiteDriver(ctx context.Context) (version string, dir string, err error) {
	envCmd := exec.CommandContext(ctx, "go", "env", "GOMODCACHE")
	envOut, eErr := envCmd.Output()
	if eErr != nil {
		return "", "", fmt.Errorf("locate GOMODCACHE: %w", eErr)
	}
	modCache := strings.TrimSpace(string(envOut))

	// First inspect the compiled module's BuildInfo for the exact go.sum-pinned version.
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range info.Deps {
			if dep.Path == "github.com/mattn/go-sqlite3" {
				ver := dep.Version
				if dep.Replace != nil {
					if dep.Replace.Version == "" && dep.Replace.Path != "" {
						return ver, dep.Replace.Path, nil
					}
					if dep.Replace.Version != "" {
						ver = dep.Replace.Version
					}
				}
				candidate := filepath.Join(modCache, "github.com", "mattn", "go-sqlite3@"+ver)
				if fi, statErr := os.Stat(candidate); statErr == nil && fi.IsDir() {
					return ver, candidate, nil
				}
			}
		}
	}

	// Fallback: glob GOMODCACHE and pick the highest integer semver.
	matches, gErr := filepath.Glob(filepath.Join(modCache, "github.com", "mattn", "go-sqlite3@*"))
	if gErr != nil || len(matches) == 0 {
		return "", "", fmt.Errorf("github.com/mattn/go-sqlite3 not found in GOMODCACHE %s", modCache)
	}
	sort.Slice(matches, func(i, j int) bool {
		vi := strings.TrimPrefix(filepath.Base(matches[i]), "go-sqlite3@")
		vj := strings.TrimPrefix(filepath.Base(matches[j]), "go-sqlite3@")
		return compareSemver(vi, vj) < 0
	})
	chosen := matches[len(matches)-1]
	ver := strings.TrimPrefix(filepath.Base(chosen), "go-sqlite3@")
	return ver, chosen, nil
}

func verifyInSandbox(ctx context.Context, req norm.VerifyRequest) (norm.VerifyResult, error) {
	if err := norm.ValidateGeneratedGo(req.Artifacts.StoreGo); err != nil {
		return norm.VerifyResult{
			Passed:  false,
			Stderr:  err.Error(),
			Summary: "AST validation failed before sandbox execution",
		}, nil
	}

	sqliteVer, sqliteDir, err := findLocalSQLiteDriver(ctx)
	if err != nil {
		return norm.VerifyResult{}, err
	}

	tmpDir, err := os.MkdirTemp("", "norm-sqlite-verify-*")
	if err != nil {
		return norm.VerifyResult{}, fmt.Errorf("create temp sandbox dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	// Stage go.mod with local replace so verification runs 100% offline.
	goMod := fmt.Sprintf("module verifyapp\n\ngo 1.27\n\nrequire github.com/mattn/go-sqlite3 %s\n\nreplace github.com/mattn/go-sqlite3 => %s\n",
		sqliteVer, sqliteDir)
	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		return norm.VerifyResult{}, err
	}

	// Stage candidate store.go verbatim.
	pkgName := parsePackageName(req.Artifacts.StoreGo)
	storeDir := filepath.Join(tmpDir, "store")
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		return norm.VerifyResult{}, err
	}
	if err := os.WriteFile(filepath.Join(storeDir, "store.go"), req.Artifacts.StoreGo, 0o644); err != nil {
		return norm.VerifyResult{}, err
	}

	// Stage all migrations.
	migDir := filepath.Join(tmpDir, "migrations")
	if err := os.MkdirAll(migDir, 0o755); err != nil {
		return norm.VerifyResult{}, err
	}
	for _, m := range req.Artifacts.Migrations {
		if err := os.WriteFile(filepath.Join(migDir, m.Name), m.Content, 0o644); err != nil {
			return norm.VerifyResult{}, err
		}
	}

	// Stage existing migrations (for Day-2 seeded replay).
	if len(req.Artifacts.ExistingMigrations) > 0 {
		existDir := filepath.Join(tmpDir, "existing_migrations")
		if err := os.MkdirAll(existDir, 0o755); err != nil {
			return norm.VerifyResult{}, err
		}
		for _, m := range req.Artifacts.ExistingMigrations {
			if err := os.WriteFile(filepath.Join(existDir, m.Name), m.Content, 0o644); err != nil {
				return norm.VerifyResult{}, err
			}
		}
	}

	// Render verify_test.go.
	meta := buildVerifyMeta(req, pkgName)
	testSrc, err := renderVerifyTest(meta)
	if err != nil {
		return norm.VerifyResult{}, err
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "verify_test.go"), testSrc, 0o644); err != nil {
		return norm.VerifyResult{}, err
	}

	// Run real go test -v -race -count=1 ./... offline.
	cmd := exec.CommandContext(ctx, "go", "test", "-v", "-race", "-count=1", "./...")
	cmd.Dir = tmpDir
	cmd.Env = append(os.Environ(), "GOPROXY=off", "CGO_ENABLED=1")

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
			Summary: fmt.Sprintf("sqlite sandbox verification failed: %v", runErr),
		}, nil
	}

	return norm.VerifyResult{
		Passed:  true,
		Stdout:  stdout.String(),
		Stderr:  stderr.String(),
		Summary: "sqlite sandbox verification passed (migrations, golden, rollback, canceled-ctx, concurrent -race)",
	}, nil
}

func renderVerifyTest(meta verifyMeta) ([]byte, error) {
	metaJSON, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return nil, err
	}

	var primary verifyTableMeta
	for _, t := range meta.Tables {
		if t.Name == meta.PrimaryTable {
			primary = t
			break
		}
	}

	var b bytes.Buffer
	fmt.Fprintf(&b, `package verifyapp

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"
	storepkg "verifyapp/store"
)

const rawVerifyMeta = %q

type metaInfo struct {
	Module         string      `+"`json:\"Module\"`"+`
	StorePackage   string      `+"`json:\"StorePackage\"`"+`
	PrimaryTable   string      `+"`json:\"PrimaryTable\"`"+`
	SecondaryTable string      `+"`json:\"SecondaryTable\"`"+`
	Tables         []tableInfo `+"`json:\"Tables\"`"+`
	PrevTables     []tableInfo `+"`json:\"PrevTables\"`"+`
	HasExisting    bool        `+"`json:\"HasExisting\"`"+`
	SeedSQL        string      `+"`json:\"SeedSQL\"`"+`
}

type tableInfo struct {
	Name       string    `+"`json:\"Name\"`"+`
	StructName string    `+"`json:\"StructName\"`"+`
	PluralName string    `+"`json:\"PluralName\"`"+`
	PKCol      string    `+"`json:\"PKCol\"`"+`
	PKType     string    `+"`json:\"PKType\"`"+`
	Columns    []colInfo `+"`json:\"Columns\"`"+`
}

type colInfo struct {
	Name       string `+"`json:\"Name\"`"+`
	Field      string `+"`json:\"Field\"`"+`
	Type       string `+"`json:\"Type\"`"+`
	PrimaryKey bool   `+"`json:\"PrimaryKey\"`"+`
	NotNull    bool   `+"`json:\"NotNull\"`"+`
	Unique     bool   `+"`json:\"Unique\"`"+`
	RefTable   string `+"`json:\"RefTable\"`"+`
	RefCol     string `+"`json:\"RefCol\"`"+`
}

func loadMeta(t *testing.T) metaInfo {
	t.Helper()
	var m metaInfo
	if err := json.Unmarshal([]byte(rawVerifyMeta), &m); err != nil {
		t.Fatalf("unmarshal verify meta: %%v", err)
	}
	return m
}

func quoteIdent(s string) string {
	return "\"" + strings.ReplaceAll(s, "\"", "\"\"") + "\""
}

func splitSQL(sql string) ([]string, error) {
	var stmts []string
	var buf strings.Builder
	beginDepth := 0
	caseDepth := 0
	flush := func() {
		s := strings.TrimSpace(buf.String())
		buf.Reset()
		if s != "" {
			stmts = append(stmts, s)
		}
	}
	n := len(sql)
	for i := 0; i < n; {
		ch := sql[i]
		if ch == '-' && i+1 < n && sql[i+1] == '-' {
			i += 2
			for i < n && sql[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '/' && i+1 < n && sql[i+1] == '*' {
			i += 2
			closed := false
			for i+1 < n {
				if sql[i] == '*' && sql[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated block comment")
			}
			if buf.Len() > 0 {
				buf.WriteByte(' ')
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			q := ch
			buf.WriteByte(ch)
			i++
			closed := false
			for i < n {
				c := sql[i]
				buf.WriteByte(c)
				i++
				if c == q {
					if i < n && sql[i] == q {
						buf.WriteByte(sql[i])
						i++
						continue
					}
					closed = true
					break
				}
			}
			if !closed {
				return nil, fmt.Errorf("unterminated quote")
			}
			continue
		}
		if ch == ';' && beginDepth == 0 {
			flush()
			i++
			continue
		}
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_' {
			start := i
			i++
			for i < n && ((sql[i] >= 'a' && sql[i] <= 'z') || (sql[i] >= 'A' && sql[i] <= 'Z') || (sql[i] >= '0' && sql[i] <= '9') || sql[i] == '_') {
				i++
			}
			word := sql[start:i]
			buf.WriteString(word)
			if start == 0 || sql[start-1] != '.' {
				switch strings.ToUpper(word) {
				case "BEGIN":
					j := i
					for j < n {
						c := sql[j]
						if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
							j++
							continue
						}
						if c == '-' && j+1 < n && sql[j+1] == '-' {
							j += 2
							for j < n && sql[j] != '\n' {
								j++
							}
							continue
						}
						if c == '/' && j+1 < n && sql[j+1] == '*' {
							j += 2
							for j+1 < n {
								if sql[j] == '*' && sql[j+1] == '/' {
									j += 2
									break
								}
								j++
							}
							continue
						}
						break
					}
					standalone := j >= n || sql[j] == ';'
					if !standalone {
						ks := j
						for j < n && ((sql[j] >= 'a' && sql[j] <= 'z') || (sql[j] >= 'A' && sql[j] <= 'Z') || sql[j] == '_') {
							j++
						}
						switch strings.ToUpper(sql[ks:j]) {
						case "DEFERRED", "IMMEDIATE", "EXCLUSIVE", "TRANSACTION":
							standalone = true
						}
					}
					if !standalone {
						beginDepth++
					}
				case "CASE":
					if beginDepth > 0 {
						caseDepth++
					}
				case "END":
					if beginDepth > 0 {
						if caseDepth > 0 {
							caseDepth--
						} else {
							beginDepth--
						}
					}
				}
			}
			continue
		}
		buf.WriteByte(ch)
		i++
	}
	if beginDepth > 0 {
		return nil, fmt.Errorf("unterminated BEGIN ... END block")
	}
	flush()
	return stmts, nil
}

// openTempWAL opens a real temp-file SQLite WAL database with per-connection
// pragmas applied via DSN query parameters (and NO ?_txlock=immediate crutch).
func openTempWAL(t *testing.T, maxConns int) *sql.DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	dsn := fmt.Sprintf("file:%%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", filepath.ToSlash(dbPath))
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %%v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(maxConns)
	return db
}

func applyMigrationsDir(t *testing.T, db *sql.DB, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %%s: %%v", dir, err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read migration %%s: %%v", name, err)
		}
		stmts, err := splitSQL(string(data))
		if err != nil {
			t.Fatalf("split migration %%s: %%v", name, err)
		}
		for _, stmt := range stmts {
			if _, err := db.Exec(stmt); err != nil {
				t.Fatalf("exec migration %%s (%%s): %%v", name, stmt, err)
			}
		}
	}
}

func seedRowValue(tblName string, col colInfo, suffix string) any {
	switch col.Type {
	case "int":
		return int64(1)
	case "bool":
		return int64(1)
	case "json":
		return "{\"seed\":true}"
	case "timestamp":
		return "2026-01-01T00:00:00Z"
	case "blob":
		return []byte("seed")
	default:
		if col.RefTable != "" {
			return "seed-" + col.RefTable + "-" + col.RefCol + "-" + suffix
		}
		return "seed-" + tblName + "-" + col.Name + "-" + suffix
	}
}

func TestMigrationReplay(t *testing.T) {
	meta := loadMeta(t)

	// 1. Replay all migrations from empty database.
	db := openTempWAL(t, 4)
	applyMigrationsDir(t, db, "migrations")
	for _, tbl := range meta.Tables {
		var found string
		err := db.QueryRow("SELECT name FROM sqlite_master WHERE type='table' AND name=?", tbl.Name).Scan(&found)
		if err != nil {
			t.Fatalf("table %%q missing after migration replay: %%v", tbl.Name, err)
		}
		rows, err := db.Query("PRAGMA table_info(" + quoteIdent(tbl.Name) + ")")
		if err != nil {
			t.Fatalf("PRAGMA table_info(%%s): %%v", tbl.Name, err)
		}
		present := make(map[string]bool)
		for rows.Next() {
			var cid int
			var name, ctype string
			var notnull, pk int
			var dflt sql.NullString
			if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
				_ = rows.Close()
				t.Fatalf("scan table_info: %%v", err)
			}
			present[name] = true
		}
		_ = rows.Close()
		for _, col := range tbl.Columns {
			if !present[col.Name] {
				t.Fatalf("column %%s.%%s missing after migration replay", tbl.Name, col.Name)
			}
		}
	}

	// 2. Day-2 seeded replay from existing_migrations -> apply new migrations -> verify preservation.
	if meta.HasExisting {
		db2 := openTempWAL(t, 4)
		applyMigrationsDir(t, db2, "existing_migrations")

		if strings.TrimSpace(meta.SeedSQL) != "" {
			stmts, err := splitSQL(meta.SeedSQL)
			if err != nil {
				t.Fatalf("split SeedSQL: %%v", err)
			}
			for _, stmt := range stmts {
				if _, err := db2.Exec(stmt); err != nil {
					t.Fatalf("exec SeedSQL: %%v", err)
				}
			}
		} else {
			for _, tbl := range meta.PrevTables {
				cols := make([]string, len(tbl.Columns))
				phs := make([]string, len(tbl.Columns))
				vals := make([]any, len(tbl.Columns))
				for i, c := range tbl.Columns {
					cols[i] = quoteIdent(c.Name)
					phs[i] = "?"
					if c.PrimaryKey && c.Type == "text" {
						vals[i] = "seed-" + tbl.Name + "-" + c.Name + "-1"
					} else {
						vals[i] = seedRowValue(tbl.Name, c, "1")
					}
				}
				stmt := fmt.Sprintf("INSERT INTO %%s (%%s) VALUES (%%s)",
					quoteIdent(tbl.Name), strings.Join(cols, ", "), strings.Join(phs, ", "))
				if _, err := db2.Exec(stmt, vals...); err != nil {
					t.Fatalf("seed table %%s: %%v", tbl.Name, err)
				}
			}
		}

		// Apply only new migrations not in existing_migrations.
		existingEntries, _ := os.ReadDir("existing_migrations")
		seen := make(map[string]bool, len(existingEntries))
		for _, e := range existingEntries {
			seen[e.Name()] = true
		}
		allEntries, _ := os.ReadDir("migrations")
		var newNames []string
		for _, e := range allEntries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") && !seen[e.Name()] {
				newNames = append(newNames, e.Name())
			}
		}
		sort.Strings(newNames)
		for _, name := range newNames {
			data, err := os.ReadFile(filepath.Join("migrations", name))
			if err != nil {
				t.Fatalf("read new migration %%s: %%v", name, err)
			}
			stmts, err := splitSQL(string(data))
			if err != nil {
				t.Fatalf("split new migration %%s: %%v", name, err)
			}
			for _, stmt := range stmts {
				if _, err := db2.Exec(stmt); err != nil {
					t.Fatalf("exec new migration %%s: %%v", name, err)
				}
			}
		}

		for _, tbl := range meta.PrevTables {
			var count int
			if err := db2.QueryRow("SELECT COUNT(*) FROM " + quoteIdent(tbl.Name)).Scan(&count); err != nil {
				t.Fatalf("count seeded rows in %%s after Day-2 migration: %%v", tbl.Name, err)
			}
			if count < 1 {
				t.Fatalf("seeded row lost in table %%s after Day-2 migration", tbl.Name)
			}
		}
	}
}
`, string(metaJSON))

	// Helper to build a primary struct literal expression for golden / rollback / canceled / concurrent tests.
	if primary.Name != "" {
		sampleExpr := buildSampleStructExpr(primary, "idVal", true)
		nilExpr := buildSampleStructExpr(primary, `"nil-row"`, false)
		pkArgExpr := `"g-1"`
		if primary.PKType == "int" {
			pkArgExpr = "int64(1)"
		} else if primary.PKType == "bool" {
			pkArgExpr = "true"
		} else if primary.PKType == "blob" {
			pkArgExpr = `[]byte("g-1")`
		}

		fmt.Fprintf(&b, `
func samplePrimaryRow(id string, seq int64) storepkg.%s {
	_ = id
	_ = seq
	idVal := id
	return %s
}

func TestGoldenHappyPath(t *testing.T) {
	meta := loadMeta(t)
	db := openTempWAL(t, 4)
	applyMigrationsDir(t, db, "migrations")
	s := storepkg.NewStore(db)
	ctx := context.Background()

	row := samplePrimaryRow("g-1", 1)
	if err := s.Insert%s(ctx, row); err != nil {
		t.Fatalf("Insert%s failed: %%v", err)
	}
`, primary.StructName, sampleExpr, primary.StructName, primary.StructName)

		// Storage class checks for JSON (must be 'text') and timestamp (must be UTC RFC3339 ending in 'Z').
		for _, col := range primary.Columns {
			if col.Type == "json" {
				q := fmt.Sprintf("SELECT typeof(%s) FROM %s", quoteIdent(col.Name), quoteIdent(primary.Name))
				fmt.Fprintf(&b, `
	{
		var typeofVal string
		if err := db.QueryRow(%q).Scan(&typeofVal); err != nil {
			t.Fatalf("typeof(%s.%s): %%v", err)
		}
		if typeofVal != "text" {
			t.Fatalf("column %s.%s stored with SQLite storage class %%q, want \"text\" (never write []byte into TEXT JSON column)", typeofVal)
		}
	}
`, q, primary.Name, col.Name, primary.Name, col.Name)
			}
			if col.Type == "timestamp" {
				q := fmt.Sprintf("SELECT %s FROM %s", quoteIdent(col.Name), quoteIdent(primary.Name))
				fmt.Fprintf(&b, `
	{
		var ts sql.NullString
		if err := db.QueryRow(%q).Scan(&ts); err != nil {
			t.Fatalf("read timestamp %s.%s: %%v", err)
		}
		if ts.Valid {
			if !strings.HasSuffix(ts.String, "Z") {
				t.Fatalf("column %s.%s timestamp %%q is not canonical UTC (must end with Z)", ts.String)
			}
			if _, err := time.Parse(time.RFC3339Nano, ts.String); err != nil {
				t.Fatalf("column %s.%s timestamp %%q is not valid RFC3339: %%v", ts.String, err)
			}
		}
	}
`, q, primary.Name, col.Name, primary.Name, col.Name, primary.Name, col.Name)
			}
		}

		// Keep time package referenced even when primary table has no timestamp columns.
		hasTimestamp := false
		for _, col := range primary.Columns {
			if col.Type == "timestamp" {
				hasTimestamp = true
				break
			}
		}
		if !hasTimestamp {
			fmt.Fprintf(&b, "\n\t_ = time.RFC3339Nano\n")
		}

		// Also verify nullable round-trip if primary table has any nullable columns.
		hasNullable := false
		for _, col := range primary.Columns {
			if !col.PrimaryKey && !col.NotNull {
				hasNullable = true
				break
			}
		}
		if hasNullable {
			fmt.Fprintf(&b, `
	nilRow := %s
	if err := s.Insert%s(ctx, nilRow); err != nil {
		t.Fatalf("Insert%s (nullable fields nil) failed: %%v", err)
	}
`, nilExpr, primary.StructName, primary.StructName)
		}

		if primary.PKCol != "" {
			fmt.Fprintf(&b, `
	if _, err := s.Get%sByID(ctx, %s); err != nil {
		t.Fatalf("Get%sByID failed: %%v", err)
	}
	listed, err := s.List%s(ctx)
	if err != nil {
		t.Fatalf("List%s failed: %%v", err)
	}
	if len(listed) < 1 {
		t.Fatalf("List%s returned 0 rows", )
	}
	_ = meta
}
`, primary.StructName, pkArgExpr, primary.StructName, primary.PluralName, primary.PluralName, primary.PluralName)
		} else {
			fmt.Fprintf(&b, `
	listed, err := s.List%s(ctx)
	if err != nil {
		t.Fatalf("List%s failed: %%v", err)
	}
	if len(listed) < 1 {
		t.Fatalf("List%s returned 0 rows")
	}
	_ = meta
}
`, primary.PluralName, primary.PluralName, primary.PluralName)
		}

		// TestRollbackAtomicity
		if meta.SecondaryTable != "" {
			secTrigSQL := fmt.Sprintf("CREATE TRIGGER norm_fail_trigger BEFORE INSERT ON %s BEGIN SELECT RAISE(ABORT, 'injected rollback failure'); END;", quoteIdent(meta.SecondaryTable))
			primTrigSQL := fmt.Sprintf("CREATE TRIGGER norm_fail_trigger_primary BEFORE INSERT ON %s BEGIN SELECT RAISE(ABORT, 'injected rollback failure'); END;", quoteIdent(primary.Name))
			countPrimarySQL := fmt.Sprintf("SELECT COUNT(*) FROM %s", quoteIdent(primary.Name))
			fmt.Fprintf(&b, `
func TestRollbackAtomicity(t *testing.T) {
	db := openTempWAL(t, 4)
	applyMigrationsDir(t, db, "migrations")
	s := storepkg.NewStore(db)
	ctx := context.Background()

	// Inject a real SQLite failure trigger on secondary table %q first to catch
	// partial multi-table writes performed without a transaction.
	if _, err := db.Exec(%q); err != nil {
		t.Fatalf("create secondary failure trigger: %%v", err)
	}

	var beforeCount int
	if err := db.QueryRow(%q).Scan(&beforeCount); err != nil {
		t.Fatalf("count before: %%v", err)
	}

	err := s.Insert%s(ctx, samplePrimaryRow("rb-1", 1))
	if err != nil {
		var afterCount int
		if err := db.QueryRow(%q).Scan(&afterCount); err != nil {
			t.Fatalf("count after: %%v", err)
		}
		if afterCount != beforeCount {
			t.Fatalf("rollback atomicity violated: %s count went from %%d to %%d after failed insert", beforeCount, afterCount)
		}
		return
	}

	// Single-table Insert%s did not touch secondary table %q; fall back to
	// verifying failure rollback on primary table %q directly.
	if _, err := db.Exec("DROP TRIGGER norm_fail_trigger"); err != nil {
		t.Fatalf("drop secondary trigger: %%v", err)
	}
	if _, err := db.Exec(%q); err != nil {
		t.Fatalf("create primary failure trigger: %%v", err)
	}
	if err := db.QueryRow(%q).Scan(&beforeCount); err != nil {
		t.Fatalf("count before primary fallback: %%v", err)
	}
	if err := s.Insert%s(ctx, samplePrimaryRow("rb-2", 2)); err == nil {
		t.Fatal("expected Insert%s to fail when norm_fail_trigger_primary fires")
	}
	var afterCount int
	if err := db.QueryRow(%q).Scan(&afterCount); err != nil {
		t.Fatalf("count after primary fallback: %%v", err)
	}
	if afterCount != beforeCount {
		t.Fatalf("rollback atomicity violated: %s count went from %%d to %%d after failed insert", beforeCount, afterCount)
	}
}
`, meta.SecondaryTable, secTrigSQL, countPrimarySQL, primary.StructName, countPrimarySQL, primary.Name, primary.StructName, meta.SecondaryTable, primary.Name, primTrigSQL, countPrimarySQL, primary.StructName, primary.StructName, countPrimarySQL, primary.Name)
		} else {
			failTrigSQL := fmt.Sprintf("CREATE TRIGGER norm_fail_trigger BEFORE INSERT ON %s BEGIN SELECT RAISE(ABORT, 'injected rollback failure'); END;", quoteIdent(primary.Name))
			countPrimarySQL := fmt.Sprintf("SELECT COUNT(*) FROM %s", quoteIdent(primary.Name))
			fmt.Fprintf(&b, `
func TestRollbackAtomicity(t *testing.T) {
	db := openTempWAL(t, 4)
	applyMigrationsDir(t, db, "migrations")
	s := storepkg.NewStore(db)
	ctx := context.Background()

	// Inject a real SQLite failure trigger on %q.
	if _, err := db.Exec(%q); err != nil {
		t.Fatalf("create failure trigger: %%v", err)
	}

	var beforeCount int
	if err := db.QueryRow(%q).Scan(&beforeCount); err != nil {
		t.Fatalf("count before: %%v", err)
	}

	err := s.Insert%s(ctx, samplePrimaryRow("rb-1", 1))
	if err == nil {
		t.Fatal("expected Insert%s to fail when norm_fail_trigger fires")
	}

	var afterCount int
	if err := db.QueryRow(%q).Scan(&afterCount); err != nil {
		t.Fatalf("count after: %%v", err)
	}
	if afterCount != beforeCount {
		t.Fatalf("rollback atomicity violated: %s count went from %%d to %%d after failed insert", beforeCount, afterCount)
	}
}
`, primary.Name, failTrigSQL, countPrimarySQL, primary.StructName, primary.StructName, countPrimarySQL, primary.Name)
		}

		// TestCanceledContextRollback
		cancelTrigSQL := fmt.Sprintf("CREATE TRIGGER norm_cancel_trigger BEFORE INSERT ON %s BEGIN SELECT norm_cancel_ctx(); SELECT RAISE(ABORT, 'canceled after tx start'); END;", quoteIdent(primary.Name))
		fmt.Fprintf(&b, `
var cancelTriggerSeq atomic.Int64

func TestCanceledContextRollback(t *testing.T) {
	var cancelMu sync.Mutex
	var activeCancel context.CancelFunc
	var rollbackCount atomic.Int64
	var triggerFired atomic.Bool

	drvName := fmt.Sprintf("sqlite3_norm_cancel_%%d", cancelTriggerSeq.Add(1))
	sql.Register(drvName, &sqlite3.SQLiteDriver{
		ConnectHook: func(conn *sqlite3.SQLiteConn) error {
			conn.RegisterRollbackHook(func() {
				rollbackCount.Add(1)
			})
			return conn.RegisterFunc("norm_cancel_ctx", func() int {
				triggerFired.Store(true)
				cancelMu.Lock()
				fn := activeCancel
				cancelMu.Unlock()
				if fn != nil {
					fn()
				}
				return 1
			}, false)
		},
	})

	dbPath := filepath.Join(t.TempDir(), "cancel.db")
	dsn := fmt.Sprintf("file:%%s?_busy_timeout=5000&_foreign_keys=on&_journal_mode=WAL", filepath.ToSlash(dbPath))
	db, err := sql.Open(drvName, dsn)
	if err != nil {
		t.Fatalf("sql.Open(%%s): %%v", drvName, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	// Force single pooled connection so a dangling open tx is immediately caught.
	db.SetMaxOpenConns(1)
	applyMigrationsDir(t, db, "migrations")

	// Cancel caller ctx INSIDE the active write transaction, then abort INSERT.
	if _, err := db.Exec(%q); err != nil {
		t.Fatalf("create cancel trigger: %%v", err)
	}

	s := storepkg.NewStore(db)
	ctx, cancel := context.WithCancel(context.Background())
	cancelMu.Lock()
	activeCancel = cancel
	cancelMu.Unlock()
	defer cancel()

	rollbackCount.Store(0)
	_ = s.Insert%s(ctx, samplePrimaryRow("cancel-1", 1))
	cancelMu.Lock()
	activeCancel = nil
	cancelMu.Unlock()

	if !triggerFired.Load() {
		t.Fatal("expected norm_cancel_trigger to fire during Insert%s")
	}
	if rollbackCount.Load() == 0 {
		t.Fatal("ROLLBACK never executed after caller context was canceled (must use context.WithoutCancel(ctx))")
	}

	// Verify deterministically that every SQL ROLLBACK in store/store.go uses
	// context.WithoutCancel(...) within the same enclosing function scope rather
	// than the caller's potentially canceled ctx.
	// (In go-sqlite3, passing a canceled ctx to ExecContext("ROLLBACK") races with
	// the ctx.Done() watcher goroutine and can leak an open write transaction.)
	fset := token.NewFileSet()
	astFile, pErr := parser.ParseFile(fset, "store/store.go", nil, 0)
	if pErr != nil {
		t.Fatalf("parse store/store.go for ROLLBACK context check: %%v", pErr)
	}
	for _, decl := range astFile.Decls {
		fnDecl, ok := decl.(*ast.FuncDecl)
		if !ok || fnDecl.Body == nil {
			continue
		}
		checkRollbackCallsInBlock(t, fset, fnDecl.Body, nil)
	}

	// Pooled connection must NOT carry a dangling open write transaction.
	checkConn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("re-acquire pooled connection: %%v", err)
	}
	defer checkConn.Close()
	if _, err := checkConn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("pooled connection leaked open transaction after canceled-context rollback: %%v", err)
	}
	_, _ = checkConn.ExecContext(context.Background(), "ROLLBACK")
}

func checkRollbackCallsInBlock(t *testing.T, fset *token.FileSet, block *ast.BlockStmt, outerSafe map[string]bool) {
	t.Helper()
	safe := make(map[string]bool, len(outerSafe))
	for k, v := range outerSafe {
		safe[k] = v
	}
	for _, stmt := range block.List {
		switch s := stmt.(type) {
		case *ast.AssignStmt:
			for _, rhs := range s.Rhs {
				ast.Inspect(rhs, func(n ast.Node) bool {
					if lit, ok := n.(*ast.FuncLit); ok && lit.Body != nil {
						checkRollbackCallsInBlock(t, fset, lit.Body, safe)
						return false
					}
					if call, ok := n.(*ast.CallExpr); ok {
						checkRollbackCallExpr(t, fset, call, safe)
					}
					return true
				})
			}
			if len(s.Lhs) == len(s.Rhs) {
				for i, lhs := range s.Lhs {
					if ident, ok := lhs.(*ast.Ident); ok {
						if isWithoutCancelExpr(s.Rhs[i]) {
							safe[ident.Name] = true
						} else {
							delete(safe, ident.Name)
						}
					}
				}
			}
		case *ast.BlockStmt:
			checkRollbackCallsInBlock(t, fset, s, safe)
		case *ast.IfStmt:
			if s.Body != nil {
				checkRollbackCallsInBlock(t, fset, s.Body, safe)
			}
			if elseBlock, ok := s.Else.(*ast.BlockStmt); ok {
				checkRollbackCallsInBlock(t, fset, elseBlock, safe)
			}
		case *ast.DeferStmt:
			if lit, ok := s.Call.Fun.(*ast.FuncLit); ok && lit.Body != nil {
				checkRollbackCallsInBlock(t, fset, lit.Body, safe)
			} else {
				checkRollbackCallExpr(t, fset, s.Call, safe)
			}
		default:
			ast.Inspect(stmt, func(n ast.Node) bool {
				if lit, ok := n.(*ast.FuncLit); ok && lit.Body != nil {
					checkRollbackCallsInBlock(t, fset, lit.Body, safe)
					return false
				}
				if call, ok := n.(*ast.CallExpr); ok {
					checkRollbackCallExpr(t, fset, call, safe)
				}
				return true
			})
		}
	}
}

func checkRollbackCallExpr(t *testing.T, fset *token.FileSet, call *ast.CallExpr, safe map[string]bool) {
	t.Helper()
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "ExecContext" || len(call.Args) < 2 {
		return
	}
	qLit, ok := call.Args[1].(*ast.BasicLit)
	if !ok || !strings.Contains(strings.ToUpper(qLit.Value), "ROLLBACK") {
		return
	}
	if isWithoutCancelExpr(call.Args[0]) {
		return
	}
	if ident, ok := call.Args[0].(*ast.Ident); ok && safe[ident.Name] {
		return
	}
	pos := fset.Position(call.Pos())
	t.Fatalf("ExecContext(\"ROLLBACK\") at store.go:%%d must use context.WithoutCancel(ctx), not caller ctx", pos.Line)
}

func isWithoutCancelExpr(expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "WithoutCancel" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "context"
}
`, cancelTrigSQL, primary.StructName, primary.StructName)

		// TestConcurrentDoubleSpend
		fmt.Fprintf(&b, `
func TestConcurrentDoubleSpend(t *testing.T) {
	db := openTempWAL(t, 4)
	applyMigrationsDir(t, db, "migrations")
	s := storepkg.NewStore(db)

	const workers = 20
	start := make(chan struct{})
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			<-start
			id := fmt.Sprintf("conc-%%d", idx)
			errs <- s.Insert%s(context.Background(), samplePrimaryRow(id, int64(idx)))
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent write failed (must serialize cleanly via BEGIN IMMEDIATE without database is locked): %%v", err)
		}
	}
}
`, primary.StructName)
	}

	return b.Bytes(), nil
}

func buildSampleStructExpr(tbl verifyTableMeta, idVar string, populateNullable bool) string {
	var parts []string
	for _, col := range tbl.Columns {
		required := col.PrimaryKey || col.NotNull
		if col.PrimaryKey {
			switch col.Type {
			case "int":
				parts = append(parts, fmt.Sprintf("%s: seq", col.Field))
			case "bool":
				parts = append(parts, fmt.Sprintf("%s: true", col.Field))
			case "blob":
				parts = append(parts, fmt.Sprintf("%s: []byte(%s)", col.Field, idVar))
			default:
				parts = append(parts, fmt.Sprintf("%s: %s", col.Field, idVar))
			}
			continue
		}
		if !required && !populateNullable {
			continue
		}
		// Leave nullable foreign-key columns nil so synthetic inserts never violate FK constraints.
		if !required && col.RefTable != "" {
			continue
		}
		switch col.Type {
		case "int":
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
		case "bool":
			if required {
				parts = append(parts, fmt.Sprintf("%s: true", col.Field))
			} else {
				parts = append(parts, fmt.Sprintf("%s: func() *bool { v := true; return &v }()", col.Field))
			}
		case "json":
			if required {
				if col.Unique {
					parts = append(parts, fmt.Sprintf(`%s: fmt.Sprintf("{\"id\":%%q}", %s)`, col.Field, idVar))
				} else {
					parts = append(parts, fmt.Sprintf(`%s: "{\"ok\":true}"`, col.Field))
				}
			} else {
				parts = append(parts, fmt.Sprintf(`%s: func() *string { v := "{\"ok\":true}"; return &v }()`, col.Field))
			}
		case "timestamp":
			if required {
				parts = append(parts, fmt.Sprintf(`%s: "2026-12-30T00:00:00Z"`, col.Field))
			} else {
				parts = append(parts, fmt.Sprintf(`%s: func() *string { v := "2026-12-30T00:00:00Z"; return &v }()`, col.Field))
			}
		case "blob":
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
