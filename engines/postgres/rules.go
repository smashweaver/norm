package postgres

import (
	"fmt"
	"strings"

	"github.com/smashweaver/norm/norm"
)

// dialectRules returns PostgreSQL-specific lowering rules for build-time
// lowerers, including required contract signatures and stored-function rules.
func dialectRules(spec norm.Spec) string {
	var b strings.Builder
	b.WriteString("Target database dialect: PostgreSQL (positional $1, $2, ... placeholders, quoted identifiers).\n\n")
	b.WriteString("Mandatory Go store rules:\n")
	b.WriteString("1. Imports MUST be Go standard library only (e.g. context, database/sql, errors, fmt, time).\n")
	b.WriteString("   - Never import github.com/jackc/pgx/v5, github.com/jackc/pgx/v5/pgconn, github.com/smashweaver/norm, \"C\", or any third-party package.\n")
	b.WriteString("2. Never call panic(), log.Panic(), log.Panicf(), or log.Panicln(). Return errors cleanly.\n")
	b.WriteString("3. Rule 3 (transaction wrapping) applies ONLY to Go-orchestrated / baseline CRUD writes: those MUST use tx, err := s.db.BeginTx(ctx, nil) with defer tx.Rollback() and tx.Commit() on success. 1-round-trip stored-function wrappers MUST NOT wrap the function call in BeginTx/Commit (no BeginTx, no defer tx.Rollback(), no tx.Commit()); call the function directly via s.db.QueryRowContext(...) or s.db.ExecContext(...) because PostgreSQL runs the function call in a single atomic transaction.\n")
	b.WriteString("4. PostgreSQL types and Go scanning:\n")
	b.WriteString("   - text -> TEXT (string/*string via sql.NullString), int -> BIGINT (int64/*int64 via sql.NullInt64), bool -> BOOLEAN (bool/*bool via sql.NullBool).\n")
	b.WriteString("   - json -> JSONB: pass $N::text::jsonb, scan string/*string via sql.NullString.\n")
	b.WriteString("   - timestamp -> TIMESTAMPTZ: pass $N::text::timestamptz, scan via time.Time/sql.NullTime formatted UTC RFC3339Nano into string/*string.\n")
	b.WriteString("   - blob -> BYTEA: []byte directly (never sql.NullBytes).\n")
	b.WriteString("5. Check every error, close sql.Rows with defer rows.Close() for early-return safety plus an explicit happy-path if err := rows.Close(); err != nil check after rows.Err(), and check rows.Err().\n")
	b.WriteString("6. Output a single complete Go source file with package declaration matching the module store package.\n\n")

	b.WriteString("Required Store constructor:\n")
	b.WriteString("type Store struct { db *sql.DB }\n")
	b.WriteString("func NewStore(db *sql.DB) *Store\n\n")

	b.WriteString("Required Go structs and baseline CRUD method signatures:\n")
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

	b.WriteString("Mandatory PostgreSQL stored-function lowering rules:\n")
	b.WriteString("- For every custom write operation, emit paired artifacts: a stored-function SQL block and a thin stdlib-only Go wrapper.\n")
	b.WriteString("- The Go wrapper MUST execute the stored function in exactly 1 single SQL round-trip (QueryRowContext or ExecContext calling the function); never orchestrate multi-step writes in Go. 1-round-trip stored-function wrappers MUST NOT wrap the function call in BeginTx/Commit — call s.db.QueryRowContext(...) or s.db.ExecContext(...) directly without BeginTx/defer tx.Rollback()/tx.Commit() because PostgreSQL runs the function call in a single atomic transaction (the BeginTx rule above applies ONLY to Go-orchestrated / baseline CRUD writes).\n")
	b.WriteString("- Lock all involved rows in deterministic ascending primary-key order in a single pass with ORDER BY id FOR UPDATE BEFORE any existence or balance checks (preventing TOCTOU gaps and bidirectional deadlocks).\n")
	b.WriteString("- Construct JSONB payloads explicitly using jsonb_build_object(...) (never the implicit-cast variant).\n")
	b.WriteString("- For every declared Operation.Errors entry, assign a deterministic custom ERRCODE in declaration order (N0001, N0002, N0003, ...) and propagate it with RAISE EXCEPTION ... USING ERRCODE = 'N000X'; never swallow write errors in EXCEPTION blocks (no BEGIN ... EXCEPTION ... END swallowing).\n")
	b.WriteString("- Map ERRCODEs in Go to exported sentinel errors (Err<PascalErrorName>) via errors.As and a local type sqlStater interface { SQLState() string }, with zero external imports and zero panic() calls.\n\n")

	b.WriteString("Paired ```sql stored-function example (adapt names, params, tables, and ERRCODEs to the declared operation):\n")
	b.WriteString("```sql\n")
	b.WriteString("CREATE OR REPLACE FUNCTION transfer_funds(from_account TEXT, to_account TEXT, amount BIGINT) RETURNS JSONB AS $$\n")
	b.WriteString("DECLARE\n")
	b.WriteString("    rec RECORD;\n")
	b.WriteString("    fromFound BOOLEAN := false;\n")
	b.WriteString("    toFound BOOLEAN := false;\n")
	b.WriteString("    from_balance BIGINT;\n")
	b.WriteString("BEGIN\n")
	b.WriteString("    FOR rec IN SELECT id, balance_cents FROM accounts WHERE id IN (from_account, to_account) ORDER BY id FOR UPDATE LOOP\n")
	b.WriteString("        IF rec.id = from_account THEN\n")
	b.WriteString("            fromFound := true;\n")
	b.WriteString("            from_balance := rec.balance_cents;\n")
	b.WriteString("        ELSIF rec.id = to_account THEN\n")
	b.WriteString("            toFound := true;\n")
	b.WriteString("        END IF;\n")
	b.WriteString("    END LOOP;\n")
	b.WriteString("    IF NOT fromFound OR NOT toFound THEN\n")
	b.WriteString("        RAISE EXCEPTION 'account not found' USING ERRCODE = 'N0002';\n")
	b.WriteString("    END IF;\n")
	b.WriteString("    IF from_balance < amount THEN\n")
	b.WriteString("        RAISE EXCEPTION 'insufficient funds' USING ERRCODE = 'N0001';\n")
	b.WriteString("    END IF;\n")
	b.WriteString("    UPDATE accounts SET balance_cents = balance_cents - amount WHERE id = from_account;\n")
	b.WriteString("    UPDATE accounts SET balance_cents = balance_cents + amount WHERE id = to_account;\n")
	b.WriteString("    RETURN jsonb_build_object('ok', true);\n")
	b.WriteString("END;\n")
	b.WriteString("$$ LANGUAGE plpgsql;\n")
	b.WriteString("```\n\n")

	b.WriteString("Paired ```go wrapper example (stdlib-only, 1 single SQL round-trip, map SQLState via errors.As):\n")
	b.WriteString("```go\n")
	b.WriteString("var ErrInsufficientFunds = errors.New(\"insufficient funds\")\n\n")
	b.WriteString("var ErrAccountNotFound = errors.New(\"account not found\")\n\n")
	b.WriteString("type sqlStater interface { SQLState() string }\n\n")
	b.WriteString("func (s *Store) Transfer(ctx context.Context, fromAccount string, toAccount string, amount int64) (string, error) {\n")
	b.WriteString("    var payload string\n")
	b.WriteString("    err := s.db.QueryRowContext(ctx, \"SELECT transfer_funds($1, $2, $3)\", fromAccount, toAccount, amount).Scan(&payload)\n")
	b.WriteString("    if err != nil {\n")
	b.WriteString("        var st sqlStater\n")
	b.WriteString("        if errors.As(err, &st) {\n")
	b.WriteString("            switch st.SQLState() {\n")
	b.WriteString("            case \"N0001\":\n")
	b.WriteString("                return \"\", ErrInsufficientFunds\n")
	b.WriteString("            case \"N0002\":\n")
	b.WriteString("                return \"\", ErrAccountNotFound\n")
	b.WriteString("            }\n")
	b.WriteString("        }\n")
	b.WriteString("        return \"\", err\n")
	b.WriteString("    }\n")
	b.WriteString("    return payload, nil\n")
	b.WriteString("}\n")
	b.WriteString("// Alternatively ExecContext may call a void stored function in 1 single SQL round-trip.\n")
	b.WriteString("```\n\n")

	opNames := norm.SortedOperationNames(spec)
	var customOps []string
	for _, opName := range opNames {
		op := spec.Operations[opName]
		if !op.Custom || !op.AppliesToTarget("postgres") {
			continue
		}
		customOps = append(customOps, opName)
	}
	if len(customOps) > 0 {
		b.WriteString("Declared custom operations:\n")
		for _, opName := range customOps {
			op := spec.Operations[opName]
			fmt.Fprintf(&b, "- %s (%s)", opName, op.Kind)
			if op.Description != "" {
				fmt.Fprintf(&b, ": %s", op.Description)
			}
			b.WriteByte('\n')
			if len(op.Tables) > 0 {
				fmt.Fprintf(&b, "    Tables: [%s]\n", strings.Join(op.Tables, ", "))
			} else if op.Table != "" {
				fmt.Fprintf(&b, "    Tables: [%s]\n", op.Table)
			}
			if len(op.Params) > 0 {
				params := make([]string, 0, len(op.Params))
				for _, p := range op.Params {
					params = append(params, fmt.Sprintf("%s %s (not_null=%t)", p.Name, p.Type, p.NotNull))
				}
				fmt.Fprintf(&b, "    Params: %s\n", strings.Join(params, ", "))
			}
			if len(op.Returns) > 0 {
				rets := make([]string, 0, len(op.Returns))
				for _, r := range op.Returns {
					rets = append(rets, fmt.Sprintf("%s %s (not_null=%t)", r.Name, r.Type, r.NotNull))
				}
				fmt.Fprintf(&b, "    Returns: %s\n", strings.Join(rets, ", "))
			}
			if len(op.Errors) > 0 {
				fmt.Fprintf(&b, "    Errors: %s\n", strings.Join(op.Errors, ", "))
				for i, errName := range op.Errors {
					code := fmt.Sprintf("N%04d", i+1)
					sentinel := "Err" + toPascal(errName)
					fmt.Fprintf(&b, "    error %s -> ERRCODE '%s' -> Go sentinel %s (RAISE EXCEPTION USING ERRCODE = '%s'; map via errors.As + SQLState())\n", errName, code, sentinel, code)
				}
			}
		}
	}

	return b.String()
}
