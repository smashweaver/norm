// Package transfer implements deterministic, atomically-verified data
// transfers from SQLite into PostgreSQL.
package transfer

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/smashweaver/norm/norm"
)

// Queryer is the narrow query interface VerifyParity works against. It is
// satisfied by both *sql.DB and *sql.Tx so parity can run inside the
// transfer transaction or standalone.
type Queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// VerifyParity checks all five parity dimensions for every table in the
// spec, in foreign-key topological order:
//
//  1. exact row count,
//  2. arbitrary-precision integer sums (*big.Int) for every int column,
//  3. exact NULL counts for every column,
//  4. native PostgreSQL column data types via information_schema,
//  5. locale-safe row-by-row canonical equality keyed by primary-key tuple
//     maps (single and composite keys; sorted multiset fallback without a PK).
func VerifyParity(ctx context.Context, spec norm.Spec, sqliteDB *sql.DB, pg Queryer) error {
	if err := norm.ValidateSpec(spec); err != nil {
		return fmt.Errorf("validate spec: %w", err)
	}
	order, err := norm.TopoSort(spec.Tables)
	if err != nil {
		return fmt.Errorf("topological sort: %w", err)
	}

	for _, tableName := range order {
		table := spec.Tables[tableName]
		cols := norm.SortedColumnNames(table)

		if err := verifyRowCount(ctx, sqliteDB, pg, tableName); err != nil {
			return err
		}
		if err := verifyIntSums(ctx, sqliteDB, pg, tableName, table, cols); err != nil {
			return err
		}
		if err := verifyNullCounts(ctx, sqliteDB, pg, tableName, table, cols); err != nil {
			return err
		}
		if err := verifyPGColumnTypes(ctx, pg, tableName, table, cols); err != nil {
			return err
		}
		if err := verifyRows(ctx, sqliteDB, pg, tableName, table, cols); err != nil {
			return err
		}
	}
	return nil
}

// verifyRowCount compares SELECT COUNT(*) from both databases.
func verifyRowCount(ctx context.Context, sqliteDB *sql.DB, pg Queryer, tableName string) error {
	sqliteN, err := countSourceRows(ctx, sqliteDB, tableName)
	if err != nil {
		return fmt.Errorf("count sqlite rows in %q: %w", tableName, err)
	}
	pgN, err := countRowsQuerier(ctx, pg, tableName)
	if err != nil {
		return fmt.Errorf("count postgres rows in %q: %w", tableName, err)
	}
	if sqliteN != pgN {
		return fmt.Errorf("parity check table %q: row count mismatch: sqlite=%d postgres=%d",
			tableName, sqliteN, pgN)
	}
	return nil
}

// verifyIntSums compares arbitrary-precision sums of every int column.
// SQLite values are streamed into *big.Int in Go (never SQLite SUM, which
// overflows int64, and never TOTAL, which loses float64 precision).
// PostgreSQL uses COALESCE(SUM(col)::text, '0') parsed into *big.Int.
func verifyIntSums(ctx context.Context, sqliteDB *sql.DB, pg Queryer, tableName string, table norm.Table, cols []string) error {
	for _, colName := range cols {
		if table.Columns[colName].Type != norm.TypeInt {
			continue
		}
		sumSQLite := big.NewInt(0)
		rows, err := sqliteDB.QueryContext(ctx,
			`SELECT `+quoteIdent(colName)+` FROM `+quoteIdent(tableName)+` WHERE `+quoteIdent(colName)+` IS NOT NULL`)
		if err != nil {
			return fmt.Errorf("parity check table %q column %q: sqlite sum: %w", tableName, colName, err)
		}
		for rows.Next() {
			var v int64
			if err := rows.Scan(&v); err != nil {
				rows.Close()
				return fmt.Errorf("parity check table %q column %q: sqlite sum scan: %w", tableName, colName, err)
			}
			sumSQLite.Add(sumSQLite, big.NewInt(v))
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("parity check table %q column %q: sqlite sum close: %w", tableName, colName, err)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("parity check table %q column %q: sqlite sum: %w", tableName, colName, err)
		}

		var pgSumText string
		if err := pg.QueryRowContext(ctx,
			`SELECT COALESCE(SUM("`+colName+`")::text, '0') FROM "`+tableName+`"`).Scan(&pgSumText); err != nil {
			return fmt.Errorf("parity check table %q column %q: postgres sum: %w", tableName, colName, err)
		}
		sumPG, ok := new(big.Int).SetString(pgSumText, 10)
		if !ok {
			return fmt.Errorf("parity check table %q column %q: cannot parse postgres sum %q",
				tableName, colName, pgSumText)
		}
		if sumSQLite.Cmp(sumPG) != 0 {
			return fmt.Errorf("parity check table %q column %q: integer sum mismatch: sqlite=%s postgres=%s",
				tableName, colName, sumSQLite.String(), sumPG.String())
		}
	}
	return nil
}

// verifyNullCounts compares exact NULL counts for every column.
func verifyNullCounts(ctx context.Context, sqliteDB *sql.DB, pg Queryer, tableName string, table norm.Table, cols []string) error {
	for _, colName := range cols {
		colq := quoteIdent(colName)
		sqliteN, err := countNulls(ctx, sqliteDB, tableName, colq)
		if err != nil {
			return fmt.Errorf("parity check table %q column %q: sqlite null count: %w", tableName, colName, err)
		}
		pgN, err := countNullsQuerier(ctx, pg, tableName, colq)
		if err != nil {
			return fmt.Errorf("parity check table %q column %q: postgres null count: %w", tableName, colName, err)
		}
		if sqliteN != pgN {
			return fmt.Errorf("parity check table %q column %q: null count mismatch: sqlite=%d postgres=%d",
				tableName, colName, sqliteN, pgN)
		}
	}
	return nil
}

// verifyPGColumnTypes checks every column's native PostgreSQL data_type
// against the type implied by the norm logical type.
func verifyPGColumnTypes(ctx context.Context, pg Queryer, tableName string, table norm.Table, cols []string) error {
	rows, err := pg.QueryContext(ctx,
		`SELECT column_name, data_type FROM information_schema.columns
		 WHERE table_schema = current_schema() AND table_name = $1`, tableName)
	if err != nil {
		return fmt.Errorf("parity check table %q: read postgres column types: %w", tableName, err)
	}

	actual := make(map[string]string)
	for rows.Next() {
		var columnName, dataType string
		if err := rows.Scan(&columnName, &dataType); err != nil {
			rows.Close()
			return fmt.Errorf("parity check table %q: scan postgres column types: %w", tableName, err)
		}
		actual[columnName] = dataType
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("parity check table %q: read postgres column types: %w", tableName, err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("parity check table %q: read postgres column types close: %w", tableName, err)
	}

	if len(actual) != len(cols) {
		return fmt.Errorf("parity check table %q: column count mismatch: sqlite=%d postgres=%d",
			tableName, len(cols), len(actual))
	}
	for _, colName := range cols {
		pgType, err := expectedPGType(table.Columns[colName].Type)
		if err != nil {
			return fmt.Errorf("parity check table %q column %q: %w", tableName, colName, err)
		}
		if actual[colName] != pgType {
			return fmt.Errorf("parity check table %q column %q: native type mismatch: sqlite expects %s, postgres has %s",
				tableName, colName, pgType, actual[colName])
		}
	}
	return nil
}

// expectedPGType maps a norm logical column type to its native PostgreSQL
// data_type as exposed by information_schema.columns.
func expectedPGType(logicalType string) (string, error) {
	switch logicalType {
	case norm.TypeText:
		return "text", nil
	case norm.TypeInt:
		return "bigint", nil
	case norm.TypeBool:
		return "boolean", nil
	case norm.TypeJSON:
		return "jsonb", nil
	case norm.TypeTimestamp:
		return "timestamp with time zone", nil
	case norm.TypeBlob:
		return "bytea", nil
	}
	return "", fmt.Errorf("unknown column type %q", logicalType)
}

// verifyRows compares every row canonically, keyed by primary-key tuple
// maps (single and composite primary keys). Tables without a primary key
// fall back to a sorted canonical row-string multiset comparison.
func verifyRows(ctx context.Context, sqliteDB *sql.DB, pg Queryer, tableName string, table norm.Table, cols []string) error {
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = quoteIdent(c)
	}
	query := `SELECT ` + strings.Join(quoted, ", ") + ` FROM ` + quoteIdent(tableName)

	sqliteRows, err := scanAllRows(ctx, sqliteDB, query)
	if err != nil {
		return fmt.Errorf("parity check table %q: read sqlite rows: %w", tableName, err)
	}
	pgRows, err := scanAllRows(ctx, pg, query)
	if err != nil {
		return fmt.Errorf("parity check table %q: read postgres rows: %w", tableName, err)
	}

	colIdx := make(map[string]int, len(cols))
	for i, c := range cols {
		colIdx[c] = i
	}
	pkCols := make([]string, 0)
	for _, c := range cols {
		if table.Columns[c].PrimaryKey {
			pkCols = append(pkCols, c)
		}
	}

	if len(pkCols) > 0 {
		sqliteMap, err := rowsByKey(sqliteRows, pkCols, colIdx, table)
		if err != nil {
			return fmt.Errorf("parity check table %q: sqlite rows: %w", tableName, err)
		}
		pgMap, err := rowsByKey(pgRows, pkCols, colIdx, table)
		if err != nil {
			return fmt.Errorf("parity check table %q: postgres rows: %w", tableName, err)
		}
		if len(sqliteMap) != len(pgMap) {
			return fmt.Errorf("parity check table %q: row key set mismatch: sqlite=%d postgres=%d",
				tableName, len(sqliteMap), len(pgMap))
		}
		for key, sqliteRow := range sqliteMap {
			pgRow, ok := pgMap[key]
			if !ok {
				return fmt.Errorf("parity check table %q: row with key %q missing in postgres", tableName, key)
			}
			for i, colName := range cols {
				equal, err := columnValuesEqual(table.Columns[colName].Type, sqliteRow[i], pgRow[i])
				if err != nil {
					return fmt.Errorf("parity check table %q column %q row %q: %w", tableName, colName, key, err)
				}
				if !equal {
					return fmt.Errorf("parity check table %q column %q row %q: value mismatch: sqlite=%v postgres=%v",
						tableName, colName, key, valueString(sqliteRow[i]), valueString(pgRow[i]))
				}
			}
		}
		return nil
	}

	// No primary key: fall back to a sorted canonical row-string multiset.
	sqliteCanon := make([]string, 0, len(sqliteRows))
	for _, row := range sqliteRows {
		canon, err := canonicalRowString(table, cols, row)
		if err != nil {
			return fmt.Errorf("parity check table %q: canonicalize sqlite row: %w", tableName, err)
		}
		sqliteCanon = append(sqliteCanon, canon)
	}
	pgCanon := make([]string, 0, len(pgRows))
	for _, row := range pgRows {
		canon, err := canonicalRowString(table, cols, row)
		if err != nil {
			return fmt.Errorf("parity check table %q: canonicalize postgres row: %w", tableName, err)
		}
		pgCanon = append(pgCanon, canon)
	}
	sort.Strings(sqliteCanon)
	sort.Strings(pgCanon)
	if len(sqliteCanon) != len(pgCanon) {
		return fmt.Errorf("parity check table %q: row count mismatch after null check", tableName)
	}
	for i := range sqliteCanon {
		if sqliteCanon[i] != pgCanon[i] {
			return fmt.Errorf("parity check table %q: row multiset mismatch at position %d", tableName, i)
		}
	}
	return nil
}

// scanAllRows reads every row of query as [][]any using the driver's native
// types (nil for SQL NULL).
func scanAllRows(ctx context.Context, db Queryer, query string) ([][]any, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	var all [][]any
	for rows.Next() {
		values, err := scanRowValues(rows, len(cols))
		if err != nil {
			return nil, err
		}
		all = append(all, values)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return all, nil
}

// rowsByKey indexes rows by their canonical primary-key tuple.
func rowsByKey(rows [][]any, pkCols []string, colIdx map[string]int, table norm.Table) (map[string][]any, error) {
	out := make(map[string][]any, len(rows))
	for _, row := range rows {
		parts := make([]string, 0, len(pkCols))
		for _, pk := range pkCols {
			enc, err := encodeScalar(table.Columns[pk].Type, row[colIdx[pk]])
			if err != nil {
				return nil, err
			}
			parts = append(parts, enc)
		}
		key := strings.Join(parts, "\x1f")
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("duplicate primary key %q", key)
		}
		out[key] = row
	}
	return out, nil
}

// canonicalRowString builds a collision-free canonical string of one row.
func canonicalRowString(table norm.Table, cols []string, row []any) (string, error) {
	parts := make([]string, 0, len(cols))
	for i, colName := range cols {
		enc, err := encodeScalar(table.Columns[colName].Type, row[i])
		if err != nil {
			return "", err
		}
		parts = append(parts, enc)
	}
	return strings.Join(parts, "\x1f"), nil
}

// encodeScalar collision-free encodes a scalar value with its type, so
// nil, "", false, 0, and []byte{} all have distinct keys. colType drives
// engine-agnostic canonicalization so SQLite and PostgreSQL representations
// of the same logical value match: SQLite INTEGER 0/1 and PostgreSQL BOOLEAN
// both encode to "\x03t"/"\x03f", JSON text canonicalizes by object key order,
// timestamps round to the microsecond in UTC, and integers canonicalize.
func encodeScalar(colType string, v any) (string, error) {
	// SQL NULL: untyped nil or a typed nil slice (e.g. []byte(nil)).
	if v == nil {
		return "\x00", nil
	}
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.Slice && rv.IsNil() {
		return "\x00", nil
	}
	switch colType {
	case norm.TypeBool:
		b, err := toBool(v)
		if err != nil {
			return "", err
		}
		if b {
			return "\x03t", nil
		}
		return "\x03f", nil
	case norm.TypeJSON:
		canon, err := canonicalJSON(v)
		if err != nil {
			return "", err
		}
		return "\x07" + canon, nil
	case norm.TypeTimestamp:
		tm, err := toTime(v)
		if err != nil {
			return "", err
		}
		return "\x06" + tm.UTC().Round(time.Microsecond).Format(time.RFC3339Nano), nil
	case norm.TypeInt:
		n, err := toInt64(v)
		if err != nil {
			return "", err
		}
		return "\x04" + strconv.FormatInt(n, 10), nil
	}

	switch v := v.(type) {
	case string:
		return "\x01" + strconv.Quote(v), nil
	case []byte:
		return "\x02" + hex.EncodeToString(v), nil
	case bool:
		if v {
			return "\x03t", nil
		}
		return "\x03f", nil
	case int64:
		return "\x04" + strconv.FormatInt(v, 10), nil
	case float64:
		return "\x05" + strconv.FormatFloat(v, 'f', -1, 64), nil
	case time.Time:
		return "\x06" + v.UTC().Round(time.Microsecond).Format(time.RFC3339Nano), nil
	default:
		return "", fmt.Errorf("unsupported value type %T", v)
	}
}

// columnValuesEqual compares two canonical values of one column type. Typed
// nil slices (e.g. []byte(nil)) normalize as SQL NULL, matching untyped nil,
// and unexpected driver types or unparseable values return an error instead
// of silently coercing to 0/false/nil.
func columnValuesEqual(colType string, a, b any) (bool, error) {
	ea, err := encodeScalar(colType, a)
	if err != nil {
		return false, err
	}
	eb, err := encodeScalar(colType, b)
	if err != nil {
		return false, err
	}
	return ea == eb, nil
}

// bytesEqual compares []byte values while preserving the SQL NULL (nil)
// versus non-nil empty []byte{} distinction.
func bytesEqual(a, b []byte) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// canonicalJSON decodes v with UseNumber and re-marshals it deterministically,
// so whitespace and object key order match identically across engines.
func canonicalJSON(v any) (string, error) {
	decoded, err := decodeJSON(v)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(decoded)
	if err != nil {
		return "", fmt.Errorf("marshal json: %w", err)
	}
	return string(b), nil
}

// decodeJSON parses a JSON string or []byte with UseNumber so
// arbitrary-precision numbers survive intact. Trailing tokens after the first
// JSON value are rejected.
func decodeJSON(v any) (any, error) {
	switch x := v.(type) {
	case string:
		return decodeJSONReader(strings.NewReader(x))
	case []byte:
		return decodeJSONReader(bytes.NewReader(x))
	default:
		return nil, fmt.Errorf("json value is %T", v)
	}
}

func decodeJSONReader(r io.Reader) (any, error) {
	dec := json.NewDecoder(r)
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("decode json: %w", err)
	}
	// A second decode must hit io.EOF: anything else is trailing data.
	var dummy any
	if err := dec.Decode(&dummy); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("decode json: trailing data after JSON value")
		}
		return nil, fmt.Errorf("decode json: %w", err)
	}
	return out, nil
}

// toBool converts a driver value to bool, returning an error on unexpected
// types or unparseable strings instead of silently coercing to false.
func toBool(v any) (bool, error) {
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
		return strconv.ParseBool(strings.TrimSpace(x))
	default:
		return false, fmt.Errorf("cannot convert %T to bool", v)
	}
}

// toInt64 converts a driver value to int64, rejecting non-integral float64
// values and unexpected types instead of silently coercing to 0.
func toInt64(v any) (int64, error) {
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
		return strconv.ParseInt(strings.TrimSpace(n), 10, 64)
	default:
		return 0, fmt.Errorf("cannot convert %T to int", v)
	}
}

// timestampEqual compares SQLite timestamp text with PostgreSQL time.Time at
// the microsecond boundary, in UTC.
func timestampEqual(a, b any) (bool, error) {
	ta, err := toTime(a)
	if err != nil {
		return false, err
	}
	tb, err := toTime(b)
	if err != nil {
		return false, err
	}
	return ta.UTC().Round(time.Microsecond).Equal(tb.UTC().Round(time.Microsecond)), nil
}

func toTime(v any) (time.Time, error) {
	switch x := v.(type) {
	case time.Time:
		return x, nil
	case string:
		return parseSQLiteTimestamp(x)
	case []byte:
		return parseSQLiteTimestamp(string(x))
	default:
		return time.Time{}, fmt.Errorf("timestamp value is %T", v)
	}
}

func parseSQLiteTimestamp(s string) (time.Time, error) {
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999",
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	var lastErr error
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		} else {
			lastErr = err
		}
	}
	return time.Time{}, fmt.Errorf("parse timestamp %q: %w", s, lastErr)
}

func valueString(v any) string {
	if v == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%v", v)
}

func countRowsQuerier(ctx context.Context, q Queryer, tableName string) (int64, error) {
	var n int64
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(tableName)).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

func countNulls(ctx context.Context, sqliteDB *sql.DB, tableName, colq string) (int64, error) {
	var n int64
	if err := sqliteDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(tableName)+` WHERE `+colq+` IS NULL`).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

func countNullsQuerier(ctx context.Context, q Queryer, tableName, colq string) (int64, error) {
	var n int64
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(tableName)+` WHERE `+colq+` IS NULL`).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}
