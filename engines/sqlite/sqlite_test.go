package sqlite_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/smashweaver/norm/engines/sqlite"
	"github.com/smashweaver/norm/norm"
)

// staticLowerer returns a fixed store.go candidate so negative controls test
// the full norm.Compile -> AST guard -> real SQLite verifier pipeline.
type staticLowerer struct {
	code  string
	calls int
}

func (l *staticLowerer) Lower(_ context.Context, _ norm.LowerRequest) (norm.LowerResult, error) {
	l.calls++
	return norm.LowerResult{StoreGo: []byte(l.code), Model: "test-static"}, nil
}

func ledgerSpecJSON() []byte {
	return []byte(`{
		"module": "ledger",
		"targets": ["sqlite"],
		"tables": {
			"accounts": {
				"columns": {
					"id": { "type": "text", "primary_key": true },
					"balance": { "type": "int", "not_null": true, "check": "balance >= 0" },
					"meta": { "type": "json", "not_null": true },
					"updated_at": { "type": "timestamp", "not_null": true }
				}
			},
			"entries": {
				"columns": {
					"id": { "type": "text", "primary_key": true },
					"account_id": {
						"type": "text",
						"not_null": true,
						"references": { "table": "accounts", "column": "id" }
					},
					"delta": { "type": "int", "not_null": true }
				}
			}
		},
		"operations": {
			"transfer": {
				"kind": "write",
				"custom": true,
				"tables": ["accounts", "entries"],
				"description": "Insert account and ledger entry atomically"
			}
		}
	}`)
}

func assertNoFilesWritten(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir %s: %v", dir, err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("expected 0 files written on rejection, found: %v", names)
	}
}

// TestS1a verifies that a no-transaction candidate is rejected at
// FAIL: TestRollbackAtomicity with 0 files written.
func TestS1a(t *testing.T) {
	const candidate = `package store

import (
	"context"
	"database/sql"
)

type Account struct {
	ID        string
	Balance   int64
	Meta      string
	UpdatedAt string
}

type Store struct {
	db *sql.DB
}

func NewStore(db *sql.DB) *Store {
	return &Store{db: db}
}

func (s *Store) InsertAccount(ctx context.Context, row Account) error {
	// BUG: writes account and entry without a transaction; if entry insert fails
	// via trigger, the account row stays committed.
	if _, err := s.db.ExecContext(ctx,
		` + "`INSERT INTO \"accounts\" (\"id\", \"balance\", \"meta\", \"updated_at\") VALUES (?, ?, ?, ?)`" + `,
		row.ID, row.Balance, row.Meta, row.UpdatedAt,
	); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		` + "`INSERT INTO \"entries\" (\"id\", \"account_id\", \"delta\") VALUES (?, ?, ?)`" + `,
		row.ID+"-init", row.ID, row.Balance,
	)
	return err
}

func (s *Store) GetAccountByID(ctx context.Context, id string) (Account, error) {
	var row Account
	err := s.db.QueryRowContext(ctx,
		` + "`SELECT \"id\", \"balance\", \"meta\", \"updated_at\" FROM \"accounts\" WHERE \"id\" = ?`" + `,
		id,
	).Scan(&row.ID, &row.Balance, &row.Meta, &row.UpdatedAt)
	return row, err
}

func (s *Store) ListAccounts(ctx context.Context) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx,
		` + "`SELECT \"id\", \"balance\", \"meta\", \"updated_at\" FROM \"accounts\" ORDER BY \"id\"`" + `,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var row Account
		if err := rows.Scan(&row.ID, &row.Balance, &row.Meta, &row.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Store) UpdateAccount(ctx context.Context, row Account) error {
	_, err := s.db.ExecContext(ctx,
		` + "`UPDATE \"accounts\" SET \"balance\" = ?, \"meta\" = ?, \"updated_at\" = ? WHERE \"id\" = ?`" + `,
		row.Balance, row.Meta, row.UpdatedAt, row.ID,
	)
	return err
}

func (s *Store) DeleteAccount(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx,
		` + "`DELETE FROM \"accounts\" WHERE \"id\" = ?`" + `,
		id,
	)
	return err
}
`
	dir := t.TempDir()
	reg := norm.NewRegistry(sqlite.New())
	low := &staticLowerer{code: candidate}

	_, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir:       dir,
		SpecBytes: ledgerSpecJSON(),
		Registry:  reg,
		Lowerer:   low,
		Options:   norm.CompileOptions{Target: "sqlite", MaxAttempts: 1},
	})
	if err == nil {
		t.Fatal("expected S1a no-transaction candidate to be rejected")
	}
	if !strings.Contains(err.Error(), "TestRollbackAtomicity") {
		t.Fatalf("expected failure at TestRollbackAtomicity, got: %v", err)
	}
	assertNoFilesWritten(t, dir)
}

// TestS1b verifies that a BEGIN DEFERRED (db.BeginTx) candidate is rejected
// deterministically at FAIL: TestConcurrentDoubleSpend (database is locked)
// with 0 files written.
func TestS1b(t *testing.T) {
	const candidate = `package store

import (
	"context"
	"database/sql"
)

type Account struct {
	ID        string
	Balance   int64
	Meta      string
	UpdatedAt string
}

type Store struct {
	db *sql.DB
}

func NewStore(db *sql.DB) *Store {
	return &Store{db: db}
}

func (s *Store) InsertAccount(ctx context.Context, row Account) error {
	// BUG: uses db.BeginTx (BEGIN DEFERRED) instead of explicit BEGIN IMMEDIATE.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var existing int
	_ = tx.QueryRowContext(ctx, ` + "`SELECT COUNT(*) FROM \"accounts\" WHERE \"id\" = ?`" + `, row.ID).Scan(&existing)

	if _, err := tx.ExecContext(ctx,
		` + "`INSERT INTO \"accounts\" (\"id\", \"balance\", \"meta\", \"updated_at\") VALUES (?, ?, ?, ?)`" + `,
		row.ID, row.Balance, row.Meta, row.UpdatedAt,
	); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		` + "`INSERT INTO \"entries\" (\"id\", \"account_id\", \"delta\") VALUES (?, ?, ?)`" + `,
		row.ID+"-init", row.ID, row.Balance,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetAccountByID(ctx context.Context, id string) (Account, error) {
	var row Account
	err := s.db.QueryRowContext(ctx,
		` + "`SELECT \"id\", \"balance\", \"meta\", \"updated_at\" FROM \"accounts\" WHERE \"id\" = ?`" + `,
		id,
	).Scan(&row.ID, &row.Balance, &row.Meta, &row.UpdatedAt)
	return row, err
}

func (s *Store) ListAccounts(ctx context.Context) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx,
		` + "`SELECT \"id\", \"balance\", \"meta\", \"updated_at\" FROM \"accounts\" ORDER BY \"id\"`" + `,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var row Account
		if err := rows.Scan(&row.ID, &row.Balance, &row.Meta, &row.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Store) UpdateAccount(ctx context.Context, row Account) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		` + "`UPDATE \"accounts\" SET \"balance\" = ?, \"meta\" = ?, \"updated_at\" = ? WHERE \"id\" = ?`" + `,
		row.Balance, row.Meta, row.UpdatedAt, row.ID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) DeleteAccount(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		` + "`DELETE FROM \"accounts\" WHERE \"id\" = ?`" + `,
		id,
	); err != nil {
		return err
	}
	return tx.Commit()
}
`
	dir := t.TempDir()
	reg := norm.NewRegistry(sqlite.New())
	low := &staticLowerer{code: candidate}

	_, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir:       dir,
		SpecBytes: ledgerSpecJSON(),
		Registry:  reg,
		Lowerer:   low,
		Options:   norm.CompileOptions{Target: "sqlite", MaxAttempts: 1},
	})
	if err == nil {
		t.Fatal("expected S1b BEGIN DEFERRED candidate to be rejected")
	}
	msg := err.Error()
	if !strings.Contains(msg, "TestConcurrentDoubleSpend") || !strings.Contains(msg, "database is locked") {
		t.Fatalf("expected failure at TestConcurrentDoubleSpend with database is locked, got: %v", err)
	}
	assertNoFilesWritten(t, dir)
}

// TestS2a verifies that a candidate calling ROLLBACK with the caller's canceled
// context (instead of context.WithoutCancel(ctx)) is rejected at
// FAIL: TestCanceledContextRollback with 0 files written.
func TestS2a(t *testing.T) {
	const candidate = `package store

import (
	"context"
	"database/sql"
)

type Account struct {
	ID        string
	Balance   int64
	Meta      string
	UpdatedAt string
}

type Store struct {
	db *sql.DB
}

func NewStore(db *sql.DB) *Store {
	return &Store{db: db}
}

func (s *Store) InsertAccount(ctx context.Context, row Account) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			// BUG: passes caller's canceled ctx to ROLLBACK!
			_, _ = conn.ExecContext(ctx, "ROLLBACK")
		}
	}()

	if _, err := conn.ExecContext(ctx,
		` + "`INSERT INTO \"accounts\" (\"id\", \"balance\", \"meta\", \"updated_at\") VALUES (?, ?, ?, ?)`" + `,
		row.ID, row.Balance, row.Meta, row.UpdatedAt,
	); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx,
		` + "`INSERT INTO \"entries\" (\"id\", \"account_id\", \"delta\") VALUES (?, ?, ?)`" + `,
		row.ID+"-init", row.ID, row.Balance,
	); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

func (s *Store) GetAccountByID(ctx context.Context, id string) (Account, error) {
	var row Account
	err := s.db.QueryRowContext(ctx,
		` + "`SELECT \"id\", \"balance\", \"meta\", \"updated_at\" FROM \"accounts\" WHERE \"id\" = ?`" + `,
		id,
	).Scan(&row.ID, &row.Balance, &row.Meta, &row.UpdatedAt)
	return row, err
}

func (s *Store) ListAccounts(ctx context.Context) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx,
		` + "`SELECT \"id\", \"balance\", \"meta\", \"updated_at\" FROM \"accounts\" ORDER BY \"id\"`" + `,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var row Account
		if err := rows.Scan(&row.ID, &row.Balance, &row.Meta, &row.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Store) UpdateAccount(ctx context.Context, row Account) error {
	_, err := s.db.ExecContext(ctx,
		` + "`UPDATE \"accounts\" SET \"balance\" = ?, \"meta\" = ?, \"updated_at\" = ? WHERE \"id\" = ?`" + `,
		row.Balance, row.Meta, row.UpdatedAt, row.ID,
	)
	return err
}

func (s *Store) DeleteAccount(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx,
		` + "`DELETE FROM \"accounts\" WHERE \"id\" = ?`" + `,
		id,
	)
	return err
}
`
	dir := t.TempDir()
	reg := norm.NewRegistry(sqlite.New())
	low := &staticLowerer{code: candidate}

	_, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir:       dir,
		SpecBytes: ledgerSpecJSON(),
		Registry:  reg,
		Lowerer:   low,
		Options:   norm.CompileOptions{Target: "sqlite", MaxAttempts: 1},
	})
	if err == nil {
		t.Fatal("expected S2a canceled-context ROLLBACK candidate to be rejected")
	}
	if !strings.Contains(err.Error(), "TestCanceledContextRollback") {
		t.Fatalf("expected failure at TestCanceledContextRollback, got: %v", err)
	}
	assertNoFilesWritten(t, dir)
}

// TestS2b verifies that writing []byte into a TEXT JSON column (stored as blob)
// AND writing a non-UTC timestamp are both rejected at FAIL: TestGoldenHappyPath
// with 0 files written.
func TestS2b(t *testing.T) {
	cases := []struct {
		name      string
		insertArg string
	}{
		{
			name:      "bytes_in_json_text_column",
			insertArg: `row.ID, row.Balance, []byte(row.Meta), row.UpdatedAt`,
		},
		{
			name:      "non_utc_timestamp",
			insertArg: `row.ID, row.Balance, row.Meta, "2026-12-30T10:00:00+08:00"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			candidate := `package store

import (
	"context"
	"database/sql"
)

type Account struct {
	ID        string
	Balance   int64
	Meta      string
	UpdatedAt string
}

type Store struct {
	db *sql.DB
}

func NewStore(db *sql.DB) *Store {
	return &Store{db: db}
}

func (s *Store) withImmediateTx(ctx context.Context, fn func(context.Context, *sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK")
		}
	}()
	if err := fn(ctx, conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

func (s *Store) InsertAccount(ctx context.Context, row Account) error {
	return s.withImmediateTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx,
			` + "`INSERT INTO \"accounts\" (\"id\", \"balance\", \"meta\", \"updated_at\") VALUES (?, ?, ?, ?)`" + `,
			` + tc.insertArg + `,
		); err != nil {
			return err
		}
		_, err := conn.ExecContext(ctx,
			` + "`INSERT INTO \"entries\" (\"id\", \"account_id\", \"delta\") VALUES (?, ?, ?)`" + `,
			row.ID+"-init", row.ID, row.Balance,
		)
		return err
	})
}

func (s *Store) GetAccountByID(ctx context.Context, id string) (Account, error) {
	var row Account
	err := s.db.QueryRowContext(ctx,
		` + "`SELECT \"id\", \"balance\", \"meta\", \"updated_at\" FROM \"accounts\" WHERE \"id\" = ?`" + `,
		id,
	).Scan(&row.ID, &row.Balance, &row.Meta, &row.UpdatedAt)
	return row, err
}

func (s *Store) ListAccounts(ctx context.Context) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx,
		` + "`SELECT \"id\", \"balance\", \"meta\", \"updated_at\" FROM \"accounts\" ORDER BY \"id\"`" + `,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var row Account
		if err := rows.Scan(&row.ID, &row.Balance, &row.Meta, &row.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Store) UpdateAccount(ctx context.Context, row Account) error {
	return s.withImmediateTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx,
			` + "`UPDATE \"accounts\" SET \"balance\" = ?, \"meta\" = ?, \"updated_at\" = ? WHERE \"id\" = ?`" + `,
			row.Balance, row.Meta, row.UpdatedAt, row.ID,
		)
		return err
	})
}

func (s *Store) DeleteAccount(ctx context.Context, id string) error {
	return s.withImmediateTx(ctx, func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx,
			` + "`DELETE FROM \"accounts\" WHERE \"id\" = ?`" + `,
			id,
		)
		return err
	})
}
`
			dir := t.TempDir()
			reg := norm.NewRegistry(sqlite.New())
			low := &staticLowerer{code: candidate}

			_, err := norm.Compile(context.Background(), norm.CompileInput{
				Dir:       dir,
				SpecBytes: ledgerSpecJSON(),
				Registry:  reg,
				Lowerer:   low,
				Options:   norm.CompileOptions{Target: "sqlite", MaxAttempts: 1},
			})
			if err == nil {
				t.Fatalf("expected S2b (%s) candidate to be rejected", tc.name)
			}
			if !strings.Contains(err.Error(), "TestGoldenHappyPath") {
				t.Fatalf("expected failure at TestGoldenHappyPath, got: %v", err)
			}
			assertNoFilesWritten(t, dir)
		})
	}
}

// TestS2c verifies that panic() and forbidden imports (go-sqlite3, norm) are
// rejected at the AST gate before any database runs, with 0 files written.
func TestS2c(t *testing.T) {
	cases := []struct {
		name    string
		code    string
		wantErr string
	}{
		{
			name: "panic_call",
			code: `package store

func Broken() {
	panic("boom")
}
`,
			wantErr: "panic",
		},
		{
			name: "forbidden_go_sqlite3",
			code: `package store

import _ "github.com/mattn/go-sqlite3"

func Broken() {}
`,
			wantErr: "github.com/mattn/go-sqlite3",
		},
		{
			name: "forbidden_norm",
			code: `package store

import _ "github.com/smashweaver/norm/norm"

func Broken() {}
`,
			wantErr: "github.com/smashweaver/norm/norm",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			reg := norm.NewRegistry(sqlite.New())
			low := &staticLowerer{code: tc.code}

			_, err := norm.Compile(context.Background(), norm.CompileInput{
				Dir:       dir,
				SpecBytes: ledgerSpecJSON(),
				Registry:  reg,
				Lowerer:   low,
				Options:   norm.CompileOptions{Target: "sqlite", MaxAttempts: 1},
			})
			if err == nil {
				t.Fatalf("expected S2c (%s) candidate to be rejected", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
			assertNoFilesWritten(t, dir)
		})
	}
}

// TestS3 verifies deterministic CRUD generation for a clients table with
// nullable text, int, bool, timestamp, and blob columns compiles standalone and
// passes Day-1 + Day-2 seeded replay under -race with 0 AI calls.
func TestS3(t *testing.T) {
	day1Spec := []byte(`{
		"module": "crm",
		"targets": ["sqlite"],
		"tables": {
			"clients": {
				"columns": {
					"id": { "type": "text", "primary_key": true },
					"name": { "type": "text", "not_null": true },
					"nickname": { "type": "text" },
					"score": { "type": "int" },
					"active": { "type": "bool" },
					"meta": { "type": "json" },
					"last_seen": { "type": "timestamp" },
					"avatar": { "type": "blob" }
				}
			}
		},
		"operations": {
			"create_client": { "kind": "write", "table": "clients" },
			"get_client": { "kind": "read", "table": "clients" }
		}
	}`)

	day2Spec := []byte(`{
		"module": "crm",
		"targets": ["sqlite"],
		"tables": {
			"clients": {
				"columns": {
					"id": { "type": "text", "primary_key": true },
					"name": { "type": "text", "not_null": true },
					"nickname": { "type": "text" },
					"score": { "type": "int" },
					"active": { "type": "bool" },
					"meta": { "type": "json" },
					"last_seen": { "type": "timestamp" },
					"avatar": { "type": "blob" },
					"notes": { "type": "text" }
				}
			}
		},
		"operations": {
			"create_client": { "kind": "write", "table": "clients" },
			"get_client": { "kind": "read", "table": "clients" }
		}
	}`)

	dir := t.TempDir()
	reg := norm.NewRegistry(sqlite.New())
	low := &staticLowerer{}

	// Day 1: deterministic compile with 0 AI calls.
	rep1, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir:       dir,
		SpecBytes: day1Spec,
		Registry:  reg,
		Lowerer:   low,
		Options:   norm.CompileOptions{Target: "sqlite"},
	})
	if err != nil {
		t.Fatalf("Day-1 Compile failed: %v", err)
	}
	if rep1.UsedLowerer || low.calls != 0 {
		t.Fatalf("expected 0 AI calls on Day-1, got UsedLowerer=%t calls=%d", rep1.UsedLowerer, low.calls)
	}
	if !rep1.VerifyResult.Passed {
		t.Fatalf("expected Day-1 VerifyResult.Passed=true")
	}

	// Ensure nullable blob uses []byte directly and never sql.NullBytes.
	storeBytes, err := os.ReadFile(filepath.Join(dir, "internal", "store", "store.go"))
	if err != nil {
		t.Fatalf("read generated store.go: %v", err)
	}
	if strings.Contains(string(storeBytes), "sql.NullBytes") {
		t.Fatal("generated store.go must not use sql.NullBytes")
	}

	mig1Path := filepath.Join(dir, "migrations", "0001_init.sql")
	mig1Before, err := os.ReadFile(mig1Path)
	if err != nil {
		t.Fatalf("read 0001_init.sql: %v", err)
	}

	// Day 2: add nullable column "notes" and verify seeded replay preserves 0001_init.sql.
	rep2, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir:       dir,
		SpecBytes: day2Spec,
		Registry:  reg,
		Lowerer:   low,
		Options:   norm.CompileOptions{Target: "sqlite"},
	})
	if err != nil {
		t.Fatalf("Day-2 Compile failed: %v", err)
	}
	if rep2.UsedLowerer || low.calls != 0 {
		t.Fatalf("expected 0 AI calls on Day-2, got UsedLowerer=%t calls=%d", rep2.UsedLowerer, low.calls)
	}

	mig1After, err := os.ReadFile(mig1Path)
	if err != nil {
		t.Fatalf("re-read 0001_init.sql: %v", err)
	}
	if string(mig1Before) != string(mig1After) {
		t.Fatal("0001_init.sql must remain byte-identical after Day-2 additive migration")
	}
	if _, err := os.Stat(filepath.Join(dir, "migrations", "0002_update.sql")); err != nil {
		t.Fatalf("expected 0002_update.sql to be emitted: %v", err)
	}
}

// TestMultiTableDeterministicCRUD proves a multi-table schema with a foreign key
// compiles and passes real SQLite verification (including TestRollbackAtomicity
// falling back to PrimaryTable trigger) with 0 AI calls.
func TestMultiTableDeterministicCRUD(t *testing.T) {
	spec := []byte(`{
		"module": "billing",
		"targets": ["sqlite"],
		"tables": {
			"clients": {
				"columns": {
					"id": { "type": "text", "primary_key": true },
					"email": { "type": "text", "not_null": true, "unique": true },
					"name": { "type": "text", "not_null": true }
				}
			},
			"accounts": {
				"columns": {
					"id": { "type": "text", "primary_key": true },
					"client_id": {
						"type": "text",
						"not_null": true,
						"references": { "table": "clients", "column": "id" }
					},
					"balance": { "type": "int", "not_null": true }
				}
			}
		}
	}`)

	dir := t.TempDir()
	reg := norm.NewRegistry(sqlite.New())
	rep, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir:       dir,
		SpecBytes: spec,
		Registry:  reg,
		Options:   norm.CompileOptions{Target: "sqlite"},
	})
	if err != nil {
		t.Fatalf("multi-table deterministic Compile failed: %v", err)
	}
	if rep.UsedLowerer {
		t.Fatal("expected 0 AI calls for multi-table deterministic CRUD")
	}
	if !rep.VerifyResult.Passed {
		t.Fatal("expected VerifyResult.Passed=true")
	}
}

func TestCompositePrimaryKeyDDL(t *testing.T) {
	spec := norm.Spec{
		Module:  "membership",
		Targets: []string{"sqlite"},
		Tables: map[string]norm.Table{
			"members": {
				Columns: map[string]norm.Column{
					"org_id":  {Type: norm.TypeText, PrimaryKey: true},
					"user_id": {Type: norm.TypeText, PrimaryKey: true},
					"role":    {Type: norm.TypeText, NotNull: true},
				},
			},
		},
	}
	diff, err := norm.DiffSchema(nil, spec)
	if err != nil {
		t.Fatalf("DiffSchema: %v", err)
	}
	mig, err := sqlite.New().EmitMigration(spec, diff, 0)
	if err != nil {
		t.Fatalf("EmitMigration: %v", err)
	}
	sqlText := string(mig.Content)
	if strings.Contains(sqlText, `"org_id" TEXT PRIMARY KEY`) || strings.Contains(sqlText, `"user_id" TEXT PRIMARY KEY`) {
		t.Fatalf("expected inline PRIMARY KEY to be omitted on composite PK columns, got:\n%s", sqlText)
	}
	if !strings.Contains(sqlText, `PRIMARY KEY ("org_id", "user_id")`) {
		t.Fatalf("expected table-level composite PRIMARY KEY clause, got:\n%s", sqlText)
	}
}

func TestEmitMigrationRejectsAlterColumn(t *testing.T) {
	spec := norm.Spec{
		Module:  "crm",
		Targets: []string{"sqlite"},
		Tables: map[string]norm.Table{
			"clients": {
				Columns: map[string]norm.Column{
					"id":   {Type: norm.TypeText, PrimaryKey: true},
					"name": {Type: norm.TypeText, NotNull: true},
				},
			},
		},
	}
	oldCol := norm.Column{Type: norm.TypeText}
	newCol := norm.Column{Type: norm.TypeText, NotNull: true}
	diff := norm.SchemaDiff{
		Changes: []norm.DiffChange{
			{
				Kind:        norm.ChangeAlterColumn,
				Table:       "clients",
				Column:      "name",
				OldColumn:   &oldCol,
				NewColumn:   &newCol,
				Destructive: true,
				Detail:      "not_null false -> true",
			},
		},
	}
	_, err := sqlite.New().EmitMigration(spec, diff, 1)
	if err == nil {
		t.Fatal("expected EmitMigration to return an error on ChangeAlterColumn, got nil")
	}
	if !strings.Contains(err.Error(), "clients.name") {
		t.Fatalf("expected actionable error naming clients.name, got: %v", err)
	}
}

func TestDialectRulesIncludesContractSignatures(t *testing.T) {
	spec := norm.Spec{
		Module:  "ledger",
		Targets: []string{"sqlite"},
		Tables: map[string]norm.Table{
			"accounts": {
				Columns: map[string]norm.Column{
					"id":      {Type: norm.TypeText, PrimaryKey: true},
					"balance": {Type: norm.TypeInt, NotNull: true},
					"note":    {Type: norm.TypeText},
				},
			},
		},
		Operations: map[string]norm.Operation{
			"transfer": {
				Kind:        norm.OpWrite,
				Custom:      true,
				Tables:      []string{"accounts"},
				Description: "Move funds atomically",
				Params: []norm.Param{
					{Name: "from_id", Type: norm.TypeText, NotNull: true},
					{Name: "amount", Type: norm.TypeInt, NotNull: true},
				},
				Returns: []norm.Param{
					{Name: "new_balance", Type: norm.TypeInt, NotNull: true},
				},
			},
		},
	}
	rules := sqlite.New().DialectRules(spec)
	for _, want := range []string{
		"func NewStore(db *sql.DB) *Store",
		"type Account struct",
		"InsertAccount(ctx context.Context, row Account) error",
		"GetAccountByID(ctx context.Context, id string) (Account, error)",
		"ListAccounts(ctx context.Context) ([]Account, error)",
		"transfer",
		"from_id",
		"new_balance",
		"accounts",
	} {
		if !strings.Contains(rules, want) {
			t.Fatalf("DialectRules missing %q; got:\n%s", want, rules)
		}
	}
}

func TestUniqueAndNullableFKDeterministic(t *testing.T) {
	spec := []byte(`{
		"module": "directory",
		"targets": ["sqlite"],
		"tables": {
			"contacts": {
				"columns": {
					"id": { "type": "text", "primary_key": true },
					"email": { "type": "text", "not_null": true, "unique": true },
					"manager_id": {
						"type": "text",
						"references": { "table": "contacts", "column": "id" }
					}
				}
			}
		}
	}`)
	dir := t.TempDir()
	reg := norm.NewRegistry(sqlite.New())
	rep, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir:       dir,
		SpecBytes: spec,
		Registry:  reg,
		Options:   norm.CompileOptions{Target: "sqlite"},
	})
	if err != nil {
		t.Fatalf("unique + nullable FK Compile failed: %v", err)
	}
	if !rep.VerifyResult.Passed {
		t.Fatal("expected VerifyResult.Passed=true")
	}
}

func TestCanceledContextRollbackRejectsUnrelatedWithoutCancel(t *testing.T) {
	const candidate = `package store

import (
	"context"
	"database/sql"
)

type Account struct {
	ID        string
	Balance   int64
	Meta      string
	UpdatedAt string
}

type Store struct {
	db *sql.DB
}

func NewStore(db *sql.DB) *Store {
	return &Store{db: db}
}

// Decoy function assigning rbCtx from context.WithoutCancel in a different scope.
func unrelatedHelper(ctx context.Context) context.Context {
	rbCtx := context.WithoutCancel(ctx)
	return rbCtx
}

func (s *Store) InsertAccount(ctx context.Context, row Account) error {
	_ = unrelatedHelper(ctx)
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	rbCtx := ctx // BUG: shadows unrelatedHelper's rbCtx with caller ctx!
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(rbCtx, "ROLLBACK")
		}
	}()
	if _, err := conn.ExecContext(ctx,
		` + "`INSERT INTO \"accounts\" (\"id\", \"balance\", \"meta\", \"updated_at\") VALUES (?, ?, ?, ?)`" + `,
		row.ID, row.Balance, row.Meta, row.UpdatedAt,
	); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

func (s *Store) GetAccountByID(ctx context.Context, id string) (Account, error) {
	var row Account
	err := s.db.QueryRowContext(ctx,
		` + "`SELECT \"id\", \"balance\", \"meta\", \"updated_at\" FROM \"accounts\" WHERE \"id\" = ?`" + `,
		id,
	).Scan(&row.ID, &row.Balance, &row.Meta, &row.UpdatedAt)
	return row, err
}

func (s *Store) ListAccounts(ctx context.Context) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx,
		` + "`SELECT \"id\", \"balance\", \"meta\", \"updated_at\" FROM \"accounts\" ORDER BY \"id\"`" + `,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var row Account
		if err := rows.Scan(&row.ID, &row.Balance, &row.Meta, &row.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
`
	dir := t.TempDir()
	reg := norm.NewRegistry(sqlite.New())
	low := &staticLowerer{code: candidate}
	_, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir:       dir,
		SpecBytes: ledgerSpecJSON(),
		Registry:  reg,
		Lowerer:   low,
		Options:   norm.CompileOptions{Target: "sqlite", MaxAttempts: 1},
	})
	if err == nil {
		t.Fatal("expected candidate with shadowed rbCtx to be rejected at TestCanceledContextRollback")
	}
	if !strings.Contains(err.Error(), "TestCanceledContextRollback") {
		t.Fatalf("expected failure at TestCanceledContextRollback, got: %v", err)
	}
	assertNoFilesWritten(t, dir)
}
