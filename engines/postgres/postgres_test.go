package postgres_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/smashweaver/norm/engines/postgres"
	"github.com/smashweaver/norm/norm"
)

// sharedEngine is the single engine for this package; TestMain closes it so
// no embedded PostgreSQL process survives the test binary.
var sharedEngine = postgres.New()

func TestMain(m *testing.M) {
	code := m.Run()
	_ = sharedEngine.Close()
	os.Exit(code)
}

type staticPairedLowerer struct {
	code  string
	proc  string
	calls int
}

func (l *staticPairedLowerer) Lower(_ context.Context, _ norm.LowerRequest) (norm.LowerResult, error) {
	l.calls++
	return norm.LowerResult{StoreGo: []byte(l.code), ProcSQL: []byte(l.proc), Model: "test-static"}, nil
}

func pgLedgerSpecJSON() []byte {
	return []byte(`{
		"module": "ledger",
		"targets": ["postgres"],
		"tables": {
			"accounts": {
				"columns": {
					"id": { "type": "text", "primary_key": true, "not_null": true },
					"balance_cents": { "type": "int", "not_null": true }
				}
			},
			"entries": {
				"columns": {
					"id": { "type": "text", "primary_key": true, "not_null": true },
					"account_id": { "type": "text", "not_null": true, "references": { "table": "accounts", "column": "id" } },
					"delta": { "type": "int", "not_null": true }
				}
			}
		},
		"operations": {
			"transfer": {
				"kind": "write",
				"custom": true,
				"tables": ["accounts", "entries"],
				"description": "Transfer funds atomically",
				"params": [
					{ "name": "from_account", "type": "text", "not_null": true },
					{ "name": "to_account", "type": "text", "not_null": true },
					{ "name": "amount", "type": "int", "not_null": true }
				],
				"returns": [ { "name": "ok", "type": "bool", "not_null": true } ],
				"errors": ["insufficient_funds", "account_not_found", "same_account", "invalid_amount"]
			}
		}
	}`)
}

const pgBaselineHead = `package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

type Account struct {
	ID           string
	BalanceCents int64
}

type Entry struct {
	ID        string
	AccountID string
	Delta     int64
}

type Store struct {
	db *sql.DB
}

func NewStore(db *sql.DB) *Store {
	return &Store{db: db}
}

`

const pgInsertGood = `func (s *Store) InsertAccount(ctx context.Context, row Account) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin insert accounts: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO \"accounts\" (\"balance_cents\", \"id\") VALUES ($1, $2)", row.BalanceCents, row.ID); err != nil {
		return fmt.Errorf("insert accounts: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit insert accounts: %w", err)
	}
	return nil
}

`

const pgInsertNoTx = `func (s *Store) InsertAccount(ctx context.Context, row Account) error {
	if _, err := s.db.ExecContext(ctx, "INSERT INTO \"accounts\" (\"balance_cents\", \"id\") VALUES ($1, $2)", row.BalanceCents, row.ID); err != nil {
		return fmt.Errorf("insert accounts: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, "INSERT INTO \"entries\" (\"account_id\", \"delta\", \"id\") VALUES ($1, $2, $3)", row.ID, row.BalanceCents, row.ID+"-init"); err != nil {
		return fmt.Errorf("insert entries: %w", err)
	}
	return nil
}

`

const pgBaselineRest = `func (s *Store) GetAccountByID(ctx context.Context, id string) (Account, error) {
	var row Account
	err := s.db.QueryRowContext(ctx, "SELECT \"balance_cents\", \"id\" FROM \"accounts\" WHERE \"id\" = $1", id).Scan(&row.BalanceCents, &row.ID)
	return row, err
}

func (s *Store) ListAccounts(ctx context.Context) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT \"balance_cents\", \"id\" FROM \"accounts\" ORDER BY \"id\"")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var row Account
		if err := rows.Scan(&row.BalanceCents, &row.ID); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) UpdateAccount(ctx context.Context, row Account) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, "UPDATE \"accounts\" SET \"balance_cents\" = $1 WHERE \"id\" = $2", row.BalanceCents, row.ID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}

func (s *Store) DeleteAccount(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, "DELETE FROM \"accounts\" WHERE \"id\" = $1", id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}

func (s *Store) InsertEntry(ctx context.Context, row Entry) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO \"entries\" (\"account_id\", \"delta\", \"id\") VALUES ($1, $2, $3)", row.AccountID, row.Delta, row.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) GetEntryByID(ctx context.Context, id string) (Entry, error) {
	var row Entry
	err := s.db.QueryRowContext(ctx, "SELECT \"account_id\", \"delta\", \"id\" FROM \"entries\" WHERE \"id\" = $1", id).Scan(&row.AccountID, &row.Delta, &row.ID)
	return row, err
}

func (s *Store) ListEntries(ctx context.Context) ([]Entry, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT \"account_id\", \"delta\", \"id\" FROM \"entries\" ORDER BY \"id\"")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var row Entry
		if err := rows.Scan(&row.AccountID, &row.Delta, &row.ID); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) UpdateEntry(ctx context.Context, row Entry) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, "UPDATE \"entries\" SET \"account_id\" = $1, \"delta\" = $2 WHERE \"id\" = $3", row.AccountID, row.Delta, row.ID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}

func (s *Store) DeleteEntry(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, "DELETE FROM \"entries\" WHERE \"id\" = $1", id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}

var ErrInsufficientFunds = errors.New("insufficient funds")

var ErrAccountNotFound = errors.New("account not found")

var ErrSameAccount = errors.New("same account")

var ErrInvalidAmount = errors.New("invalid amount")

type sqlStater interface {
	SQLState() string
}

`

const pgTransferGood = `func (s *Store) Transfer(ctx context.Context, fromAccount string, toAccount string, amount int64) (string, error) {
	var payload string
	err := s.db.QueryRowContext(ctx, "SELECT transfer_funds($1, $2, $3)", fromAccount, toAccount, amount).Scan(&payload)
	if err != nil {
		var st sqlStater
		if errors.As(err, &st) {
			switch st.SQLState() {
			case "N0001":
				return "", ErrInsufficientFunds
			case "N0002":
				return "", ErrAccountNotFound
			case "N0003":
				return "", ErrSameAccount
			case "N0004":
				return "", ErrInvalidAmount
			}
		}
		return "", err
	}
	return payload, nil
}
`

const pgTransferOrchestrated = `func (s *Store) Transfer(ctx context.Context, fromAccount string, toAccount string, amount int64) (string, error) {
	if amount <= 0 {
		return "", ErrInvalidAmount
	}
	if fromAccount == toAccount {
		return "", ErrSameAccount
	}
	low, high := fromAccount, toAccount
	if high < low {
		low, high = high, low
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	balances := map[string]int64{}
	for _, id := range []string{low, high} {
		var bal int64
		err := tx.QueryRowContext(ctx, "SELECT \"balance_cents\" FROM \"accounts\" WHERE \"id\" = $1 FOR UPDATE", id).Scan(&bal)
		if err != nil {
			if err == sql.ErrNoRows {
				return "", ErrAccountNotFound
			}
			return "", err
		}
		balances[id] = bal
	}
	if balances[fromAccount] < amount {
		return "", ErrInsufficientFunds
	}
	if _, err := tx.ExecContext(ctx, "UPDATE \"accounts\" SET \"balance_cents\" = \"balance_cents\" - $1 WHERE \"id\" = $2", amount, fromAccount); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE \"accounts\" SET \"balance_cents\" = \"balance_cents\" + $1 WHERE \"id\" = $2", amount, toAccount); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return "{\"ok\":true}", nil
}
`

func ledgerCandidate(insert, transfer string) string {
	return pgBaselineHead + insert + pgBaselineRest + transfer
}

// pgTransferBeginTxWrapper wraps the single stored-function call in
// BeginTx + Commit (3 round trips), violating Rule 3 for stored-function
// wrappers.
const pgTransferBeginTxWrapper = `func (s *Store) Transfer(ctx context.Context, fromAccount string, toAccount string, amount int64) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin transfer wrapper: %w", err)
	}
	defer tx.Rollback()
	var payload string
	if err := tx.QueryRowContext(ctx, "SELECT transfer_funds($1, $2, $3)", fromAccount, toAccount, amount).Scan(&payload); err != nil {
		var st sqlStater
		if errors.As(err, &st) {
			switch st.SQLState() {
			case "N0001":
				return "", ErrInsufficientFunds
			case "N0002":
				return "", ErrAccountNotFound
			case "N0003":
				return "", ErrSameAccount
			case "N0004":
				return "", ErrInvalidAmount
			}
		}
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit transfer wrapper: %w", err)
	}
	return payload, nil
}
`

const pgProcGood = `CREATE OR REPLACE FUNCTION transfer_funds(from_account TEXT, to_account TEXT, amount BIGINT) RETURNS JSONB AS $$
DECLARE
    rec RECORD;
    from_found BOOLEAN := false;
    to_found BOOLEAN := false;
    from_balance BIGINT;
BEGIN
    IF amount <= 0 THEN
        RAISE EXCEPTION 'invalid amount' USING ERRCODE = 'N0004';
    END IF;
    IF from_account = to_account THEN
        RAISE EXCEPTION 'same account' USING ERRCODE = 'N0003';
    END IF;
    FOR rec IN SELECT id, balance_cents FROM accounts WHERE id IN (from_account, to_account) ORDER BY id FOR UPDATE LOOP
        IF rec.id = from_account THEN
            from_found := true;
            from_balance := rec.balance_cents;
        ELSIF rec.id = to_account THEN
            to_found := true;
        END IF;
    END LOOP;
    IF NOT from_found OR NOT to_found THEN
        RAISE EXCEPTION 'account not found' USING ERRCODE = 'N0002';
    END IF;
    IF from_balance < amount THEN
        RAISE EXCEPTION 'insufficient funds' USING ERRCODE = 'N0001';
    END IF;
    UPDATE accounts SET balance_cents = balance_cents - amount WHERE id = from_account;
    UPDATE accounts SET balance_cents = balance_cents + amount WHERE id = to_account;
    RETURN jsonb_build_object('ok', true);
END;
$$ LANGUAGE plpgsql;
`

const pgProcV2 = `CREATE OR REPLACE FUNCTION transfer_funds(from_account TEXT, to_account TEXT, amount BIGINT) RETURNS JSONB AS $$
DECLARE
    rec RECORD;
    from_found BOOLEAN := false;
    to_found BOOLEAN := false;
    from_balance BIGINT;
BEGIN
    IF amount <= 0 THEN
        RAISE EXCEPTION 'invalid amount' USING ERRCODE = 'N0004';
    END IF;
    IF from_account = to_account THEN
        RAISE EXCEPTION 'same account' USING ERRCODE = 'N0003';
    END IF;
    FOR rec IN SELECT id, balance_cents FROM accounts WHERE id IN (from_account, to_account) ORDER BY id FOR UPDATE LOOP
        IF rec.id = from_account THEN
            from_found := true;
            from_balance := rec.balance_cents;
        ELSIF rec.id = to_account THEN
            to_found := true;
        END IF;
    END LOOP;
    IF NOT from_found OR NOT to_found THEN
        RAISE EXCEPTION 'account not found' USING ERRCODE = 'N0002';
    END IF;
    IF from_balance < amount THEN
        RAISE EXCEPTION 'insufficient funds' USING ERRCODE = 'N0001';
    END IF;
    UPDATE accounts SET balance_cents = balance_cents - amount WHERE id = from_account;
    UPDATE accounts SET balance_cents = balance_cents + amount WHERE id = to_account;
    RETURN jsonb_build_object('ok', true, 'version', 2);
END;
$$ LANGUAGE plpgsql;
`

const pgProcUnsorted = `CREATE OR REPLACE FUNCTION transfer_funds(from_account TEXT, to_account TEXT, amount BIGINT) RETURNS JSONB AS $$
DECLARE
    from_balance BIGINT;
    to_id TEXT;
BEGIN
    IF amount <= 0 THEN
        RAISE EXCEPTION 'invalid amount' USING ERRCODE = 'N0004';
    END IF;
    IF from_account = to_account THEN
        RAISE EXCEPTION 'same account' USING ERRCODE = 'N0003';
    END IF;
    SELECT balance_cents INTO from_balance FROM accounts WHERE id = from_account FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'account not found' USING ERRCODE = 'N0002';
    END IF;
    PERFORM pg_sleep(0.03);
    SELECT id INTO to_id FROM accounts WHERE id = to_account FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'account not found' USING ERRCODE = 'N0002';
    END IF;
    IF from_balance < amount THEN
        RAISE EXCEPTION 'insufficient funds' USING ERRCODE = 'N0001';
    END IF;
    UPDATE accounts SET balance_cents = balance_cents - amount WHERE id = from_account;
    UPDATE accounts SET balance_cents = balance_cents + amount WHERE id = to_account;
    RETURN jsonb_build_object('ok', true);
END;
$$ LANGUAGE plpgsql;
`

const pgProcP0001 = `CREATE OR REPLACE FUNCTION transfer_funds(from_account TEXT, to_account TEXT, amount BIGINT) RETURNS JSONB AS $$
DECLARE
    rec RECORD;
    from_found BOOLEAN := false;
    to_found BOOLEAN := false;
    from_balance BIGINT;
BEGIN
    IF amount <= 0 THEN
        RAISE EXCEPTION 'invalid amount' USING ERRCODE = 'N0004';
    END IF;
    IF from_account = to_account THEN
        RAISE EXCEPTION 'same account' USING ERRCODE = 'N0003';
    END IF;
    FOR rec IN SELECT id, balance_cents FROM accounts WHERE id IN (from_account, to_account) ORDER BY id FOR UPDATE LOOP
        IF rec.id = from_account THEN
            from_found := true;
            from_balance := rec.balance_cents;
        ELSIF rec.id = to_account THEN
            to_found := true;
        END IF;
    END LOOP;
    IF NOT from_found OR NOT to_found THEN
        RAISE EXCEPTION 'account not found' USING ERRCODE = 'N0002';
    END IF;
    IF from_balance < amount THEN
        RAISE EXCEPTION 'insufficient funds' USING ERRCODE = 'P0001';
    END IF;
    UPDATE accounts SET balance_cents = balance_cents - amount WHERE id = from_account;
    UPDATE accounts SET balance_cents = balance_cents + amount WHERE id = to_account;
    RETURN jsonb_build_object('ok', true);
END;
$$ LANGUAGE plpgsql;
`

func assertNoFilesWrittenPG(t *testing.T, dir string) {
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

// assertRejectedAt asserts the compile error names the exact sandbox test
// that rejected the candidate AND carries at least one of the specific
// diagnostic reasons, so a rejection at the right test for the wrong
// reason still fails the assertion.
func assertRejectedAt(t *testing.T, err error, wantTest string, wantReasons ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected rejection at %s, got nil error", wantTest)
	}
	msg := err.Error()
	if !strings.Contains(msg, wantTest) {
		t.Fatalf("expected failure at %s, got: %v", wantTest, err)
	}
	for _, want := range wantReasons {
		if strings.Contains(msg, want) {
			return
		}
	}
	t.Fatalf("expected %s diagnostic mentioning one of %v, got: %v", wantTest, wantReasons, err)
}

// TestP1a: no-transaction multi-table candidate rejected at TestRollbackAtomicity.
func TestP1a(t *testing.T) {
	dir := t.TempDir()
	reg := norm.NewRegistry(sharedEngine)
	low := &staticPairedLowerer{code: ledgerCandidate(pgInsertNoTx, pgTransferGood), proc: pgProcGood}
	_, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, SpecBytes: pgLedgerSpecJSON(), Registry: reg, Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres", MaxAttempts: 1},
	})
	if err == nil {
		t.Fatal("expected P1a no-transaction candidate to be rejected")
	}
	assertRejectedAt(t, err, "TestRollbackAtomicity", "rollback atomicity violated")
	assertNoFilesWrittenPG(t, dir)
}

// TestP1b: unsorted row locking rejected deterministically at
// TestConcurrentBidirectionalNoDeadlock (deadlock detected / 40P01).
func TestP1b(t *testing.T) {
	dir := t.TempDir()
	reg := norm.NewRegistry(sharedEngine)
	low := &staticPairedLowerer{code: ledgerCandidate(pgInsertGood, pgTransferGood), proc: pgProcUnsorted}
	_, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, SpecBytes: pgLedgerSpecJSON(), Registry: reg, Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres", MaxAttempts: 1},
	})
	if err == nil {
		t.Fatal("expected P1b unsorted-locking candidate to be rejected")
	}
	assertRejectedAt(t, err, "TestConcurrentBidirectionalNoDeadlock", "deadlock detected", "40P01")
	assertNoFilesWrittenPG(t, dir)
}

// TestR1: multi-round-trip Go-orchestrated candidate rejected at TestSingleRoundTrip.
func TestR1(t *testing.T) {
	t.Run("multi_round_trip_orchestrated", func(t *testing.T) {
		dir := t.TempDir()
		reg := norm.NewRegistry(sharedEngine)
		low := &staticPairedLowerer{code: ledgerCandidate(pgInsertGood, pgTransferOrchestrated), proc: ""}
		_, err := norm.Compile(context.Background(), norm.CompileInput{
			Dir: dir, SpecBytes: pgLedgerSpecJSON(), Registry: reg, Lowerer: low,
			Options: norm.CompileOptions{Target: "postgres", MaxAttempts: 1},
		})
		assertRejectedAt(t, err, "TestSingleRoundTrip", "single round-trip violated", "roundTrips=")
		assertNoFilesWrittenPG(t, dir)
	})

	// Regression: a stored-function wrapper that wraps the single
	// SELECT transfer_funds(...) call in BeginTx + Commit performs 3 round
	// trips (Begin + SELECT + Commit) and must be rejected at
	// TestSingleRoundTrip with roundTrips=3 — not silently reported as 1.
	t.Run("begin_tx_wrapper_3_round_trips", func(t *testing.T) {
		dir := t.TempDir()
		reg := norm.NewRegistry(sharedEngine)
		low := &staticPairedLowerer{code: ledgerCandidate(pgInsertGood, pgTransferBeginTxWrapper), proc: pgProcGood}
		_, err := norm.Compile(context.Background(), norm.CompileInput{
			Dir: dir, SpecBytes: pgLedgerSpecJSON(), Registry: reg, Lowerer: low,
			Options: norm.CompileOptions{Target: "postgres", MaxAttempts: 1},
		})
		assertRejectedAt(t, err, "TestSingleRoundTrip", "single round-trip violated", "roundTrips=")
		if !strings.Contains(err.Error(), "roundTrips=3") {
			t.Fatalf("expected BeginTx + SELECT transfer_funds + Commit to report roundTrips=3, got: %v", err)
		}
		assertNoFilesWrittenPG(t, dir)
	})
}

// TestR3a: PL/pgSQL raising unmapped P0001 rejected at TestSQLStateErrorMapping.
func TestR3a(t *testing.T) {
	dir := t.TempDir()
	reg := norm.NewRegistry(sharedEngine)
	low := &staticPairedLowerer{code: ledgerCandidate(pgInsertGood, pgTransferGood), proc: pgProcP0001}
	_, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, SpecBytes: pgLedgerSpecJSON(), Registry: reg, Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres", MaxAttempts: 1},
	})
	if err == nil {
		t.Fatal("expected R3a unmapped P0001 candidate to be rejected")
	}
	assertRejectedAt(t, err, "TestSQLStateErrorMapping", "ErrInsufficientFunds", "P0001", "insufficient_funds")
	assertNoFilesWrittenPG(t, dir)
}

// TestR3b: pgconn import / panic() rejected at AST gate before DB runs.
func TestR3b(t *testing.T) {
	cases := []struct {
		name    string
		code    string
		wantErr string
	}{
		{
			name:    "pgconn_import",
			code:    "package store\n\nimport _ \"github.com/jackc/pgx/v5/pgconn\"\n\nfunc Broken() {}\n",
			wantErr: "github.com/jackc/pgx/v5/pgconn",
		},
		{
			name:    "panic_call",
			code:    "package store\n\nfunc Broken() {\n\tpanic(\"boom\")\n}\n",
			wantErr: "panic",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			reg := norm.NewRegistry(sharedEngine)
			low := &staticPairedLowerer{code: tc.code}
			_, err := norm.Compile(context.Background(), norm.CompileInput{
				Dir: dir, SpecBytes: pgLedgerSpecJSON(), Registry: reg, Lowerer: low,
				Options: norm.CompileOptions{Target: "postgres", MaxAttempts: 1},
			})
			if err == nil {
				t.Fatalf("expected R3b (%s) candidate to be rejected", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
			assertNoFilesWrittenPG(t, dir)
		})
	}
}

// pgGoldenUpdateSpec exercises the golden happy-path update on json and
// timestamp columns: their update values must be valid JSON and RFC3339 UTC
// timestamps, otherwise the UPDATE (jsonb / timestamptz parse) fails.
const pgGoldenUpdateSpec = `{
	"module": "eventlog",
	"targets": ["postgres"],
	"tables": {
		"events": {
			"columns": {
				"id": { "type": "text", "primary_key": true, "not_null": true },
				"meta": { "type": "json", "not_null": true },
				"seen_at": { "type": "timestamp", "not_null": true }
			}
		},
		"pings": {
			"columns": {
				"id": { "type": "text", "primary_key": true, "not_null": true },
				"sent_at": { "type": "timestamp", "not_null": true }
			}
		}
	}
}`

// TestGoldenJSONTimestampUpdateRoundTrip: TestGoldenHappyPath updates the
// events.meta jsonb column (first updatable by type preference) and the
// pings.sent_at timestamptz column with valid JSON / RFC3339 UTC values and
// asserts updated-column fidelity on the read-back row.
func TestGoldenJSONTimestampUpdateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	reg := norm.NewRegistry(sharedEngine)
	low := &staticPairedLowerer{}
	rep, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, SpecBytes: []byte(pgGoldenUpdateSpec), Registry: reg, Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres"},
	})
	if err != nil {
		t.Fatalf("expected golden update round-trip on json/timestamp columns to pass, got: %v", err)
	}
	if !rep.VerifyResult.Passed {
		t.Fatalf("expected VerifyResult.Passed=true, got: %+v", rep.VerifyResult)
	}
}

// pgCloseWaitSpec is the minimal deterministic spec used by
// TestCloseWaitsForInFlightVerify.
const pgCloseWaitSpec = `{
	"module": "widgets",
	"targets": ["postgres"],
	"tables": {
		"widgets": {
			"columns": {
				"id": { "type": "text", "primary_key": true, "not_null": true },
				"name": { "type": "text", "not_null": true }
			}
		}
	}
}`

// waitForVerifySandboxDir blocks until the in-flight Verify has created its
// ephemeral sandbox module directory, which happens only after the shared
// embedded PostgreSQL instance is up and its DSN was captured.
func waitForVerifySandboxDir(t *testing.T) {
	t.Helper()
	pattern := filepath.Join(os.TempDir(), "norm-postgres-verify-*")
	deadline := time.Now().Add(120 * time.Second)
	for {
		if matches, _ := filepath.Glob(pattern); len(matches) > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("verify sandbox module dir never appeared; Verify never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestCloseWaitsForInFlightVerify proves Close does not stop the embedded
// PostgreSQL instance, clear its port, or remove its runtime dir while a
// Verify is still running: Close waits for in-flight Verify calls, and the
// sandbox port is only ever read under e.mu.
func TestCloseWaitsForInFlightVerify(t *testing.T) {
	engine := postgres.New()
	defer func() { _ = engine.Close() }()
	reg := norm.NewRegistry(engine)
	low := &staticPairedLowerer{}

	dir := t.TempDir()
	type compileResult struct {
		report norm.CompileReport
		err    error
	}
	done := make(chan compileResult, 1)
	go func() {
		report, err := norm.Compile(context.Background(), norm.CompileInput{
			Dir: dir, SpecBytes: []byte(pgCloseWaitSpec), Registry: reg, Lowerer: low,
			Options: norm.CompileOptions{Target: "postgres"},
		})
		done <- compileResult{report: report, err: err}
	}()

	waitForVerifySandboxDir(t)

	// Close concurrently with the in-flight Verify.
	if err := engine.Close(); err != nil {
		t.Fatalf("Close during in-flight Verify must wait and succeed cleanly: %v", err)
	}
	res := <-done
	if res.err != nil {
		t.Fatalf("Verify must complete cleanly despite concurrent Close: %v", res.err)
	}
	if !res.report.VerifyResult.Passed {
		t.Fatalf("expected in-flight Verify to pass, got: %+v", res.report.VerifyResult)
	}
}

const pgLedgerSpecV2JSON = `{
	"module": "ledger",
	"targets": ["postgres"],
	"tables": {
		"accounts": {
			"columns": {
				"id": { "type": "text", "primary_key": true, "not_null": true },
				"balance_cents": { "type": "int", "not_null": true }
			}
		},
		"entries": {
			"columns": {
				"id": { "type": "text", "primary_key": true, "not_null": true },
				"account_id": { "type": "text", "not_null": true, "references": { "table": "accounts", "column": "id" } },
				"delta": { "type": "int", "not_null": true }
			}
		}
	},
	"operations": {
		"transfer": {
			"kind": "write",
			"custom": true,
			"tables": ["accounts", "entries"],
			"description": "Transfer funds atomically v2",
			"params": [
				{ "name": "from_account", "type": "text", "not_null": true },
				{ "name": "to_account", "type": "text", "not_null": true },
				{ "name": "amount", "type": "int", "not_null": true }
			],
			"returns": [ { "name": "ok", "type": "bool", "not_null": true } ],
			"errors": ["insufficient_funds", "account_not_found", "same_account", "invalid_amount"]
		}
	}
}`

// TestR5_Day2ProcEvolution: paired V1 followed by Day-2 V2 update_procs passes
// seeded replay, leaves 0001/0002 byte-identical, verifies offline.
func TestR5_Day2ProcEvolution(t *testing.T) {
	dir := t.TempDir()
	reg := norm.NewRegistry(sharedEngine)
	stage := 1
	low2 := &switchLowerer{stage: &stage, good: ledgerCandidate(pgInsertGood, pgTransferGood)}

	rep1, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, SpecBytes: pgLedgerSpecJSON(), Registry: reg, Lowerer: low2,
		Options: norm.CompileOptions{Target: "postgres", MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("Day-1 paired Compile failed: %v", err)
	}
	if !rep1.VerifyResult.Passed {
		t.Fatal("expected Day-1 VerifyResult.Passed=true")
	}
	mig1Before, err := os.ReadFile(filepath.Join(dir, "migrations", "0001_init.sql"))
	if err != nil {
		t.Fatalf("read 0001_init.sql: %v", err)
	}
	mig2Before, err := os.ReadFile(filepath.Join(dir, "migrations", "0002_procs.sql"))
	if err != nil {
		t.Fatalf("read 0002_procs.sql: %v", err)
	}

	stage = 2
	rep2, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, SpecBytes: []byte(pgLedgerSpecV2JSON), Registry: reg, Lowerer: low2,
		Options: norm.CompileOptions{Target: "postgres", MaxAttempts: 1},
	})
	if err != nil {
		t.Fatalf("Day-2 paired Compile failed: %v", err)
	}
	if !rep2.VerifyResult.Passed {
		t.Fatal("expected Day-2 VerifyResult.Passed=true")
	}
	mig1After, err := os.ReadFile(filepath.Join(dir, "migrations", "0001_init.sql"))
	if err != nil {
		t.Fatalf("re-read 0001_init.sql: %v", err)
	}
	mig2After, err := os.ReadFile(filepath.Join(dir, "migrations", "0002_procs.sql"))
	if err != nil {
		t.Fatalf("re-read 0002_procs.sql: %v", err)
	}
	if string(mig1Before) != string(mig1After) {
		t.Fatal("0001_init.sql must remain byte-identical after Day-2 proc evolution")
	}
	if string(mig2Before) != string(mig2After) {
		t.Fatal("0002_procs.sql must remain byte-identical after Day-2 proc evolution")
	}
	if _, err := os.Stat(filepath.Join(dir, "migrations", "0003_update_procs.sql")); err != nil {
		t.Fatalf("expected 0003_update_procs.sql: %v", err)
	}

	// VerifyCommitted reads the committed norm.jsonc from Dir, so persist the
	// Day-2 spec exactly as a developer would have it on disk.
	if err := os.WriteFile(filepath.Join(dir, "norm.jsonc"), []byte(pgLedgerSpecV2JSON), 0o644); err != nil {
		t.Fatalf("write day-2 norm.jsonc: %v", err)
	}

	if err := norm.VerifyCommitted(context.Background(), norm.VerifyInput{
		Dir: dir, Registry: reg, Target: "postgres",
	}); err != nil {
		t.Fatalf("VerifyCommitted failed: %v", err)
	}
}

type switchLowerer struct {
	stage *int
	good  string
}

func (l *switchLowerer) Lower(_ context.Context, _ norm.LowerRequest) (norm.LowerResult, error) {
	proc := pgProcGood
	if *l.stage == 2 {
		proc = pgProcV2
	}
	return norm.LowerResult{StoreGo: []byte(l.good), ProcSQL: []byte(proc), Model: "test-switch"}, nil
}

const pgP3SpecDay1 = `{
	"module": "crm",
	"targets": ["postgres"],
	"tables": {
		"clients": {
			"columns": {
				"id": { "type": "text", "primary_key": true, "not_null": true },
				"name": { "type": "text", "not_null": true },
				"active": { "type": "bool", "not_null": true },
				"meta": { "type": "json", "not_null": true },
				"updated_at": { "type": "timestamp", "not_null": true },
				"data": { "type": "blob", "not_null": true },
				"nickname": { "type": "text" },
				"score": { "type": "int" },
				"flag": { "type": "bool" },
				"payload": { "type": "json" },
				"seen_at": { "type": "timestamp" },
				"avatar": { "type": "blob" }
			}
		},
		"accounts": {
			"columns": {
				"id": { "type": "text", "primary_key": true, "not_null": true },
				"client_id": { "type": "text", "not_null": true, "references": { "table": "clients", "column": "id" } },
				"balance": { "type": "int", "not_null": true },
				"memo": { "type": "text" }
			}
		}
	}
}`

const pgP3SpecDay2 = `{
	"module": "crm",
	"targets": ["postgres"],
	"tables": {
		"clients": {
			"columns": {
				"id": { "type": "text", "primary_key": true, "not_null": true },
				"name": { "type": "text", "not_null": true },
				"active": { "type": "bool", "not_null": true },
				"meta": { "type": "json", "not_null": true },
				"updated_at": { "type": "timestamp", "not_null": true },
				"data": { "type": "blob", "not_null": true },
				"nickname": { "type": "text" },
				"score": { "type": "int" },
				"flag": { "type": "bool" },
				"payload": { "type": "json" },
				"seen_at": { "type": "timestamp" },
				"avatar": { "type": "blob" },
				"notes": { "type": "text" }
			}
		},
		"accounts": {
			"columns": {
				"id": { "type": "text", "primary_key": true, "not_null": true },
				"client_id": { "type": "text", "not_null": true, "references": { "table": "clients", "column": "id" } },
				"balance": { "type": "int", "not_null": true },
				"memo": { "type": "text" }
			}
		}
	}
}`

// TestP3_DeterministicCRUDAndDay2: multi-table deterministic PostgreSQL CRUD
// (all six types, nullable and required) passes Day-1 + Day-2 seeded replay.
func TestP3_DeterministicCRUDAndDay2(t *testing.T) {
	dir := t.TempDir()
	reg := norm.NewRegistry(sharedEngine)
	low := &staticPairedLowerer{}

	rep1, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, SpecBytes: []byte(pgP3SpecDay1), Registry: reg, Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres"},
	})
	if err != nil {
		t.Fatalf("Day-1 deterministic Compile failed: %v", err)
	}
	if rep1.UsedLowerer || low.calls != 0 {
		t.Fatalf("expected 0 AI calls on Day-1, got UsedLowerer=%t calls=%d", rep1.UsedLowerer, low.calls)
	}
	if !rep1.VerifyResult.Passed {
		t.Fatal("expected Day-1 VerifyResult.Passed=true")
	}
	mig1Before, err := os.ReadFile(filepath.Join(dir, "migrations", "0001_init.sql"))
	if err != nil {
		t.Fatalf("read 0001_init.sql: %v", err)
	}

	rep2, err := norm.Compile(context.Background(), norm.CompileInput{
		Dir: dir, SpecBytes: []byte(pgP3SpecDay2), Registry: reg, Lowerer: low,
		Options: norm.CompileOptions{Target: "postgres"},
	})
	if err != nil {
		t.Fatalf("Day-2 deterministic Compile failed: %v", err)
	}
	if rep2.UsedLowerer || low.calls != 0 {
		t.Fatalf("expected 0 AI calls on Day-2, got UsedLowerer=%t calls=%d", rep2.UsedLowerer, low.calls)
	}
	mig1After, err := os.ReadFile(filepath.Join(dir, "migrations", "0001_init.sql"))
	if err != nil {
		t.Fatalf("re-read 0001_init.sql: %v", err)
	}
	if string(mig1Before) != string(mig1After) {
		t.Fatal("0001_init.sql must remain byte-identical after Day-2")
	}
	if _, err := os.Stat(filepath.Join(dir, "migrations", "0002_update.sql")); err != nil {
		t.Fatalf("expected 0002_update.sql: %v", err)
	}
}
