// Package transfer implements deterministic, atomically-verified data
// transfers from SQLite into PostgreSQL.
package transfer

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/mattn/go-sqlite3"

	"github.com/smashweaver/norm/norm"
)

const (
	// defaultBatchSize is used when Options.BatchSize is not set.
	defaultBatchSize = 250
	// maxParams caps the total number of query parameters per INSERT batch,
	// safely below PostgreSQL's 65,535 parameter limit.
	maxParams = 65000
)

// Options configures a transfer from SQLite into PostgreSQL.
type Options struct {
	// Spec is the validated norm data contract.
	Spec norm.Spec
	// SQLitePath is the path to the source SQLite database file.
	SQLitePath string
	// PostgresDSN is the PostgreSQL connection string (URL or keyword/value).
	PostgresDSN string
	// BatchSize is the maximum rows per INSERT batch. Zero means defaultBatchSize.
	BatchSize int
}

// TableCount is the observed row count of a single table.
type TableCount struct {
	Table string
	Rows  int64
}

// Plan is the read-only plan DryRun returns: source row counts per table in
// topological order, without writing anything to PostgreSQL.
type Plan struct {
	Tables    []TableCount
	TotalRows int64
}

// Report is the transfer result: transferred row counts per table and
// whether mandatory parity verification passed inside the transaction.
type Report struct {
	Tables         []TableCount
	TotalRows      int64
	ParityVerified bool
}

// DryRun validates the contract and source SQLite file, checks every target
// PostgreSQL table is empty, counts source rows per table in topological
// order, and returns a Plan without writing a single row to PostgreSQL.
func DryRun(ctx context.Context, opts Options) (Plan, error) {
	if err := norm.ValidateSpec(opts.Spec); err != nil {
		return Plan{}, fmt.Errorf("validate spec: %w", err)
	}
	order, err := norm.TopoSort(opts.Spec.Tables)
	if err != nil {
		return Plan{}, fmt.Errorf("topological sort: %w", err)
	}

	uri, err := BuildSQLiteReadOnlyURI(opts.SQLitePath)
	if err != nil {
		return Plan{}, err
	}

	sqliteDB, pgDB, err := openDatabases(uri, opts.PostgresDSN)
	if err != nil {
		return Plan{}, err
	}
	defer sqliteDB.Close()
	defer pgDB.Close()
	sqliteDB.SetMaxOpenConns(1)

	if err := assertTargetsEmpty(ctx, pgDB, order); err != nil {
		return Plan{}, err
	}

	counts := make([]TableCount, 0, len(order))
	var total int64
	for _, tableName := range order {
		n, err := countSourceRows(ctx, sqliteDB, tableName)
		if err != nil {
			return Plan{}, fmt.Errorf("count source rows in %q: %w", tableName, err)
		}
		counts = append(counts, TableCount{Table: tableName, Rows: n})
		total += n
	}

	return Plan{Tables: counts, TotalRows: total}, nil
}

// Transfer atomically copies every table from the read-only SQLite source
// into PostgreSQL in foreign-key topological order inside one PostgreSQL
// transaction, runs mandatory in-transaction VerifyParity before committing,
// and rolls back on any failure.
func Transfer(ctx context.Context, opts Options) (Report, error) {
	if err := norm.ValidateSpec(opts.Spec); err != nil {
		return Report{}, fmt.Errorf("validate spec: %w", err)
	}
	order, err := norm.TopoSort(opts.Spec.Tables)
	if err != nil {
		return Report{}, fmt.Errorf("topological sort: %w", err)
	}

	uri, err := BuildSQLiteReadOnlyURI(opts.SQLitePath)
	if err != nil {
		return Report{}, err
	}

	sqliteDB, pgDB, err := openDatabases(uri, opts.PostgresDSN)
	if err != nil {
		return Report{}, err
	}
	defer sqliteDB.Close()
	defer pgDB.Close()
	sqliteDB.SetMaxOpenConns(1)

	tx, err := pgDB.BeginTx(ctx, nil)
	if err != nil {
		return Report{}, fmt.Errorf("begin postgres transaction: %w", err)
	}
	defer tx.Rollback()

	if err := assertTargetsEmpty(ctx, tx, order); err != nil {
		return Report{}, err
	}

	batchSize := opts.BatchSize
	if batchSize < 0 {
		return Report{}, fmt.Errorf("invalid batch size %d: must not be negative (zero means default %d)", batchSize, defaultBatchSize)
	}
	if batchSize == 0 {
		batchSize = defaultBatchSize
	}

	counts := make([]TableCount, 0, len(order))
	var total int64
	for _, tableName := range order {
		table := opts.Spec.Tables[tableName]
		cols := norm.SortedColumnNames(table)

		maxRows := maxParams / len(cols)
		if maxRows < 1 {
			maxRows = 1
		}
		maxRows = min(batchSize, maxRows)

		quoted := make([]string, len(cols))
		for i, c := range cols {
			quoted[i] = quoteIdent(c)
		}
		orderBy := pkOrderBy(table)
		query := fmt.Sprintf(`SELECT %s FROM %s %s`,
			strings.Join(quoted, ", "), quoteIdent(tableName), orderBy)

		rows, err := sqliteDB.QueryContext(ctx, query)
		if err != nil {
			return Report{}, fmt.Errorf("read source table %q: %w", tableName, err)
		}

		batch := make([][]any, 0, maxRows)
		batchNo := 0
		startRow := 0
		rowNo := 0
		for rows.Next() {
			rowNo++
			values, err := scanRowValues(rows, len(cols))
			if err != nil {
				rows.Close()
				return Report{}, fmt.Errorf("read source table %q row %d: %w", tableName, rowNo, err)
			}
			normalized, err := normalizeRow(table, cols, values)
			if err != nil {
				rows.Close()
				return Report{}, fmt.Errorf("normalize source table %q row %d: %w", tableName, rowNo, err)
			}
			batch = append(batch, normalized)

			if len(batch) == maxRows {
				if err := insertBatch(ctx, tx, tableName, table, cols, batch, batchNo, startRow, rowNo); err != nil {
					rows.Close()
					return Report{}, err
				}
				total += int64(len(batch))
				batch = batch[:0]
				batchNo++
				startRow = rowNo
			}
		}
		if err := rows.Close(); err != nil {
			return Report{}, fmt.Errorf("read source table %q: %w", tableName, err)
		}
		if err := rows.Err(); err != nil {
			return Report{}, fmt.Errorf("read source table %q: %w", tableName, err)
		}
		if len(batch) > 0 {
			if err := insertBatch(ctx, tx, tableName, table, cols, batch, batchNo, startRow, rowNo); err != nil {
				return Report{}, err
			}
			total += int64(len(batch))
		}

		counts = append(counts, TableCount{Table: tableName, Rows: int64(rowNo)})
	}

	// Mandatory in-transaction parity check before commit.
	if err := VerifyParity(ctx, opts.Spec, sqliteDB, tx); err != nil {
		return Report{}, err
	}

	if err := tx.Commit(); err != nil {
		return Report{}, fmt.Errorf("commit postgres transaction: %w", err)
	}

	return Report{Tables: counts, TotalRows: total, ParityVerified: true}, nil
}

// openDatabases opens the SQLite source read-only and the PostgreSQL target.
func openDatabases(uri, pgDSN string) (*sql.DB, *sql.DB, error) {
	sqliteDB, err := sql.Open("sqlite3", uri)
	if err != nil {
		return nil, nil, fmt.Errorf("open sqlite: %w", err)
	}
	pgDB, err := sql.Open("pgx", pgDSN)
	if err != nil {
		sqliteDB.Close()
		return nil, nil, fmt.Errorf("open postgres: %w", err)
	}
	return sqliteDB, pgDB, nil
}

// assertTargetsEmpty refuses to transfer into any non-empty target table.
func assertTargetsEmpty(ctx context.Context, qtx Queryer, order []string) error {
	for _, tableName := range order {
		var n int64
		if err := qtx.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(tableName)).Scan(&n); err != nil {
			return fmt.Errorf("check target table %q is empty: %w", tableName, err)
		}
		if n > 0 {
			return fmt.Errorf("target table %q is not empty: %d rows", tableName, n)
		}
	}
	return nil
}

// countSourceRows returns SELECT COUNT(*) from the SQLite source table.
func countSourceRows(ctx context.Context, sqliteDB *sql.DB, tableName string) (int64, error) {
	var n int64
	if err := sqliteDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(tableName)).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// pkOrderBy returns an ORDER BY clause over the table's primary key columns,
// or by rowid when no primary key is declared, for deterministic reads.
func pkOrderBy(table norm.Table) string {
	var pks []string
	for _, colName := range norm.SortedColumnNames(table) {
		if table.Columns[colName].PrimaryKey {
			pks = append(pks, quoteIdent(colName))
		}
	}
	if len(pks) == 0 {
		return "ORDER BY rowid"
	}
	return "ORDER BY " + strings.Join(pks, ", ")
}

// scanRowValues reads one row into []any with concrete driver types.
func scanRowValues(rows *sql.Rows, ncols int) ([]any, error) {
	dest := make([]any, ncols)
	for i := range dest {
		var v any
		dest[i] = &v
	}
	if err := rows.Scan(dest...); err != nil {
		return nil, err
	}
	values := make([]any, ncols)
	for i, d := range dest {
		values[i] = *(d.(*any))
	}
	return values, nil
}

// normalizeRow converts SQLite driver values to native PostgreSQL types per
// the norm column type.
func normalizeRow(table norm.Table, cols []string, values []any) ([]any, error) {
	out := make([]any, len(cols))
	for i, colName := range cols {
		normalized, err := normalizeValue(table.Columns[colName].Type, values[i])
		if err != nil {
			return nil, fmt.Errorf("column %q: %w", colName, err)
		}
		out[i] = normalized
	}
	return out, nil
}

func normalizeValue(colType string, v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch colType {
	case norm.TypeText:
		switch s := v.(type) {
		case string:
			return s, nil
		case []byte:
			return string(s), nil
		default:
			return fmt.Sprintf("%v", v), nil
		}
	case norm.TypeInt:
		switch n := v.(type) {
		case int64:
			return n, nil
		case int:
			return int64(n), nil
		case float64:
			if math.Trunc(n) != n {
				return 0, fmt.Errorf("cannot convert non-integral float64 %g to int", n)
			}
			return int64(n), nil
		case string:
			parsed, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64)
			if err != nil {
				return 0, fmt.Errorf("parse int %q: %w", n, err)
			}
			return parsed, nil
		default:
			return 0, fmt.Errorf("cannot convert %T to int", v)
		}
	case norm.TypeBool:
		switch x := v.(type) {
		case bool:
			return x, nil
		case int64:
			return x != 0, nil
		case int:
			return x != 0, nil
		case float64:
			return x != 0, nil
		case string:
			parsed, err := strconv.ParseBool(strings.TrimSpace(x))
			if err != nil {
				return false, fmt.Errorf("parse bool %q: %w", x, err)
			}
			return parsed, nil
		default:
			return false, fmt.Errorf("cannot convert %T to bool", v)
		}
	case norm.TypeJSON:
		switch s := v.(type) {
		case string:
			return s, nil
		case []byte:
			return string(s), nil
		default:
			return fmt.Sprintf("%v", v), nil
		}
	case norm.TypeTimestamp:
		switch s := v.(type) {
		case string:
			return s, nil
		case []byte:
			return string(s), nil
		case time.Time:
			return s.UTC().Format(time.RFC3339Nano), nil
		default:
			return fmt.Sprintf("%v", v), nil
		}
	case norm.TypeBlob:
		switch x := v.(type) {
		case []byte:
			return x, nil
		case string:
			return []byte(x), nil
		default:
			return nil, fmt.Errorf("cannot convert %T to blob", v)
		}
	}
	return nil, fmt.Errorf("unknown column type %q", colType)
}

// insertBatch inserts one batch of already-normalized rows with positional
// $n parameters and per-column casts to native PostgreSQL types.
func insertBatch(ctx context.Context, qtx Execer, tableName string, table norm.Table, colNames []string, batch [][]any, batchNo, startRow, endRow int) error {
	var b strings.Builder
	b.WriteString("INSERT INTO ")
	b.WriteString(quoteIdent(tableName))
	b.WriteString(" (")
	for i, c := range colNames {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(quoteIdent(c))
	}
	b.WriteString(") VALUES ")

	ncols := len(colNames)
	args := make([]any, 0, len(batch)*ncols)
	for r, row := range batch {
		if r > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('(')
		for c, v := range row {
			if c > 0 {
				b.WriteByte(',')
			}
			param := r*ncols + c + 1
			b.WriteString("$")
			b.WriteString(strconv.Itoa(param))
			b.WriteString(valueCast(table, colNames[c]))
			args = append(args, v)
		}
		b.WriteByte(')')
	}

	_, err := qtx.ExecContext(ctx, b.String(), args...)
	if err != nil {
		return fmt.Errorf("insert into table %q batch %d (rows %d-%d): %w",
			tableName, batchNo, startRow+1, endRow, err)
	}
	return nil
}

// valueCast returns the PostgreSQL cast suffix for a norm column type so
// text parameters are interpreted as the native target type.
func valueCast(table norm.Table, colName string) string {
	switch table.Columns[colName].Type {
	case norm.TypeText:
		return "::text"
	case norm.TypeInt:
		return "::bigint"
	case norm.TypeBool:
		return "::boolean"
	case norm.TypeJSON:
		return "::text::jsonb"
	case norm.TypeTimestamp:
		return "::text::timestamptz"
	case norm.TypeBlob:
		return "::bytea"
	}
	return ""
}

// quoteIdent wraps a SQL identifier in double quotes, escaping embedded
// quotes by doubling them.
func quoteIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

// Execer is the subset of database/sql used to execute INSERT batches.
// Satisfied by *sql.DB and *sql.Tx.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}
