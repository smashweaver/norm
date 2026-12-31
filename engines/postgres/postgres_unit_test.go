package postgres_test

import (
	"context"
	"go/ast"
	"go/format"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"regexp"
	"strings"
	"testing"

	"github.com/smashweaver/norm/engines/postgres"
	"github.com/smashweaver/norm/norm"
)

var _ norm.Engine = postgres.New()

func ref(table, col string) *norm.Reference {
	return &norm.Reference{Table: table, Column: col}
}

func allTypesSpec() norm.Spec {
	return norm.Spec{
		Module:  "ledger",
		Targets: []string{"postgres"},
		Tables: map[string]norm.Table{
			"accounts": {Columns: map[string]norm.Column{
				"id":         {Type: norm.TypeText, PrimaryKey: true},
				"balance":    {Type: norm.TypeInt, NotNull: true, Check: "balance >= 0"},
				"active":     {Type: norm.TypeBool, NotNull: true},
				"meta":       {Type: norm.TypeJSON, NotNull: true},
				"updated_at": {Type: norm.TypeTimestamp, NotNull: true},
				"data":       {Type: norm.TypeBlob},
				"nickname":   {Type: norm.TypeText},
				"score":      {Type: norm.TypeInt},
				"flag":       {Type: norm.TypeBool},
				"payload":    {Type: norm.TypeJSON},
				"seen_at":    {Type: norm.TypeTimestamp},
			}},
			"entries": {Columns: map[string]norm.Column{
				"id":         {Type: norm.TypeText, PrimaryKey: true},
				"account_id": {Type: norm.TypeText, NotNull: true, References: ref("accounts", "id")},
				"delta":      {Type: norm.TypeInt, NotNull: true},
			}},
			"memberships": {Columns: map[string]norm.Column{
				"account_id": {Type: norm.TypeText, PrimaryKey: true},
				"user_id":    {Type: norm.TypeText, PrimaryKey: true},
				"role":       {Type: norm.TypeText, NotNull: true},
			}},
		},
	}
}

func customOpSpec() norm.Spec {
	spec := allPkgSpec()
	spec.Operations = map[string]norm.Operation{
		"transfer": {
			Kind:        norm.OpWrite,
			Custom:      true,
			Tables:      []string{"accounts", "entries"},
			Description: "Transfer funds atomically",
			Params: []norm.Param{
				{Name: "from_account", Type: norm.TypeText, NotNull: true},
				{Name: "to_account", Type: norm.TypeText, NotNull: true},
				{Name: "amount", Type: norm.TypeInt, NotNull: true},
			},
			Returns: []norm.Param{
				{Name: "ok", Type: norm.TypeBool, NotNull: true},
			},
			Errors: []string{"insufficient_funds", "account_not_found"},
		},
	}
	return spec
}

// allPkgSpec is a smaller spec used where the full all-types spec would be noisy.
func allPkgSpec() norm.Spec {
	return norm.Spec{
		Module:  "ledger",
		Targets: []string{"postgres"},
		Tables: map[string]norm.Table{
			"accounts": {Columns: map[string]norm.Column{
				"id":      {Type: norm.TypeText, PrimaryKey: true},
				"balance": {Type: norm.TypeInt, NotNull: true},
			}},
			"entries": {Columns: map[string]norm.Column{
				"id":         {Type: norm.TypeText, PrimaryKey: true},
				"account_id": {Type: norm.TypeText, NotNull: true, References: ref("accounts", "id")},
			}},
		},
	}
}

func TestEngineMetadata(t *testing.T) {
	e := postgres.New()
	if e.Name() != "postgres" {
		t.Fatalf("Name() = %q, want %q", e.Name(), "postgres")
	}
	caps := e.Capabilities()
	if caps.ReadOnly || !caps.SupportsJSON || !caps.SupportsTimestamp || !caps.SupportsBlob || !caps.SupportsForeignKeys || !caps.SupportsChecks || !caps.SupportsStoredFunctions {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}
}

func TestVerifyRejectsInvalidStoreBeforeSandbox(t *testing.T) {
	e := postgres.New()
	res, err := e.Verify(context.Background(), norm.VerifyRequest{})
	if err != nil {
		t.Fatalf("Verify with invalid store should return a failed result, not a Go error: %v", err)
	}
	if res.Passed {
		t.Fatal("Verify with empty store must not pass")
	}
	if !strings.Contains(res.Stderr+res.Summary, "parse generated Go") && !strings.Contains(res.Stderr+res.Summary, "AST validation") {
		t.Fatalf("expected AST/parse failure diagnostic, got: %+v", res)
	}
	// Close is idempotent and safe when the sandbox never started.
	if err := e.Close(); err != nil {
		t.Fatalf("Close on never-started engine: %v", err)
	}
	if err := e.Close(); err != nil {
		t.Fatalf("second Close on never-started engine: %v", err)
	}
}

func TestEmitMigrationInitialAllTypesAndTopoOrder(t *testing.T) {
	e := postgres.New()
	spec := allTypesSpec()
	order, err := norm.TopoSort(spec.Tables)
	if err != nil {
		t.Fatal(err)
	}
	diff := norm.SchemaDiff{IsInitial: true, TableOrder: order}
	mig, err := e.EmitMigration(spec, diff, 0)
	if err != nil {
		t.Fatal(err)
	}
	if mig.Name != "0001_init.sql" {
		t.Fatalf("migration name = %q, want 0001_init.sql", mig.Name)
	}
	sql := string(mig.Content)
	for _, want := range []string{
		`"id" TEXT PRIMARY KEY`,
		`"balance" BIGINT NOT NULL`,
		`"active" BOOLEAN NOT NULL`,
		`"meta" JSONB NOT NULL`,
		`"updated_at" TIMESTAMPTZ NOT NULL`,
		`"data" BYTEA`,
		`CHECK (balance >= 0)`,
		`FOREIGN KEY`,
		`REFERENCES "accounts" ("id")`,
		`PRIMARY KEY ("account_id", "user_id")`,
		`CREATE TABLE IF NOT EXISTS "accounts"`,
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("migration missing %q\n---\n%s", want, sql)
		}
	}
	// accounts must be created before entries (FK topological order).
	if strings.Index(sql, `CREATE TABLE IF NOT EXISTS "accounts"`) > strings.Index(sql, `CREATE TABLE IF NOT EXISTS "entries"`) {
		t.Errorf("expected accounts before entries in topo order\n%s", sql)
	}
}

func TestEmitMigrationDay2AddColumnAndDrops(t *testing.T) {
	e := postgres.New()
	spec := allTypesSpec()
	nick := norm.Column{Type: norm.TypeText, Unique: true}
	diff := norm.SchemaDiff{Changes: []norm.DiffChange{
		{Kind: norm.ChangeAddColumn, Table: "accounts", Column: "nickname", NewColumn: &nick},
		{Kind: norm.ChangeDropColumn, Table: "accounts", Column: "legacy"},
		{Kind: norm.ChangeDropTable, Table: "old_table"},
	}}
	mig, err := e.EmitMigration(spec, diff, 1)
	if err != nil {
		t.Fatal(err)
	}
	if mig.Name != "0002_update.sql" {
		t.Fatalf("migration name = %q, want 0002_update.sql", mig.Name)
	}
	sql := string(mig.Content)
	for _, want := range []string{
		`ALTER TABLE "accounts" ADD COLUMN "nickname" TEXT UNIQUE;`,
		`ALTER TABLE "accounts" DROP COLUMN "legacy";`,
		`DROP TABLE IF EXISTS "old_table";`,
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("migration missing %q\n---\n%s", want, sql)
		}
	}
}

func TestEmitMigrationAlterColumnExplicitError(t *testing.T) {
	e := postgres.New()
	spec := allTypesSpec()
	oldCol := norm.Column{Type: norm.TypeInt}
	newCol := norm.Column{Type: norm.TypeText}
	diff := norm.SchemaDiff{Changes: []norm.DiffChange{
		{Kind: norm.ChangeAlterColumn, Table: "accounts", Column: "balance", OldColumn: &oldCol, NewColumn: &newCol, Detail: "type int -> text"},
	}}
	_, err := e.EmitMigration(spec, diff, 1)
	if err == nil {
		t.Fatal("expected explicit error on ChangeAlterColumn, got nil")
	}
	if !strings.Contains(err.Error(), "accounts") || !strings.Contains(err.Error(), "balance") {
		t.Fatalf("error should name table.column, got: %v", err)
	}
}

func TestEmitDeterministicStoreAllTypes(t *testing.T) {
	e := postgres.New()
	src, err := e.EmitDeterministicStore(allTypesSpec(), "internal/store")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := format.Source(src); err != nil {
		t.Fatalf("generated store does not format: %v\n%s", err, src)
	}
	if err := norm.ValidateGeneratedGo(src); err != nil {
		t.Fatalf("generated store fails ValidateGeneratedGo: %v\n%s", err, src)
	}
	s := string(src)
	normalized := strings.Join(strings.Fields(s), " ")
	for _, want := range []string{
		"func NewStore(db *sql.DB) *Store",
		"type Account struct",
		"ID string",
		"Balance int64",
		"Active bool",
		"Meta string",
		"UpdatedAt string",
		"Data []byte",
		"Nickname *string",
		"Score *int64",
		"Flag *bool",
		"Payload *string",
		"SeenAt *string",
		"func (s *Store) InsertAccount(ctx context.Context, row Account) error",
		"func (s *Store) GetAccountByID(ctx context.Context, id string) (Account, error)",
		"func (s *Store) ListAccounts(ctx context.Context) ([]Account, error)",
		"func (s *Store) UpdateAccount(ctx context.Context, row Account) error",
		"func (s *Store) DeleteAccount(ctx context.Context, id string) error",
		"type Membership struct",
		"func (s *Store) InsertMembership(ctx context.Context, row Membership) error",
		"func (s *Store) ListMemberships(ctx context.Context) ([]Membership, error)",
		"$1",
		"::jsonb",
		"::timestamptz",
		"BeginTx(ctx, nil)",
		"defer tx.Rollback()",
		"tx.Commit()",
		"rows.Close()",
		`"time"`,
		"sql.NullString",
		"sql.NullInt64",
		"sql.NullBool",
		"sql.NullTime",
	} {
		if !strings.Contains(normalized, want) {
			t.Errorf("generated store missing %q\n---\n%s", want, s)
		}
	}
	for _, bad := range []string{"panic(", "pgx", "github.com/smashweaver/norm", "sql.NullBytes"} {
		if strings.Contains(s, bad) {
			t.Errorf("generated store must not contain %q\n%s", bad, s)
		}
	}
	if strings.Contains(s, "GetMembershipByID") {
		t.Errorf("composite PK table must not emit GetByID (sqlite parity)\n%s", s)
	}
	if strings.Count(s, "rows.Close()") < 2 {
		t.Errorf("List must call rows.Close() explicitly in addition to defer\n%s", s)
	}
}

func TestEmitDeterministicStoreNoTimestampNoTimeImport(t *testing.T) {
	e := postgres.New()
	spec := norm.Spec{
		Module:  "simple",
		Targets: []string{"postgres"},
		Tables: map[string]norm.Table{
			"widgets": {Columns: map[string]norm.Column{
				"id":   {Type: norm.TypeText, PrimaryKey: true},
				"name": {Type: norm.TypeText, NotNull: true},
			}},
		},
	}
	src, err := e.EmitDeterministicStore(spec, "internal/store")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := format.Source(src); err != nil {
		t.Fatalf("format: %v\n%s", err, src)
	}
	if err := norm.ValidateGeneratedGo(src); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if strings.Contains(string(src), `"time"`) {
		t.Errorf("must not import time when no timestamp column exists\n%s", src)
	}
	if !strings.Contains(string(src), "type Widget struct") || !strings.Contains(string(src), "ListWidgets") {
		t.Errorf("expected Widget struct/ListWidgets\n%s", src)
	}
}

func TestDialectRulesStoredFunctions(t *testing.T) {
	e := postgres.New()
	rules := e.DialectRules(customOpSpec())
	for _, want := range []string{
		"NewStore(db *sql.DB) *Store",
		"type Store struct",
		"type Account struct",
		"InsertAccount",
		"GetAccountByID",
		"ListAccounts",
		"UpdateAccount",
		"DeleteAccount",
		"transfer",
		"Params:",
		"from_account",
		"amount",
		"Returns:",
		"Tables:",
		"accounts",
		"Errors:",
		"insufficient_funds",
		"account_not_found",
		"ErrInsufficientFunds",
		"ErrAccountNotFound",
		"N0001",
		"N0002",
		"ORDER BY id FOR UPDATE",
		"jsonb_build_object",
		"SQLState() string",
		"errors.As",
		"CREATE OR REPLACE FUNCTION",
		"LANGUAGE plpgsql",
		"single SQL round-trip",
		"```sql",
		"```go",
		"USING ERRCODE",
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("dialect rules missing %q\n---\n%s", want, rules)
		}
	}
	declaredIdx := strings.Index(rules, "Declared custom operations:")
	if declaredIdx < 0 {
		t.Fatalf("dialect rules missing Declared custom operations section\n%s", rules)
	}
	declared := rules[declaredIdx:]
	n1 := strings.Index(declared, "error insufficient_funds -> ERRCODE 'N0001'")
	n2 := strings.Index(declared, "error account_not_found -> ERRCODE 'N0002'")
	if n1 < 0 || n2 < 0 {
		t.Errorf("declared section missing scoped ERRCODE lines (n1=%d n2=%d)\n%s", n1, n2, declared)
	} else if n1 > n2 {
		t.Errorf("ERRCODEs must be assigned in declaration order within declared section\n%s", declared)
	}
	if strings.Contains(rules, "mattn/go-sqlite3") {
		t.Errorf("postgres rules must not reference sqlite driver\n%s", rules)
	}
}

func TestListChecksRowsCloseError(t *testing.T) {
	e := postgres.New()
	src, err := e.EmitDeterministicStore(allTypesSpec(), "internal/store")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	for _, want := range []string{
		"defer rows.Close()",
		"if err := rows.Err(); err != nil {",
		"if err := rows.Close(); err != nil {",
		`return nil, fmt.Errorf("close accounts: %w", err)`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("generated List missing %q\n---\n%s", want, s)
		}
	}
	if strings.Index(s, "rows.Err()") > strings.Index(s, "if err := rows.Close()") {
		t.Errorf("happy-path rows.Close() check must follow rows.Err() check\n%s", s)
	}
}

func TestPlaceholderTextCastsForJSONAndTimestamp(t *testing.T) {
	e := postgres.New()
	src, err := e.EmitDeterministicStore(allTypesSpec(), "internal/store")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	for _, want := range []string{"::text::jsonb", "::text::timestamptz"} {
		if !strings.Contains(s, want) {
			t.Errorf("generated store missing text cast %q\n---\n%s", want, s)
		}
	}
	for _, bare := range []string{`\$\d+::jsonb`, `\$\d+::timestamptz`} {
		if regexp.MustCompile(bare).MatchString(s) {
			t.Errorf("generated store must not use bare cast matching %q (want $N::text::... for pgx Describe OID 25)\n%s", bare, s)
		}
	}
}

func TestDialectRulesFiltersByTarget(t *testing.T) {
	e := postgres.New()
	spec := customOpSpec()
	spec.Targets = []string{"postgres", "sqlite"}
	spec.Operations["legacy_sqlite_op"] = norm.Operation{
		Kind: norm.OpWrite, Custom: true, Targets: []string{"sqlite"},
		Tables: []string{"accounts"}, Errors: []string{"legacy_sqlite_error"},
	}
	spec.Operations["postgres_only_op"] = norm.Operation{
		Kind: norm.OpWrite, Custom: true, Targets: []string{"postgres"},
		Tables: []string{"accounts"}, Errors: []string{"postgres_only_error"},
	}
	rules := e.DialectRules(spec)
	if strings.Contains(rules, "legacy_sqlite_op") || strings.Contains(rules, "legacy_sqlite_error") {
		t.Errorf("sqlite-only custom operation must not leak into postgres rules\n%s", rules)
	}
	if !strings.Contains(rules, "postgres_only_op") || !strings.Contains(rules, "postgres_only_error") {
		t.Errorf("postgres-targeted custom operation must appear in postgres rules\n%s", rules)
	}
}

func TestDialectRulesRule3AndPairedExampleConsistency(t *testing.T) {
	e := postgres.New()
	rules := e.DialectRules(customOpSpec())
	// Rule 3 must be qualified: BeginTx only for Go-orchestrated/baseline CRUD,
	// never for 1-round-trip stored-function wrappers.
	for _, want := range []string{
		"applies ONLY to Go-orchestrated / baseline CRUD writes",
		"MUST NOT wrap the function call in BeginTx",
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("dialect rules missing qualified Rule 3 phrase %q\n---\n%s", want, rules)
		}
	}
	if strings.Contains(rules, "Every write operation MUST use tx, err := s.db.BeginTx(ctx, nil)") {
		t.Errorf("Rule 3 must not unconditionally require BeginTx for every write\n%s", rules)
	}
	// Paired example: SQL returns JSONB, Go scans into string payload (not bool).
	for _, want := range []string{
		"RETURNS JSONB",
		"FOR rec IN SELECT id, balance_cents FROM accounts WHERE id IN (from_account, to_account) ORDER BY id FOR UPDATE LOOP",
		"fromFound",
		"toFound",
		"UPDATE accounts SET balance_cents = balance_cents - amount",
		"UPDATE accounts SET balance_cents = balance_cents + amount",
		"RETURN jsonb_build_object('ok', true)",
		"var payload string",
		"Scan(&payload)",
		"var ErrInsufficientFunds = errors.New(",
		"var ErrAccountNotFound = errors.New(",
	} {
		if !strings.Contains(rules, want) {
			t.Errorf("paired example missing %q\n---\n%s", want, rules)
		}
	}
	for _, bad := range []string{"Scan(&ok)", "var ok bool"} {
		if strings.Contains(rules, bad) {
			t.Errorf("paired example must not contain %q (JSONB scanned into bool fails at runtime)\n%s", bad, rules)
		}
	}
}

func TestEmitMigrationUnknownChangeKindError(t *testing.T) {
	e := postgres.New()
	diff := norm.SchemaDiff{Changes: []norm.DiffChange{
		{Kind: norm.ChangeKind("rename_table"), Table: "accounts"},
	}}
	_, err := e.EmitMigration(allTypesSpec(), diff, 1)
	if err == nil {
		t.Fatal("expected error for unknown ChangeKind, got nil")
	}
	if !strings.Contains(err.Error(), "rename_table") || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("error should name unknown kind, got: %v", err)
	}
}

func typeCheckGenerated(t *testing.T, src []byte) {
	t.Helper()
	if _, err := format.Source(src); err != nil {
		t.Fatalf("generated store does not format: %v\n%s", err, src)
	}
	if err := norm.ValidateGeneratedGo(src); err != nil {
		t.Fatalf("generated store fails ValidateGeneratedGo: %v\n%s", err, src)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "store.go", src, parser.AllErrors)
	if err != nil {
		t.Fatalf("parse generated store: %v\n%s", err, src)
	}
	conf := types.Config{Importer: importer.Default()}
	if _, err := conf.Check("store", fset, []*ast.File{f}, nil); err != nil {
		t.Fatalf("type-check generated store (unused imports/invalid types): %v\n%s", err, src)
	}
}

func TestCompositePKOnlyAndPKOnlyTablesCompileCleanly(t *testing.T) {
	e := postgres.New()
	composite := norm.Spec{
		Module: "ledger", Targets: []string{"postgres"},
		Tables: map[string]norm.Table{
			"memberships": {Columns: map[string]norm.Column{
				"account_id": {Type: norm.TypeText, PrimaryKey: true},
				"user_id":    {Type: norm.TypeText, PrimaryKey: true},
			}},
		},
	}
	src, err := e.EmitDeterministicStore(composite, "internal/store")
	if err != nil {
		t.Fatal(err)
	}
	typeCheckGenerated(t, src)
	if strings.Contains(string(src), "GetMembershipByID") || strings.Contains(string(src), "UpdateMembership") || strings.Contains(string(src), "DeleteMembership") {
		t.Errorf("composite-PK-only table must emit only Insert+List\n%s", src)
	}

	pkOnly := norm.Spec{
		Module: "ledger", Targets: []string{"postgres"},
		Tables: map[string]norm.Table{
			"codes": {Columns: map[string]norm.Column{
				"id": {Type: norm.TypeText, PrimaryKey: true},
			}},
		},
	}
	src, err = e.EmitDeterministicStore(pkOnly, "internal/store")
	if err != nil {
		t.Fatal(err)
	}
	typeCheckGenerated(t, src)
	s := string(src)
	for _, want := range []string{"func (s *Store) InsertCode(", "func (s *Store) ListCodes(", "func (s *Store) GetCodeByID(", "func (s *Store) DeleteCode("} {
		if !strings.Contains(s, want) {
			t.Errorf("PK-only table missing %q\n%s", want, s)
		}
	}
	if strings.Contains(s, "UpdateCode") {
		t.Errorf("PK-only table must not emit Update (no non-PK columns)\n%s", s)
	}
	if strings.Contains(s, `"time"`) {
		t.Errorf("PK-only table without timestamp must not import time\n%s", s)
	}
}
