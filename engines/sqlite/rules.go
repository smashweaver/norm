package sqlite

import (
	"fmt"
	"strings"

	"github.com/smashweaver/norm/norm"
)

// dialectRules returns SQLite-specific lowering rules for build-time AI lowerers,
// including required Store constructor, Go structs, baseline CRUD method
// signatures, and any declared custom operations.
func dialectRules(spec norm.Spec) string {
	var b strings.Builder
	b.WriteString(`Target database dialect: SQLite 3 (WAL mode, foreign_keys=ON, busy_timeout=5000, SetMaxOpenConns(4)).

Mandatory Go store rules:
1. Imports MUST be Go standard library only (e.g. context, database/sql, errors, fmt, time).
   - Never import github.com/mattn/go-sqlite3, github.com/smashweaver/norm, "C", or any third-party package.
2. Never call panic(), log.Panic(), log.Panicf(), or log.Panicln(). Return errors cleanly.
3. Every write operation MUST acquire a single connection via s.db.Conn(ctx), run explicit "BEGIN IMMEDIATE",
   guard rollback with committed := false, and execute "ROLLBACK" using context.WithoutCancel(ctx).
   - Never use s.db.BeginTx(ctx, nil) (which emits BEGIN DEFERRED and fails with "database is locked" under concurrency).
   - Always pass the caller's ctx (NOT WithoutCancel) to "COMMIT".
4. SQLite storage classes:
   - text, json, and timestamp columns are stored as TEXT strings. Always pass Go string (never []byte).
   - timestamp values MUST be UTC RFC3339 ending with "Z" (e.g. time.Now().UTC().Format(time.RFC3339)).
   - bool columns are stored as INTEGER 0/1.
   - Nullable blob columns MUST scan directly into []byte (never sql.NullBytes).
   - Nullable text/json/timestamp columns scan via sql.NullString; nullable int/bool via sql.NullInt64.
5. Check every error, close sql.Rows with defer rows.Close(), and check rows.Err().
6. Output a single complete Go source file with package declaration matching the module store package.

Required Store constructor:
type Store struct { db *sql.DB }
func NewStore(db *sql.DB) *Store

Required Go structs and baseline CRUD method signatures:
`)
	for _, tableName := range norm.SortedTableNames(spec) {
		tbl := spec.Tables[tableName]
		structName := singularize(toPascal(tableName))
		pluralName := toPascal(tableName)
		colNames := norm.SortedColumnNames(tbl)

		fmt.Fprintf(&b, "type %s struct {\n", structName)
		for _, colName := range colNames {
			col := tbl.Columns[colName]
			fmt.Fprintf(&b, "\t%s %s // sql: %s", toPascal(colName), goFieldType(col), col.Type)
			flags := make([]string, 0, 4)
			if col.PrimaryKey {
				flags = append(flags, "primary_key")
			}
			if col.NotNull {
				flags = append(flags, "not_null")
			}
			if col.Unique {
				flags = append(flags, "unique")
			}
			if col.Check != "" {
				flags = append(flags, fmt.Sprintf("check(%s)", col.Check))
			}
			if col.References != nil {
				flags = append(flags, fmt.Sprintf("references(%s.%s)", col.References.Table, col.References.Column))
			}
			if len(flags) > 0 {
				fmt.Fprintf(&b, " [%s]", strings.Join(flags, ", "))
			}
			b.WriteByte('\n')
		}
		b.WriteString("}\n")
		fmt.Fprintf(&b, "- func (s *Store) Insert%s(ctx context.Context, row %s) error\n", structName, structName)
		fmt.Fprintf(&b, "- func (s *Store) List%s(ctx context.Context) ([]%s, error)\n", pluralName, structName)
		if pkCol := findSinglePK(tbl, colNames); pkCol != "" {
			pkType := goFieldType(tbl.Columns[pkCol])
			fmt.Fprintf(&b, "- func (s *Store) Get%sByID(ctx context.Context, id %s) (%s, error)\n", structName, pkType, structName)
			fmt.Fprintf(&b, "- func (s *Store) Update%s(ctx context.Context, row %s) error\n", structName, structName)
			fmt.Fprintf(&b, "- func (s *Store) Delete%s(ctx context.Context, id %s) error\n", structName, pkType)
		}
		b.WriteByte('\n')
	}

	opNames := norm.SortedOperationNames(spec)
	var customOps []string
	for _, opName := range opNames {
		op := spec.Operations[opName]
		if !op.Custom {
			continue
		}
		customOps = append(customOps, opName)
	}
	if len(customOps) > 0 {
		b.WriteString("Declared custom operations:\n")
		for _, opName := range customOps {
			op := spec.Operations[opName]
			fmt.Fprintf(&b, "- %s (%s)", opName, op.Kind)
			if len(op.Tables) > 0 {
				fmt.Fprintf(&b, " tables=[%s]", strings.Join(op.Tables, ", "))
			} else if op.Table != "" {
				fmt.Fprintf(&b, " table=%s", op.Table)
			}
			if op.Description != "" {
				fmt.Fprintf(&b, ": %s", op.Description)
			}
			b.WriteByte('\n')
			if len(op.Params) > 0 {
				params := make([]string, 0, len(op.Params))
				for _, p := range op.Params {
					params = append(params, fmt.Sprintf("%s %s (not_null=%t)", p.Name, p.Type, p.NotNull))
				}
				fmt.Fprintf(&b, "    params: %s\n", strings.Join(params, ", "))
			}
			if len(op.Returns) > 0 {
				rets := make([]string, 0, len(op.Returns))
				for _, r := range op.Returns {
					rets = append(rets, fmt.Sprintf("%s %s (not_null=%t)", r.Name, r.Type, r.NotNull))
				}
				fmt.Fprintf(&b, "    returns: %s\n", strings.Join(rets, ", "))
			}
		}
	}

	return b.String()
}
