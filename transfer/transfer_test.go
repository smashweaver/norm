package transfer

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"math/big"
	"math/rand"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fergusstrange/embedded-postgres"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/mattn/go-sqlite3"

	"github.com/smashweaver/norm/norm"
)

var pgDSN string

func TestMain(m *testing.M) {
	code := runTestMain(m)
	os.Exit(code)
}

func runTestMain(m *testing.M) int {
	cacheDir := os.Getenv("NORM_EPG_CACHE")
	if cacheDir == "" {
		if userCache, err := os.UserCacheDir(); err == nil && userCache != "" {
			cacheDir = filepath.Join(userCache, "norm", "epg-cache")
		} else {
			cacheDir = filepath.Join(os.TempDir(), "norm-epg-cache")
		}
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "mkdir epg cache %s: %v\n", cacheDir, err)
		return 1
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintf(os.Stderr, "pick free postgres port: %v\n", err)
		return 1
	}
	port := uint32(ln.Addr().(*net.TCPAddr).Port)
	_ = ln.Close()

	runDir, err := os.MkdirTemp("", "norm-epg-transfer-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mkdir postgres run dir: %v\n", err)
		return 1
	}

	config := embeddedpostgres.DefaultConfig().
		Version(embeddedpostgres.V18).
		Port(port).
		RuntimePath(filepath.Join(runDir, "runtime")).
		DataPath(filepath.Join(runDir, "data")).
		CachePath(cacheDir).
		StartParameters(map[string]string{"deadlock_timeout": "50ms"}).
		StartTimeout(2 * time.Minute).
		Logger(io.Discard)

	epg := embeddedpostgres.NewDatabase(config)
	if err := epg.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "start embedded postgres 18: %v\n", err)
		_ = os.RemoveAll(runDir)
		return 1
	}

	pgDSN = fmt.Sprintf("postgres://postgres:postgres@127.0.0.1:%d/postgres?sslmode=disable", port)

	// Register a stdlib-only counting driver wrapper around pgx so tests can
	// count the exact number of statement executions (round trips).
	probe, err := sql.Open("pgx", pgDSN)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open probe postgres: %v\n", err)
		_ = epg.Stop()
		_ = os.RemoveAll(runDir)
		return 1
	}
	pgDriver := probe.Driver()
	if err := probe.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "close probe postgres: %v\n", err)
		_ = epg.Stop()
		_ = os.RemoveAll(runDir)
		return 1
	}
	sql.Register("norm_counting", &countingDriver{underlying: pgDriver})

	code := m.Run()

	if err := epg.Stop(); err != nil {
		fmt.Fprintf(os.Stderr, "stop embedded postgres: %v\n", err)
		code = 1
	}
	_ = os.RemoveAll(runDir)
	return code
}

// newTestDB creates an isolated PostgreSQL database for one test and drops it
// (with a 5s timeout) when the test finishes.
func newTestDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	admin, err := sql.Open("pgx", pgDSN)
	if err != nil {
		t.Fatalf("open admin postgres: %v", err)
	}
	defer admin.Close()

	name := testDBName(t.Name())
	if _, err := admin.ExecContext(ctx, `CREATE DATABASE "`+name+`"`); err != nil {
		t.Fatalf("create database %q: %v", name, err)
	}

	testDSN := strings.Replace(pgDSN, "/postgres?", "/"+name+"?", 1)
	db, err := sql.Open("pgx", testDSN)
	if err != nil {
		t.Fatalf("open test postgres: %v", err)
	}

	t.Cleanup(func() {
		db.Close()
		ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel2()
		admin2, err := sql.Open("pgx", pgDSN)
		if err != nil {
			return
		}
		defer admin2.Close()
		_, _ = admin2.ExecContext(ctx2, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, name)
		_, _ = admin2.ExecContext(ctx2, `DROP DATABASE IF EXISTS "`+name+`"`)
	})

	return db, testDSN
}

func testDBName(name string) string {
	var b strings.Builder
	b.WriteString("t_")
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
		case r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	s := b.String()
	if len(s) > 60 {
		return s[:60]
	}
	return s
}

func mustExec(t *testing.T, ctx context.Context, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(ctx, query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func countRows(t *testing.T, ctx context.Context, db *sql.DB, table string) int64 {
	t.Helper()
	var n int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM "`+table+`"`).Scan(&n); err != nil {
		t.Fatalf("count rows %q: %v", table, err)
	}
	return n
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s for hashing: %v", path, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatalf("hash %s: %v", path, err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func executeDDL(t *testing.T, ctx context.Context, db *sql.DB, ddl string) {
	t.Helper()
	for _, stmt := range strings.Split(strings.TrimSpace(ddl), ";") {
		stmt = strings.TrimSpace(stmt)
		if stmt == "" {
			continue
		}
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("execute ddl %q: %v", stmt, err)
		}
	}
}

// rwcURI returns a read-write-create file: URI for path so go-sqlite3 never
// misparses special characters (# ? % spaces) in the plain filename.
func rwcURI(t *testing.T, path string) string {
	t.Helper()
	abs, err := filepath.Abs(path)
	if err != nil {
		t.Fatalf("resolve path %q: %v", path, err)
	}
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: "mode=rwc"}).String()
}

var t1Names = []string{
	`O'Brien`,
	`path\backslash`,
	"line1\nline2",
	"héllo wörld",
	"🎉 emoji 🚀 here",
	"tab\there",
	`quote "double"`,
}

func specT1() norm.Spec {
	return norm.Spec{
		Module: "t1",
		Tables: map[string]norm.Table{
			"clients": {
				Columns: map[string]norm.Column{
					"id":            {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"name":          {Type: norm.TypeText, NotNull: true},
					"email":         {Type: norm.TypeText},
					"active":        {Type: norm.TypeBool, NotNull: true},
					"created_at":    {Type: norm.TypeTimestamp, NotNull: true},
					"balance_cents": {Type: norm.TypeInt},
				},
			},
			"accounts": {
				Columns: map[string]norm.Column{
					"id":            {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"client_id":     {Type: norm.TypeText, NotNull: true, References: &norm.Reference{Table: "clients", Column: "id"}},
					"balance_cents": {Type: norm.TypeInt, NotNull: true},
					"frozen":        {Type: norm.TypeBool, NotNull: true},
					"opened_at":     {Type: norm.TypeTimestamp, NotNull: true},
					"meta":          {Type: norm.TypeJSON},
					"seal":          {Type: norm.TypeBlob},
				},
			},
			"memberships": {
				Columns: map[string]norm.Column{
					"user_id":   {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"club_id":   {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"joined_at": {Type: norm.TypeTimestamp, NotNull: true},
					"note":      {Type: norm.TypeText},
				},
			},
			"outbox_events": {
				Columns: map[string]norm.Column{
					"id":          {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"account_id":  {Type: norm.TypeText, NotNull: true, References: &norm.Reference{Table: "accounts", Column: "id"}},
					"kind":        {Type: norm.TypeText, NotNull: true},
					"payload":     {Type: norm.TypeJSON, NotNull: true},
					"occurred_at": {Type: norm.TypeTimestamp, NotNull: true},
					"signature":   {Type: norm.TypeBlob},
				},
			},
		},
	}
}

func ddlT1SQLite() string {
	return `
CREATE TABLE clients (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    email TEXT,
    active INTEGER NOT NULL,
    created_at TEXT NOT NULL,
    balance_cents INTEGER
);
CREATE TABLE accounts (
    id TEXT PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES clients(id),
    balance_cents INTEGER NOT NULL,
    frozen INTEGER NOT NULL,
    opened_at TEXT NOT NULL,
    meta TEXT,
    seal BLOB
);
CREATE TABLE memberships (
    user_id TEXT NOT NULL,
    club_id TEXT NOT NULL,
    joined_at TEXT NOT NULL,
    note TEXT,
    PRIMARY KEY (user_id, club_id)
);
CREATE TABLE outbox_events (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id),
    kind TEXT NOT NULL,
    payload TEXT NOT NULL,
    occurred_at TEXT NOT NULL,
    signature BLOB
);
`
}

func ddlT1Postgres() string {
	return `
CREATE TABLE clients (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    email TEXT,
    active BOOLEAN NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    balance_cents BIGINT
);
CREATE TABLE accounts (
    id TEXT PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES clients(id),
    balance_cents BIGINT NOT NULL,
    frozen BOOLEAN NOT NULL,
    opened_at TIMESTAMPTZ NOT NULL,
    meta JSONB,
    seal BYTEA
);
CREATE TABLE memberships (
    user_id TEXT NOT NULL,
    club_id TEXT NOT NULL,
    joined_at TIMESTAMPTZ NOT NULL,
    note TEXT,
    PRIMARY KEY (user_id, club_id)
);
CREATE TABLE outbox_events (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id),
    kind TEXT NOT NULL,
    payload JSONB NOT NULL,
    occurred_at TIMESTAMPTZ NOT NULL,
    signature BYTEA
);
`
}

func seedT1(t *testing.T, ctx context.Context, sqliteDB *sql.DB) {
	t.Helper()
	clientIDs := make([]string, 0, 200)
	for i := 0; i < 196; i++ {
		clientIDs = append(clientIDs, fmt.Sprintf("client-%04d", i))
	}
	clientIDs = append(clientIDs, "a-1", "A-1", "a_1", "a.1")

	for i, id := range clientIDs {
		name := t1Names[i%len(t1Names)]
		if i == 0 {
			name = "line1\nline2"
		}
		active := 0
		if i%2 == 0 {
			active = 1
		}
		var email any
		if i%5 == 0 {
			email = nil
		} else {
			email = fmt.Sprintf("client-%04d@example.com", i)
		}
		created := "2026-12-01T00:00:00Z"
		if i == 0 {
			created = "2026-12-30T12:34:56.123456789Z"
		}
		var balance any
		if i%7 == 0 {
			balance = nil
		} else {
			balance = int64(i * 37)
		}
		if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO clients (id, name, email, active, created_at, balance_cents) VALUES (?, ?, ?, ?, ?, ?)`,
			id, name, email, active, created, balance); err != nil {
			t.Fatalf("insert client %q: %v", id, err)
		}
	}

	for i := 0; i < 500; i++ {
		id := fmt.Sprintf("acc-%04d", i)
		clientID := clientIDs[i%len(clientIDs)]
		balance := int64(1000 + i)
		if i == 100 || i == 101 {
			balance = math.MaxInt64 - 10
		}
		frozen := 0
		if i%3 == 0 {
			frozen = 1
		}
		opened := fmt.Sprintf("2026-12-02T00:00:%02dZ", i%60)
		var meta any
		if i%4 == 0 {
			meta = nil
		} else {
			meta = fmt.Sprintf(`{"account":"%s","tags":["a","b"]}`, id)
		}
		var seal any
		switch i % 3 {
		case 0:
			seal = nil
		case 1:
			seal = []byte{}
		default:
			seal = []byte{byte(i), 0x00, 0xff}
		}
		if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO accounts (id, client_id, balance_cents, frozen, opened_at, meta, seal) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, clientID, balance, frozen, opened, meta, seal); err != nil {
			t.Fatalf("insert account %q: %v", id, err)
		}
	}

	for i := 0; i < 500; i++ {
		id := fmt.Sprintf("evt-%04d", i)
		accountID := fmt.Sprintf("acc-%04d", i%500)
		kind := "transfer"
		if i%2 == 0 {
			kind = "refund"
		}
		payload := fmt.Sprintf(`{"evt":"%s","amount":%d}`, id, i)
		occurred := fmt.Sprintf("2026-12-03T00:00:%02dZ", i%60)
		var signature any
		if i%2 == 0 {
			signature = nil
		} else {
			signature = []byte{0xde, 0xad}
		}
		if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO outbox_events (id, account_id, kind, payload, occurred_at, signature) VALUES (?, ?, ?, ?, ?, ?)`,
			id, accountID, kind, payload, occurred, signature); err != nil {
			t.Fatalf("insert outbox event %q: %v", id, err)
		}
	}

	count := 0
	for u := 0; u < 20 && count < 60; u++ {
		for c := 0; c < 10 && count < 60; c++ {
			userID := fmt.Sprintf("user-%02d", u)
			clubID := fmt.Sprintf("club-%02d", c)
			var note any
			if count%2 == 0 {
				note = nil
			} else {
				note = "member-note"
			}
			joined := fmt.Sprintf("2026-12-04T00:00:%02dZ", count%60)
			if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO memberships (user_id, club_id, joined_at, note) VALUES (?, ?, ?, ?)`,
				userID, clubID, joined, note); err != nil {
				t.Fatalf("insert membership %s/%s: %v", userID, clubID, err)
			}
			count++
		}
	}
}

func TestRedactDSN(t *testing.T) {
	tests := []struct {
		name string
		dsn  string
		want string
	}{
		{
			name: "url with password",
			dsn:  "postgres://user:secret@host:5432/mydb?sslmode=disable",
			want: "postgres://user:REDACTED@host:5432/mydb?sslmode=disable",
		},
		{
			name: "keyword value with password",
			dsn:  "host=localhost user=appuser password=secret dbname=app sslmode=disable",
			want: "host=localhost user=appuser password=REDACTED dbname=app sslmode=disable",
		},
		{
			name: "url without password",
			dsn:  "postgres://postgres@localhost/mydb?sslmode=disable",
			want: "postgres://postgres@localhost/mydb?sslmode=disable",
		},
		{
			name: "keyword value without password",
			dsn:  "host=localhost user=appuser dbname=app",
			want: "host=localhost user=appuser dbname=app",
		},
		{
			name: "url unix socket empty host leaks password",
			dsn:  "postgres://user:secret@/mydb?host=/var/run/postgresql",
			want: "postgres://user:REDACTED@/mydb?host=/var/run/postgresql",
		},
		{
			name: "url postgresql scheme uppercase empty host",
			dsn:  "PostgreSQL://user:SECRET@/mydb?host=/tmp/pg.sock",
			want: "postgresql://user:REDACTED@/mydb?host=/tmp/pg.sock",
		},
		{
			name: "url password query parameter",
			dsn:  "postgres://user@host:5432/mydb?password=secret",
			want: "postgres://user@host:5432/mydb?password=REDACTED",
		},
		{
			name: "url pass query parameter case insensitive",
			dsn:  "postgres://user@host:5432/mydb?Pass=secret",
			want: "postgres://user@host:5432/mydb?Pass=REDACTED",
		},
		{
			name: "keyword value single-quoted password with spaces",
			dsn:  "host=localhost user=appuser password='my secret pass' dbname=db",
			want: "host=localhost user=appuser password=REDACTED dbname=db",
		},
		{
			name: "keyword value escaped single quote in password",
			dsn:  `host=localhost user=appuser password='it\'s secret' dbname=db`,
			want: `host=localhost user=appuser password=REDACTED dbname=db`,
		},
		{
			name: "keyword value pgpassword key",
			dsn:  "host=localhost user=appuser pgpassword=secret dbname=db",
			want: "host=localhost user=appuser pgpassword=REDACTED dbname=db",
		},
		{
			name: "malformed url bad port never leaks userinfo password",
			dsn:  "postgres://appuser:supersecret@127.0.0.1:notaport/mydb",
			want: "postgres://appuser:REDACTED@127.0.0.1:notaport/mydb",
		},
		{
			name: "malformed url unescaped space in host never leaks password",
			dsn:  "postgres://appuser:supersecret@host name:5432/mydb",
			want: "postgres://appuser:REDACTED@host name:5432/mydb",
		},
		{
			name: "malformed url invalid percent escape never leaks password",
			dsn:  "postgres://appuser:supersecret@host/db%zz",
			want: "postgres://appuser:REDACTED@host/db%zz",
		},
		{
			name: "malformed url with password query parameter",
			dsn:  "postgres://appuser:supersecret@host/db%zz?password=supersecret&sslmode=disable",
			want: "postgres://appuser:REDACTED@host/db%zz?password=REDACTED&sslmode=disable",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := RedactDSN(test.dsn)
			if got != test.want {
				t.Errorf("RedactDSN(%q) = %q, want %q", test.dsn, got, test.want)
			}
		})
	}
}

// TestBytesEqualNilVsEmpty proves SQL NULL (nil) is distinct from a non-nil
// empty []byte{}.
func TestBytesEqualNilVsEmpty(t *testing.T) {
	if bytesEqual(nil, []byte{}) {
		t.Fatal("bytesEqual(nil, []byte{}) must be false")
	}
	if !bytesEqual(nil, nil) {
		t.Fatal("bytesEqual(nil, nil) must be true")
	}
	if !bytesEqual([]byte{}, []byte{}) {
		t.Fatal("bytesEqual([]byte{}, []byte{}) must be true")
	}
	if !bytesEqual([]byte{1, 2, 3}, []byte{1, 2, 3}) {
		t.Fatal("bytesEqual([]byte{1,2,3}, []byte{1,2,3}) must be true")
	}
	if bytesEqual([]byte{1}, []byte{1, 2}) {
		t.Fatal("bytesEqual([]byte{1}, []byte{1,2}) must be false")
	}
	if bytesEqual([]byte{1}, []byte{2}) {
		t.Fatal("bytesEqual([]byte{1}, []byte{2}) must be false")
	}
}

// TestEncodeScalarNullAndEmptyBlob proves typed nil slices encode as SQL NULL
// while non-nil empty []byte{} encodes as an empty blob.
func TestEncodeScalarNullAndEmptyBlob(t *testing.T) {
	encNil, err := encodeScalar(norm.TypeBlob, nil)
	if err != nil {
		t.Fatalf("encodeScalar(blob, nil): %v", err)
	}
	if encNil != "\x00" {
		t.Fatalf("encodeScalar(blob, nil) = %q, want \\x00", encNil)
	}

	encTypedNil, err := encodeScalar(norm.TypeBlob, []byte(nil))
	if err != nil {
		t.Fatalf("encodeScalar(blob, []byte(nil)): %v", err)
	}
	if encTypedNil != "\x00" {
		t.Fatalf("encodeScalar(blob, []byte(nil)) = %q, want \\x00 (typed nil is NULL)", encTypedNil)
	}

	encEmpty, err := encodeScalar(norm.TypeBlob, []byte{})
	if err != nil {
		t.Fatalf("encodeScalar(blob, []byte{}): %v", err)
	}
	if encEmpty != "\x02" {
		t.Fatalf("encodeScalar(blob, []byte{}) = %q, want \\x02", encEmpty)
	}
}

// TestEncodeScalarBoolCanonical proves SQLite int64(0/1) and PostgreSQL
// bool(true/false) canonicalize identically per column type.
func TestEncodeScalarBoolCanonical(t *testing.T) {
	for _, v := range []any{int64(1), int64(-7), true} {
		enc, err := encodeScalar(norm.TypeBool, v)
		if err != nil {
			t.Fatalf("encodeScalar(bool, %v): %v", v, err)
		}
		if enc != "\x03t" {
			t.Fatalf("encodeScalar(bool, %v) = %q, want \\x03t", v, enc)
		}
	}
	for _, v := range []any{int64(0), false} {
		enc, err := encodeScalar(norm.TypeBool, v)
		if err != nil {
			t.Fatalf("encodeScalar(bool, %v): %v", v, err)
		}
		if enc != "\x03f" {
			t.Fatalf("encodeScalar(bool, %v) = %q, want \\x03f", v, enc)
		}
	}
	// Cross-engine equality through columnValuesEqual.
	equal, err := columnValuesEqual(norm.TypeBool, int64(1), true)
	if err != nil || !equal {
		t.Fatalf("columnValuesEqual(bool, int64(1), true) = %v, %v, want true, nil", equal, err)
	}
	equal, err = columnValuesEqual(norm.TypeBool, int64(0), false)
	if err != nil || !equal {
		t.Fatalf("columnValuesEqual(bool, int64(0), false) = %v, %v, want true, nil", equal, err)
	}
}

// TestEncodeScalarJSONCanonical proves JSON whitespace and object key order
// are canonicalized so SQLite text and PostgreSQL jsonb match.
func TestEncodeScalarJSONCanonical(t *testing.T) {
	messy, err := encodeScalar(norm.TypeJSON, `{"z": 1, "a": 2}`)
	if err != nil {
		t.Fatalf("encodeScalar(json, messy): %v", err)
	}
	canonical, err := encodeScalar(norm.TypeJSON, `{ "a" : 2 , "z":1 }`)
	if err != nil {
		t.Fatalf("encodeScalar(json, spaced): %v", err)
	}
	if messy != canonical {
		t.Fatalf("json canonical mismatch: %q vs %q", messy, canonical)
	}
	want := "\x07" + `{"a":2,"z":1}`
	if messy != want {
		t.Fatalf("encodeScalar(json) = %q, want %q", messy, want)
	}
	// NULL json differs from an empty JSON object.
	encNull, err := encodeScalar(norm.TypeJSON, nil)
	if err != nil {
		t.Fatalf("encodeScalar(json, nil): %v", err)
	}
	if encNull != "\x00" {
		t.Fatalf("encodeScalar(json, nil) = %q, want \\x00", encNull)
	}
}

// TestEncodeScalarTimestampCanonical proves SQLite timestamp text and
// PostgreSQL time.Time canonicalize at the microsecond boundary in UTC.
func TestEncodeScalarTimestampCanonical(t *testing.T) {
	seed, err := time.Parse(time.RFC3339Nano, "2026-12-30T12:34:56.123456789Z")
	if err != nil {
		t.Fatalf("parse seed time: %v", err)
	}
	encText, err := encodeScalar(norm.TypeTimestamp, "2026-12-30T12:34:56.123456789Z")
	if err != nil {
		t.Fatalf("encodeScalar(timestamp, text): %v", err)
	}
	encTime, err := encodeScalar(norm.TypeTimestamp, seed)
	if err != nil {
		t.Fatalf("encodeScalar(timestamp, time.Time): %v", err)
	}
	if encText != encTime {
		t.Fatalf("timestamp text=%q and time.Time=%q should canonicalize identically", encText, encTime)
	}
	want := "\x06" + seed.UTC().Round(time.Microsecond).Format(time.RFC3339Nano)
	if encText != want {
		t.Fatalf("encodeScalar(timestamp) = %q, want %q", encText, want)
	}
}

// TestEncodeScalarIntCanonical proves integers canonicalize and non-integral
// floats are rejected instead of silently truncated.
func TestEncodeScalarIntCanonical(t *testing.T) {
	enc, err := encodeScalar(norm.TypeInt, int64(12345))
	if err != nil {
		t.Fatalf("encodeScalar(int, int64): %v", err)
	}
	if enc != "\x0412345" {
		t.Fatalf("encodeScalar(int, int64(12345)) = %q, want \\x0412345", enc)
	}
	enc, err = encodeScalar(norm.TypeInt, float64(12345))
	if err != nil {
		t.Fatalf("encodeScalar(int, float64(12345)): %v", err)
	}
	if enc != "\x0412345" {
		t.Fatalf("encodeScalar(int, float64(12345)) = %q, want \\x0412345", enc)
	}
	if _, err := encodeScalar(norm.TypeInt, float64(12.5)); err == nil {
		t.Fatal("expected error for non-integral float64 as int")
	}
}

// TestColumnValuesEqualNullVsEmptyBlob proves columnValuesEqual distinguishes
// SQL NULL from non-nil empty []byte{}, including typed nil slices.
func TestColumnValuesEqualNullVsEmptyBlob(t *testing.T) {
	equal, err := columnValuesEqual(norm.TypeBlob, nil, nil)
	if err != nil || !equal {
		t.Fatalf("columnValuesEqual(blob, nil, nil) = %v, %v, want true, nil", equal, err)
	}
	equal, err = columnValuesEqual(norm.TypeBlob, []byte(nil), nil)
	if err != nil || !equal {
		t.Fatalf("columnValuesEqual(blob, []byte(nil), nil) = %v, %v, want true, nil", equal, err)
	}
	equal, err = columnValuesEqual(norm.TypeBlob, nil, []byte{})
	if err != nil || equal {
		t.Fatalf("columnValuesEqual(blob, nil, []byte{}) = %v, %v, want false, nil", equal, err)
	}
	equal, err = columnValuesEqual(norm.TypeBlob, []byte{}, []byte{})
	if err != nil || !equal {
		t.Fatalf("columnValuesEqual(blob, []byte{}, []byte{}) = %v, %v, want true, nil", equal, err)
	}
}

// TestColumnValuesEqualRejectsUnparseable proves unexpected driver types and
// unparseable bool/int values return an error instead of silently coercing.
func TestColumnValuesEqualRejectsUnparseable(t *testing.T) {
	if _, err := columnValuesEqual(norm.TypeInt, "not-an-integer", int64(5)); err == nil {
		t.Fatal("expected error for unparseable int string")
	}
	if _, err := columnValuesEqual(norm.TypeBool, "maybe", true); err == nil {
		t.Fatal("expected error for unparseable bool string")
	}
	if _, err := columnValuesEqual(norm.TypeText, uint64(42), "x"); err == nil {
		t.Fatal("expected error for unexpected uint64 driver value")
	}
	if _, err := columnValuesEqual(norm.TypeInt, complex128(1), int64(1)); err == nil {
		t.Fatal("expected error for unexpected complex128 driver value")
	}
	if _, err := columnValuesEqual(norm.TypeJSON, []int{1, 2}, []byte(`{}`)); err == nil {
		t.Fatal("expected error for unexpected []int driver value")
	}
}

func TestBuildSQLiteReadOnlyURI(t *testing.T) {
	// Empty path must fail.
	if _, err := BuildSQLiteReadOnlyURI(""); err == nil {
		t.Fatal("expected error for empty path")
	}

	dir := t.TempDir()

	// Missing path must fail and must not create a file.
	missing := filepath.Join(dir, "does-not-exist.db")
	if _, err := BuildSQLiteReadOnlyURI(missing); err == nil {
		t.Fatal("expected error for missing path")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("missing path check created file: stat err=%v", err)
	}

	// A directory is not a regular file.
	if _, err := BuildSQLiteReadOnlyURI(dir); err == nil {
		t.Fatal("expected error for directory path")
	}

	// Special characters (# ? % space) survive URL escaping and open read-only.
	path := filepath.Join(dir, "my app #1?%20.db")
	db, err := sql.Open("sqlite3", rwcURI(t, path))
	if err != nil {
		t.Fatalf("open sqlite rw: %v", err)
	}
	if _, err := db.ExecContext(context.Background(), `CREATE TABLE t (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	db.Close()

	uri, err := BuildSQLiteReadOnlyURI(path)
	if err != nil {
		t.Fatalf("BuildSQLiteReadOnlyURI: %v", err)
	}
	if !strings.Contains(uri, "mode=ro") {
		t.Errorf("URI missing mode=ro: %s", uri)
	}
	ro, err := sql.Open("sqlite3", uri)
	if err != nil {
		t.Fatalf("open read-only uri %q: %v", uri, err)
	}
	defer ro.Close()
	ro.SetMaxOpenConns(1)
	if _, err := ro.ExecContext(context.Background(), `INSERT INTO t (id) VALUES (1)`); err == nil {
		t.Fatal("expected readonly write to be rejected")
	}
	var n int
	if err := ro.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM t`).Scan(&n); err != nil {
		t.Fatalf("readonly read: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected empty table, got %d", n)
	}
}

func specT2() norm.Spec {
	return norm.Spec{
		Module: "t2",
		Tables: map[string]norm.Table{
			"clients": {
				Columns: map[string]norm.Column{
					"id":     {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"name":   {Type: norm.TypeText, NotNull: true},
					"active": {Type: norm.TypeBool, NotNull: true},
				},
			},
			"accounts": {
				Columns: map[string]norm.Column{
					"id":            {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"client_id":     {Type: norm.TypeText, NotNull: true, References: &norm.Reference{Table: "clients", Column: "id"}},
					"balance_cents": {Type: norm.TypeInt, NotNull: true},
					"meta":          {Type: norm.TypeJSON},
				},
			},
			"outbox_events": {
				Columns: map[string]norm.Column{
					"id":         {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"account_id": {Type: norm.TypeText, NotNull: true, References: &norm.Reference{Table: "accounts", Column: "id"}},
					"kind":       {Type: norm.TypeText, NotNull: true},
					"payload":    {Type: norm.TypeJSON, NotNull: true},
				},
			},
		},
	}
}

func ddlT2SQLite() string {
	return `
CREATE TABLE clients (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    active INTEGER NOT NULL
);
CREATE TABLE accounts (
    id TEXT PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES clients(id),
    balance_cents INTEGER NOT NULL,
    meta TEXT
);
CREATE TABLE outbox_events (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id),
    kind TEXT NOT NULL,
    payload TEXT NOT NULL
);
`
}

func ddlT2Postgres() string {
	return `
CREATE TABLE clients (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    active BOOLEAN NOT NULL
);
CREATE TABLE accounts (
    id TEXT PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES clients(id),
    balance_cents BIGINT NOT NULL,
    meta JSONB
);
CREATE TABLE outbox_events (
    id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL REFERENCES accounts(id),
    kind TEXT NOT NULL,
    payload JSONB NOT NULL
);
`
}

func seedT2(t *testing.T, ctx context.Context, sqliteDB *sql.DB) {
	t.Helper()
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("cli-%02d", i)
		name := fmt.Sprintf("client-%02d", i)
		active := 0
		if i%2 == 0 {
			active = 1
		}
		if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO clients (id, name, active) VALUES (?, ?, ?)`, id, name, active); err != nil {
			t.Fatalf("insert client %q: %v", id, err)
		}
	}
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("acc-%02d", i)
		var meta any
		if i%2 == 1 {
			meta = fmt.Sprintf(`{"account":"%s"}`, id)
		}
		if i == 0 {
			// Corrupt legacy SQLite JSON value.
			meta = `{not valid json`
		}
		if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO accounts (id, client_id, balance_cents, meta) VALUES (?, ?, ?, ?)`,
			id, fmt.Sprintf("cli-%02d", i%10), int64(i*100), meta); err != nil {
			t.Fatalf("insert account %q: %v", id, err)
		}
	}
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("evt-%02d", i)
		if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO outbox_events (id, account_id, kind, payload) VALUES (?, ?, ?, ?)`,
			id, fmt.Sprintf("acc-%02d", i%10), "refund", fmt.Sprintf(`{"evt":"%s"}`, id)); err != nil {
			t.Fatalf("insert outbox event %q: %v", id, err)
		}
	}
}

func TestT1_Transfer1200RowsAndParity(t *testing.T) {
	ctx := context.Background()
	spec := specT1()

	expectedOrder, err := norm.TopoSort(spec.Tables)
	if err != nil {
		t.Fatalf("topo sort: %v", err)
	}
	wantOrder := []string{"clients", "accounts", "memberships", "outbox_events"}
	if !slicesEqual(expectedOrder, wantOrder) {
		t.Fatalf("topo order = %v, want %v", expectedOrder, wantOrder)
	}

	db, testDSN := newTestDB(t)
	defer db.Close()

	executeDDL(t, ctx, db, ddlT1Postgres())

	dir := t.TempDir()
	path := filepath.Join(dir, "my app #1?%20.db")
	sqliteDB, err := sql.Open("sqlite3", rwcURI(t, path))
	if err != nil {
		t.Fatalf("open sqlite rw: %v", err)
	}
	if _, err := sqliteDB.ExecContext(ctx, ddlT1SQLite()); err != nil {
		t.Fatalf("execute sqlite ddl: %v", err)
	}
	seedT1(t, ctx, sqliteDB)
	sqliteDB.Close()

	shaBefore := sha256File(t, path)

	opts := Options{
		Spec:        spec,
		SQLitePath:  path,
		PostgresDSN: testDSN,
	}

	// Dry Run: exact plan, zero rows written.
	plan, err := DryRun(ctx, opts)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	wantPlan := Plan{
		Tables: []TableCount{
			{Table: "clients", Rows: 200},
			{Table: "accounts", Rows: 500},
			{Table: "memberships", Rows: 60},
			{Table: "outbox_events", Rows: 500},
		},
		TotalRows: 1260,
	}
	if !planEqual(plan, wantPlan) {
		t.Fatalf("dry run plan = %+v, want %+v", plan, wantPlan)
	}
	for _, table := range wantOrder {
		if n := countRows(t, ctx, db, table); n != 0 {
			t.Fatalf("dry run wrote rows to %q: %d", table, n)
		}
	}

	// Transfer.
	report, err := Transfer(ctx, opts)
	if err != nil {
		t.Fatalf("transfer: %v", err)
	}
	if !report.ParityVerified {
		t.Fatal("expected parity verified")
	}
	if !planEqual(Plan{Tables: report.Tables, TotalRows: report.TotalRows}, wantPlan) {
		t.Fatalf("transfer report = %+v, want %+v", report, wantPlan)
	}

	wantRows := map[string]int64{"clients": 200, "accounts": 500, "memberships": 60, "outbox_events": 500}
	for _, table := range wantOrder {
		if n := countRows(t, ctx, db, table); n != wantRows[table] {
			t.Fatalf("postgres %q rows = %d, want %d", table, n, wantRows[table])
		}
	}

	// Prove accounts.seal preserves SQL NULL vs non-nil empty BYTEA: the seed
	// stores seal = nil for i%3==0 and seal = []byte{} for i%3==1 (167 rows
	// each out of 500).
	var nullSeal, emptySeal int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts WHERE seal IS NULL`).Scan(&nullSeal); err != nil {
		t.Fatalf("scan seal NULL count: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM accounts WHERE seal IS NOT NULL AND octet_length(seal) = 0`).Scan(&emptySeal); err != nil {
		t.Fatalf("scan seal empty non-null count: %v", err)
	}
	if nullSeal != 167 {
		t.Fatalf("accounts seal IS NULL count = %d, want 167", nullSeal)
	}
	if emptySeal != 167 {
		t.Fatalf("accounts seal IS NOT NULL AND octet_length(seal) = 0 count = %d, want 167", emptySeal)
	}

	shaAfter := sha256File(t, path)
	if shaAfter != shaBefore {
		t.Fatalf("source sqlite sha changed: before=%s after=%s", shaBefore, shaAfter)
	}

	// Spot checks: mixed-case/punctuation ids, unicode content, nano timestamp.
	var idCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM clients WHERE id IN ($1,$2,$3,$4)`, "a-1", "A-1", "a_1", "a.1").Scan(&idCount); err != nil {
		t.Fatalf("scan special ids: %v", err)
	}
	if idCount != 4 {
		t.Fatalf("special ids count = %d, want 4", idCount)
	}

	var name string
	if err := db.QueryRowContext(ctx, `SELECT name FROM clients WHERE id = $1`, "client-0000").Scan(&name); err != nil {
		t.Fatalf("scan client-0000 name: %v", err)
	}
	if name != "line1\nline2" {
		t.Fatalf("client-0000 name = %q, want newline name", name)
	}

	var created time.Time
	if err := db.QueryRowContext(ctx, `SELECT created_at FROM clients WHERE id = $1`, "client-0000").Scan(&created); err != nil {
		t.Fatalf("scan client-0000 created_at: %v", err)
	}
	seedTime, err := time.Parse(time.RFC3339Nano, "2026-12-30T12:34:56.123456789Z")
	if err != nil {
		t.Fatalf("parse seed time: %v", err)
	}
	if created.UTC().Round(time.Microsecond) != seedTime.UTC().Round(time.Microsecond) {
		t.Fatalf("created_at = %v, want %v (microsecond boundary)", created, seedTime)
	}

	// Prove the fixture really exercises *big.Int: two MaxInt64-10 balances
	// push the sum beyond math.MaxInt64, so int64 SUM() would overflow.
	sumBig := new(big.Int)
	sumBig.Add(sumBig, big.NewInt(math.MaxInt64-10))
	sumBig.Add(sumBig, big.NewInt(math.MaxInt64-10))
	if sumBig.Cmp(big.NewInt(math.MaxInt64)) <= 0 {
		t.Fatal("fixture sum does not exceed math.MaxInt64")
	}
}

func TestT2_CorruptSQLiteJSONRollsBackAtomically(t *testing.T) {
	ctx := context.Background()
	spec := specT2()

	db, testDSN := newTestDB(t)
	defer db.Close()

	executeDDL(t, ctx, db, ddlT2Postgres())

	dir := t.TempDir()
	path := filepath.Join(dir, "corrupt.db")
	sqliteDB, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open sqlite rw: %v", err)
	}
	if _, err := sqliteDB.ExecContext(ctx, ddlT2SQLite()); err != nil {
		t.Fatalf("execute sqlite ddl: %v", err)
	}
	seedT2(t, ctx, sqliteDB)
	sqliteDB.Close()

	shaBefore := sha256File(t, path)

	opts := Options{
		Spec:        spec,
		SQLitePath:  path,
		PostgresDSN: testDSN,
	}

	report, err := Transfer(ctx, opts)
	if err == nil {
		t.Fatal("expected transfer to fail on corrupt json")
	}
	if report.ParityVerified {
		t.Fatal("expected no parity verification on failure")
	}
	if !strings.Contains(err.Error(), `table "accounts"`) {
		t.Errorf("error missing table context: %v", err)
	}
	if !strings.Contains(err.Error(), "batch") {
		t.Errorf("error missing batch context: %v", err)
	}
	if !strings.Contains(err.Error(), `(SQLSTATE 22P02)`) {
		t.Errorf("error missing sqlstate 22P02: %v", err)
	}

	// Atomic rollback: every target table is back to zero rows.
	for _, table := range []string{"clients", "accounts", "outbox_events"} {
		if n := countRows(t, ctx, db, table); n != 0 {
			t.Fatalf("postgres %q rows after rollback = %d, want 0", table, n)
		}
	}

	shaAfter := sha256File(t, path)
	if shaAfter != shaBefore {
		t.Fatalf("source sqlite sha changed: before=%s after=%s", shaBefore, shaAfter)
	}
}

func specT3() norm.Spec {
	return norm.Spec{
		Module: "t3",
		Tables: map[string]norm.Table{
			"clients": {
				Columns: map[string]norm.Column{
					"id":            {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"name":          {Type: norm.TypeText, NotNull: true},
					"balance_cents": {Type: norm.TypeInt},
				},
			},
			"accounts": {
				Columns: map[string]norm.Column{
					"id":            {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"client_id":     {Type: norm.TypeText, NotNull: true, References: &norm.Reference{Table: "clients", Column: "id"}},
					"balance_cents": {Type: norm.TypeInt, NotNull: true},
				},
			},
		},
	}
}

func ddlT3SQLite() string {
	return `
CREATE TABLE clients (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    balance_cents INTEGER
);
CREATE TABLE accounts (
    id TEXT PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES clients(id),
    balance_cents INTEGER NOT NULL
);
`
}

func ddlT3Postgres() string {
	return `
CREATE TABLE clients (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    balance_cents BIGINT
);
CREATE TABLE accounts (
    id TEXT PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES clients(id),
    balance_cents BIGINT NOT NULL
);
`
}

func seedT3(t *testing.T, ctx context.Context, sqliteDB *sql.DB) {
	t.Helper()
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("cli-%02d", i)
		var balance any
		if i == 0 {
			balance = int64(1000)
		}
		if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO clients (id, name, balance_cents) VALUES (?, ?, ?)`, id, fmt.Sprintf("client-%02d", i), balance); err != nil {
			t.Fatalf("insert client %q: %v", id, err)
		}
	}
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("acc-%02d", i)
		if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO accounts (id, client_id, balance_cents) VALUES (?, ?, ?)`,
			id, fmt.Sprintf("cli-%02d", i%5), int64(500+i)); err != nil {
			t.Fatalf("insert account %q: %v", id, err)
		}
	}
}

func TestT3_CycleMissingColAndParityDriftRejected(t *testing.T) {
	ctx := context.Background()

	// Circular foreign keys must be rejected before any database is touched.
	cycleSpec := norm.Spec{
		Module: "cycle",
		Tables: map[string]norm.Table{
			"a": {
				Columns: map[string]norm.Column{
					"id":   {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"b_id": {Type: norm.TypeText, NotNull: true, References: &norm.Reference{Table: "b", Column: "id"}},
				},
			},
			"b": {
				Columns: map[string]norm.Column{
					"id":   {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"a_id": {Type: norm.TypeText, NotNull: true, References: &norm.Reference{Table: "a", Column: "id"}},
				},
			},
		},
	}
	if _, err := DryRun(ctx, Options{Spec: cycleSpec}); err == nil {
		t.Fatal("expected error for circular foreign keys")
	} else if !strings.Contains(err.Error(), "cycle") {
		t.Errorf("cycle error missing 'cycle': %v", err)
	}
	if _, err := Transfer(ctx, Options{Spec: cycleSpec}); err == nil {
		t.Fatal("expected transfer to reject circular foreign keys")
	} else if !strings.Contains(err.Error(), "cycle") {
		t.Errorf("transfer cycle error missing 'cycle': %v", err)
	}

	// Missing referenced column must be rejected before any database is touched.
	missingColSpec := norm.Spec{
		Module: "missing",
		Tables: map[string]norm.Table{
			"child": {
				Columns: map[string]norm.Column{
					"id":        {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"parent_id": {Type: norm.TypeText, NotNull: true, References: &norm.Reference{Table: "parent", Column: "does_not_exist"}},
				},
			},
			"parent": {
				Columns: map[string]norm.Column{
					"id": {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
				},
			},
		},
	}
	if _, err := DryRun(ctx, Options{Spec: missingColSpec}); err == nil {
		t.Fatal("expected error for missing referenced column")
	} else if !strings.Contains(err.Error(), "missing column") {
		t.Errorf("missing column error: %v", err)
	}
	if _, err := Transfer(ctx, Options{Spec: missingColSpec}); err == nil {
		t.Fatal("expected transfer to reject missing referenced column")
	} else if !strings.Contains(err.Error(), "missing column") {
		t.Errorf("transfer missing column error: %v", err)
	}

	// Happy path transfer, then tamper postgres and verify parity catches drift.
	spec := specT3()
	db, testDSN := newTestDB(t)
	defer db.Close()
	executeDDL(t, ctx, db, ddlT3Postgres())

	dir := t.TempDir()
	path := filepath.Join(dir, "t3.db")
	sqliteDB, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open sqlite rw: %v", err)
	}
	if _, err := sqliteDB.ExecContext(ctx, ddlT3SQLite()); err != nil {
		t.Fatalf("execute sqlite ddl: %v", err)
	}
	seedT3(t, ctx, sqliteDB)
	sqliteDB.Close()

	opts := Options{Spec: spec, SQLitePath: path, PostgresDSN: testDSN}
	report, err := Transfer(ctx, opts)
	if err != nil {
		t.Fatalf("transfer: %v", err)
	}
	if !report.ParityVerified {
		t.Fatal("expected parity verified")
	}

	// Deliberate +1 tamper on accounts.balance_cents.
	if _, err := db.ExecContext(ctx, `UPDATE accounts SET balance_cents = balance_cents + 1`); err != nil {
		t.Fatalf("tamper: %v", err)
	}

	// VerifyParity accepts *sql.DB, reading SQLite through a fresh
	// read-only connection (mirroring how Transfer opens the source).
	uri, err := BuildSQLiteReadOnlyURI(path)
	if err != nil {
		t.Fatalf("BuildSQLiteReadOnlyURI: %v", err)
	}
	sqliteRO, err := sql.Open("sqlite3", uri)
	if err != nil {
		t.Fatalf("open sqlite ro: %v", err)
	}
	defer sqliteRO.Close()

	err = VerifyParity(ctx, spec, sqliteRO, db)
	if err == nil {
		t.Fatal("expected VerifyParity to detect sum drift")
	}
	if !strings.Contains(err.Error(), `accounts`) || !strings.Contains(err.Error(), `balance_cents`) || !strings.Contains(err.Error(), "mismatch") {
		t.Errorf("VerifyParity error missing table/column/mismatch context: %v", err)
	}

	// VerifyParity accepts *sql.Tx too (narrow queryer interface).
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	err = VerifyParity(ctx, spec, sqliteRO, tx)
	_ = tx.Rollback()
	if err == nil {
		t.Fatal("expected VerifyParity to detect sum drift on tx")
	}
	if !strings.Contains(err.Error(), `balance_cents`) {
		t.Errorf("VerifyParity(tx) error missing column context: %v", err)
	}
}

// TestKeylessTableWithBoolAndJSONParity proves keyless multiset parity passes
// cleanly for a table with BOTH bool and json columns: SQLite stores booleans
// as INTEGER 0/1 and JSON as raw text (messy whitespace/key order), while
// PostgreSQL stores BOOLEAN and canonical jsonb.
func TestKeylessTableWithBoolAndJSONParity(t *testing.T) {
	ctx := context.Background()

	spec := norm.Spec{
		Module: "keyless",
		Tables: map[string]norm.Table{
			"events": {
				Columns: map[string]norm.Column{
					"kind":    {Type: norm.TypeText},
					"flag":    {Type: norm.TypeBool},
					"payload": {Type: norm.TypeJSON},
				},
			},
		},
	}
	if _, err := norm.TopoSort(spec.Tables); err != nil {
		t.Fatalf("topo sort: %v", err)
	}

	db, testDSN := newTestDB(t)
	defer db.Close()

	if _, err := db.ExecContext(ctx, `CREATE TABLE events (kind TEXT, flag BOOLEAN, payload JSONB)`); err != nil {
		t.Fatalf("create postgres events: %v", err)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "keyless.db")
	sqliteDB, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open sqlite rw: %v", err)
	}
	if _, err := sqliteDB.ExecContext(ctx, `CREATE TABLE events (kind TEXT, flag INTEGER, payload TEXT)`); err != nil {
		t.Fatalf("execute sqlite ddl: %v", err)
	}
	seed := []struct {
		kind    string
		flag    int64
		payload string
	}{
		{"click", 1, `{"z": 1, "a": 2}`},
		{"view", 0, `{ "a" : 2 , "z":1 }`},
		{"purchase", 1, `{"a":2,"z":1,"nested":{"b":2,"a":1}}`},
		{"click", 0, `{"z":1,"a":2}`}, // duplicate row; keyless multiset must preserve duplicates
	}
	for _, s := range seed {
		if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO events (kind, flag, payload) VALUES (?, ?, ?)`,
			s.kind, s.flag, s.payload); err != nil {
			t.Fatalf("insert event %q: %v", s.kind, err)
		}
	}
	sqliteDB.Close()

	opts := Options{Spec: spec, SQLitePath: path, PostgresDSN: testDSN}
	report, err := Transfer(ctx, opts)
	if err != nil {
		t.Fatalf("transfer: %v", err)
	}
	if !report.ParityVerified {
		t.Fatal("expected parity verified")
	}
	if n := countRows(t, ctx, db, "events"); n != 4 {
		t.Fatalf("postgres events rows = %d, want 4", n)
	}

	// Spot-check PostgreSQL normalized the bool and JSON.
	var flag bool
	var payload string
	if err := db.QueryRowContext(ctx, `SELECT flag, payload FROM events WHERE kind = $1 AND flag = $2`, "click", true).Scan(&flag, &payload); err != nil {
		t.Fatalf("scan click/true event: %v", err)
	}
	if flag != true {
		t.Fatalf("click flag = %v, want true", flag)
	}
	if !strings.Contains(payload, `"a": 2`) || !strings.Contains(payload, `"z": 1`) {
		t.Fatalf("click payload not canonical jsonb: %q", payload)
	}
}

// TestVerifyParityDistinguishesBlobNullAndEmpty proves VerifyParity treats
// SQL NULL bytea as distinct from a non-nil empty []byte{}.
func TestVerifyParityDistinguishesBlobNullAndEmpty(t *testing.T) {
	ctx := context.Background()
	spec := norm.Spec{
		Module: "blobnull",
		Tables: map[string]norm.Table{
			"blobs": {
				Columns: map[string]norm.Column{
					"seal": {Type: norm.TypeBlob},
				},
			},
		},
	}

	db, _ := newTestDB(t)
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE blobs (seal BYTEA)`); err != nil {
		t.Fatalf("create postgres blobs: %v", err)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "blobs.db")
	rw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open sqlite rw: %v", err)
	}
	if _, err := rw.ExecContext(ctx, `CREATE TABLE blobs (seal BLOB)`); err != nil {
		t.Fatalf("execute sqlite ddl: %v", err)
	}
	if _, err := rw.ExecContext(ctx, `INSERT INTO blobs (seal) VALUES (NULL)`); err != nil {
		t.Fatalf("insert null seal: %v", err)
	}
	if _, err := rw.ExecContext(ctx, `INSERT INTO blobs (seal) VALUES (x'')`); err != nil {
		t.Fatalf("insert empty seal: %v", err)
	}
	rw.Close()

	uri, err := BuildSQLiteReadOnlyURI(path)
	if err != nil {
		t.Fatalf("BuildSQLiteReadOnlyURI: %v", err)
	}
	sqliteRO, err := sql.Open("sqlite3", uri)
	if err != nil {
		t.Fatalf("open sqlite ro: %v", err)
	}
	defer sqliteRO.Close()

	// Matching NULL vs empty: parity passes.
	mustExec(t, ctx, db, `INSERT INTO blobs (seal) VALUES (NULL), (''::bytea)`)
	if err := VerifyParity(ctx, spec, sqliteRO, db); err != nil {
		t.Fatalf("expected parity for matching NULL/empty blob: %v", err)
	}
	mustExec(t, ctx, db, `DELETE FROM blobs`)

	// Mismatched: PostgreSQL has two empty blobs where SQLite has one NULL and
	// one empty blob; the NULL-vs-empty distinction must fail parity.
	mustExec(t, ctx, db, `INSERT INTO blobs (seal) VALUES (''::bytea), (''::bytea)`)
	if err := VerifyParity(ctx, spec, sqliteRO, db); err == nil {
		t.Fatal("expected VerifyParity to distinguish NULL blob from empty []byte{}")
	} else if !strings.Contains(err.Error(), "blobs") || !strings.Contains(err.Error(), "mismatch") {
		t.Errorf("VerifyParity error missing table/mismatch context: %v", err)
	}
}

func specT4() norm.Spec {
	return norm.Spec{
		Module: "t4",
		Tables: map[string]norm.Table{
			"clients": {
				Columns: map[string]norm.Column{
					"id":     {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"name":   {Type: norm.TypeText, NotNull: true},
					"active": {Type: norm.TypeBool, NotNull: true},
				},
			},
			"accounts": {
				Columns: map[string]norm.Column{
					"id":            {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"client_id":     {Type: norm.TypeText, NotNull: true, References: &norm.Reference{Table: "clients", Column: "id"}},
					"balance_cents": {Type: norm.TypeInt, NotNull: true},
				},
			},
		},
	}
}

func ddlT4SQLite() string {
	return `
CREATE TABLE clients (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    active INTEGER NOT NULL
);
CREATE TABLE accounts (
    id TEXT PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES clients(id),
    balance_cents INTEGER NOT NULL
);
`
}

func ddlT4Postgres() string {
	return `
CREATE TABLE clients (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    active BOOLEAN NOT NULL
);
CREATE TABLE accounts (
    id TEXT PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES clients(id),
    balance_cents BIGINT NOT NULL
);
`
}

func seedT4(t *testing.T, ctx context.Context, sqliteDB *sql.DB) {
	t.Helper()
	for i := 0; i < 3; i++ {
		id := fmt.Sprintf("cli-%02d", i)
		active := 0
		if i%2 == 0 {
			active = 1
		}
		if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO clients (id, name, active) VALUES (?, ?, ?)`, id, fmt.Sprintf("client-%02d", i), active); err != nil {
			t.Fatalf("insert client %q: %v", id, err)
		}
		if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO accounts (id, client_id, balance_cents) VALUES (?, ?, ?)`,
			fmt.Sprintf("acc-%02d", i), id, int64(100+i)); err != nil {
			t.Fatalf("insert account %d: %v", i, err)
		}
	}
}

func TestT4_NonEmptyTargetRefused(t *testing.T) {
	ctx := context.Background()
	spec := specT4()

	db, testDSN := newTestDB(t)
	defer db.Close()
	executeDDL(t, ctx, db, ddlT4Postgres())

	// Pre-existing row in the target clients table.
	mustExec(t, ctx, db, `INSERT INTO clients (id, name, active) VALUES ($1, $2, $3)`, "pre-existing", "pre-existent", true)

	dir := t.TempDir()
	path := filepath.Join(dir, "t4.db")
	sqliteDB, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open sqlite rw: %v", err)
	}
	if _, err := sqliteDB.ExecContext(ctx, ddlT4SQLite()); err != nil {
		t.Fatalf("execute sqlite ddl: %v", err)
	}
	seedT4(t, ctx, sqliteDB)
	sqliteDB.Close()
	shaBefore := sha256File(t, path)

	opts := Options{Spec: spec, SQLitePath: path, PostgresDSN: testDSN}

	if _, err := DryRun(ctx, opts); err == nil {
		t.Fatal("expected dry run to refuse non-empty target")
	} else if !strings.Contains(err.Error(), `target table "clients" is not empty: 1 rows`) {
		t.Errorf("dry run error: %v", err)
	}

	report, err := Transfer(ctx, opts)
	if err == nil {
		t.Fatal("expected transfer to refuse non-empty target")
	}
	if report.ParityVerified {
		t.Fatal("expected no parity verification on refusal")
	}
	if !strings.Contains(err.Error(), `target table "clients" is not empty: 1 rows`) {
		t.Errorf("transfer error: %v", err)
	}

	// Pre-existing row untouched, child tables empty, source unchanged.
	var name string
	if err := db.QueryRowContext(ctx, `SELECT name FROM clients WHERE id = $1`, "pre-existing").Scan(&name); err != nil {
		t.Fatalf("scan pre-existing row: %v", err)
	}
	if name != "pre-existent" {
		t.Fatalf("pre-existing row mutated: %q", name)
	}
	if n := countRows(t, ctx, db, "accounts"); n != 0 {
		t.Fatalf("accounts rows after refused transfer = %d, want 0", n)
	}
	if sha256File(t, path) != shaBefore {
		t.Fatal("source sqlite sha changed")
	}
}

func specT5() norm.Spec {
	return norm.Spec{
		Module: "t5",
		Tables: map[string]norm.Table{
			"clients": {
				Columns: map[string]norm.Column{
					"id":   {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"name": {Type: norm.TypeText, NotNull: true},
				},
			},
		},
	}
}

func ddlT5SQLite() string {
	return `CREATE TABLE clients (id TEXT PRIMARY KEY, name TEXT NOT NULL);`
}

func ddlT5Postgres() string {
	return `CREATE TABLE clients (id TEXT PRIMARY KEY, name TEXT NOT NULL);`
}

func TestT5_WALSidecarRefusedUntilCheckpointed(t *testing.T) {
	ctx := context.Background()
	spec := specT5()

	db, testDSN := newTestDB(t)
	defer db.Close()
	executeDDL(t, ctx, db, ddlT5Postgres())

	dir := t.TempDir()
	path := filepath.Join(dir, "wal.db")

	rw, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open sqlite rw: %v", err)
	}
	defer rw.Close()
	if _, err := rw.ExecContext(ctx, `PRAGMA journal_mode=WAL`); err != nil {
		t.Fatalf("set wal mode: %v", err)
	}
	if _, err := rw.ExecContext(ctx, ddlT5SQLite()); err != nil {
		t.Fatalf("execute sqlite ddl: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := rw.ExecContext(ctx, `INSERT INTO clients (id, name) VALUES (?, ?)`, fmt.Sprintf("c-%d", i), fmt.Sprintf("client-%d", i)); err != nil {
			t.Fatalf("insert client %d: %v", i, err)
		}
	}

	// Uncheckpointed wal sidecar must exist with frames.
	walPath := path + "-wal"
	info, err := os.Stat(walPath)
	if err != nil || info.Size() <= 0 {
		t.Fatalf("expected non-empty -wal sidecar: info=%v err=%v", info, err)
	}

	opts := Options{Spec: spec, SQLitePath: path, PostgresDSN: testDSN}

	if _, err := BuildSQLiteReadOnlyURI(path); err == nil {
		t.Fatal("expected read-only uri build to refuse non-empty -wal")
	} else if !strings.Contains(err.Error(), "-wal") || !strings.Contains(err.Error(), "wal_checkpoint") {
		t.Errorf("wal error not actionable: %v", err)
	}

	if _, err := Transfer(ctx, opts); err == nil {
		t.Fatal("expected transfer to refuse non-empty -wal")
	} else if !strings.Contains(err.Error(), "wal_checkpoint") {
		t.Errorf("transfer wal error not actionable: %v", err)
	}

	// Checkpoint the wal, then transfer must succeed with all rows.
	if _, err := rw.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatalf("wal checkpoint: %v", err)
	}
	info, err = os.Stat(walPath)
	if err == nil && info.Size() > 0 {
		t.Fatalf("-wal sidecar still non-empty after checkpoint: %d bytes", info.Size())
	}

	// The checkpoint itself folds WAL frames into the main database file, so
	// hash the source only after it (the transfer itself must not change it).
	shaBefore := sha256File(t, path)

	report, err := Transfer(ctx, opts)
	if err != nil {
		t.Fatalf("transfer after checkpoint: %v", err)
	}
	if !report.ParityVerified {
		t.Fatal("expected parity verified")
	}
	if n := countRows(t, ctx, db, "clients"); n != 3 {
		t.Fatalf("postgres clients rows = %d, want 3", n)
	}
	if sha256File(t, path) != shaBefore {
		t.Fatal("source sqlite sha changed")
	}
}

func specT6() norm.Spec {
	return norm.Spec{
		Module: "t6",
		Tables: map[string]norm.Table{
			"accounts": {
				Columns: map[string]norm.Column{
					"id":            {Type: norm.TypeText, PrimaryKey: true, NotNull: true},
					"name":          {Type: norm.TypeText, NotNull: true},
					"balance_cents": {Type: norm.TypeInt, NotNull: true},
				},
			},
		},
	}
}

func ddlT6SQLite() string {
	return `CREATE TABLE accounts (id TEXT PRIMARY KEY, name TEXT NOT NULL, balance_cents INTEGER NOT NULL);`
}

func ddlT6Postgres() string {
	return `CREATE TABLE accounts (id TEXT PRIMARY KEY, name TEXT NOT NULL, balance_cents BIGINT NOT NULL);`
}

func seedT6(t *testing.T, ctx context.Context, sqliteDB *sql.DB) {
	t.Helper()
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("acc-%02d", i)
		if _, err := sqliteDB.ExecContext(ctx, `INSERT INTO accounts (id, name, balance_cents) VALUES (?, ?, ?)`, id, fmt.Sprintf("account-%02d", i), int64(1000)); err != nil {
			t.Fatalf("insert account %q: %v", id, err)
		}
	}
}

// countingDriver wraps a database/sql driver and counts ExecContext/QueryContext
// calls (round trips) across all connections it hands out.
type countingDriver struct {
	underlying driver.Driver
	execs      int64
}

func (d *countingDriver) Open(name string) (driver.Conn, error) {
	c, err := d.underlying.Open(name)
	if err != nil {
		return nil, err
	}
	return &countingConn{Conn: c, d: d}, nil
}

type countingConn struct {
	driver.Conn
	d *countingDriver
}

func (c *countingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	preparer, ok := c.Conn.(driver.ConnPrepareContext)
	if !ok {
		return nil, fmt.Errorf("underlying connection does not implement PrepareContext")
	}
	s, err := preparer.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return &countingStmt{Stmt: s, d: c.d}, nil
}

func (c *countingConn) Prepare(query string) (driver.Stmt, error) {
	s, err := c.Conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &countingStmt{Stmt: s, d: c.d}, nil
}

type countingStmt struct {
	driver.Stmt
	d *countingDriver
}

func (s *countingStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	atomic.AddInt64(&s.d.execs, 1)
	return s.Stmt.(driver.StmtExecContext).ExecContext(ctx, args)
}

func (s *countingStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	atomic.AddInt64(&s.d.execs, 1)
	return s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
}

// Store is a stdlib-only (zero pgx) access layer usable directly on migrated rows.
type Store struct {
	db *sql.DB
}

func (s *Store) LedgerTransfer(ctx context.Context, from, to string, amount int64) error {
	// A single ExecContext call: one round trip to postgres.
	_, err := s.db.ExecContext(ctx, `SELECT ledger_transfer($1, $2, $3)`, from, to, amount)
	return err
}

func TestT6_PostCutoverLivePLpgSQLWritesOnMigratedRows(t *testing.T) {
	ctx := context.Background()
	spec := specT6()

	db, testDSN := newTestDB(t)
	defer db.Close()
	executeDDL(t, ctx, db, ddlT6Postgres())

	dir := t.TempDir()
	path := filepath.Join(dir, "t6.db")
	sqliteDB, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open sqlite rw: %v", err)
	}
	if _, err := sqliteDB.ExecContext(ctx, ddlT6SQLite()); err != nil {
		t.Fatalf("execute sqlite ddl: %v", err)
	}
	seedT6(t, ctx, sqliteDB)
	sqliteDB.Close()

	opts := Options{Spec: spec, SQLitePath: path, PostgresDSN: testDSN}
	report, err := Transfer(ctx, opts)
	if err != nil {
		t.Fatalf("transfer: %v", err)
	}
	if !report.ParityVerified {
		t.Fatal("expected parity verified")
	}
	if n := countRows(t, ctx, db, "accounts"); n != 20 {
		t.Fatalf("postgres accounts rows = %d, want 20", n)
	}

	// Single-pass ORDER BY id FOR UPDATE PL/pgSQL ledger function.
	if _, err := db.ExecContext(ctx, `
CREATE OR REPLACE FUNCTION ledger_transfer(from_id text, to_id text, amount bigint)
RETURNS void LANGUAGE plpgsql AS $$
DECLARE
    cur_bal bigint;
    rec record;
BEGIN
    FOR rec IN
        SELECT id FROM accounts WHERE id IN (from_id, to_id) ORDER BY id FOR UPDATE
    LOOP
        IF rec.id = from_id THEN
            SELECT balance_cents INTO cur_bal FROM accounts WHERE id = rec.id;
            IF cur_bal < amount THEN
                RAISE 'insufficient funds for %', rec.id;
            END IF;
            UPDATE accounts SET balance_cents = balance_cents - amount WHERE id = rec.id;
        ELSE
            UPDATE accounts SET balance_cents = balance_cents + amount WHERE id = rec.id;
        END IF;
    END LOOP;
END;
$$;`); err != nil {
		t.Fatalf("create function: %v", err)
	}

	countingDB, err := sql.Open("norm_counting", testDSN)
	if err != nil {
		t.Fatalf("open counting db: %v", err)
	}
	defer countingDB.Close()
	store := &Store{db: countingDB}

	// roundTrips == 1: exactly one statement execution per
	cd := countingDriverFor(countingDB)
	if atomic.LoadInt64(&cd.execs) != 0 {
		t.Fatal("expected zero round trips before any transfer")
	}
	if err := store.LedgerTransfer(ctx, "acc-00", "acc-01", 100); err != nil {
		t.Fatalf("ledger transfer: %v", err)
	}
	if got := atomic.LoadInt64(&cd.execs); got != 1 {
		t.Fatalf("round trips = %d, want 1", got)
	}

	var bal00, bal01 int64
	if err := db.QueryRowContext(ctx, `SELECT balance_cents FROM accounts WHERE id = $1`, "acc-00").Scan(&bal00); err != nil {
		t.Fatalf("scan acc-00: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT balance_cents FROM accounts WHERE id = $1`, "acc-01").Scan(&bal01); err != nil {
		t.Fatalf("scan acc-01: %v", err)
	}
	if bal00 != 900 || bal01 != 1100 {
		t.Fatalf("balances acc-00=%d acc-01=%d, want 900/1100", bal00, bal01)
	}

	// 20-goroutine concurrent double-spend attempt: total must be conserved,
	// no balance may go negative.
	var wg sync.WaitGroup
	var firstErr atomic.Value
	rng := newLockedRand(time.Now().UnixNano())
	const goroutines = 20
	const transfersPerGoroutine = 25
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < transfersPerGoroutine; i++ {
				from := rng.intn(20)
				to := rng.intn(20)
				for to == from {
					to = rng.intn(20)
				}
				if err := store.LedgerTransfer(ctx, fmt.Sprintf("acc-%02d", from), fmt.Sprintf("acc-%02d", to), 1); err != nil {
					if !strings.Contains(err.Error(), "insufficient funds") {
						firstErr.Store(err)
					}
					return
				}
			}
		}()
	}
	wg.Wait()
	if err, ok := firstErr.Load().(error); ok && err != nil {
		t.Fatalf("concurrent transfer error: %v", err)
	}

	var sum int64
	rows, err := db.QueryContext(ctx, `SELECT balance_cents FROM accounts`)
	if err != nil {
		t.Fatalf("query balances: %v", err)
	}
	minBalance := int64(math.MaxInt64)
	count := 0
	for rows.Next() {
		var b int64
		if err := rows.Scan(&b); err != nil {
			rows.Close()
			t.Fatalf("scan balance: %v", err)
		}
		sum += b
		if b < minBalance {
			minBalance = b
		}
		count++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("rows err: %v", err)
	}
	if count != 20 {
		t.Fatalf("account count = %d, want 20", count)
	}
	if sum != 20000 {
		t.Fatalf("total balance = %d, want 20000 (double-spend created/lost money)", sum)
	}
	if minBalance < 0 {
		t.Fatalf("min balance = %d, money was double-spent", minBalance)
	}

	// 5 rounds x 20 goroutines of bidirectional transfers on the same pairs
	// must not deadlock (ORDER BY id FOR UPDATE lock ordering).
	for round := 0; round < 5; round++ {
		var wg2 sync.WaitGroup
		roundCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		for pair := 0; pair < 10; pair++ {
			a := fmt.Sprintf("acc-%02d", pair)
			b := fmt.Sprintf("acc-%02d", pair+10)
			wg2.Add(2)
			go func(from, to string) {
				defer wg2.Done()
				for i := 0; i < 5; i++ {
					if err := store.LedgerTransfer(roundCtx, from, to, 1); err != nil {
						firstErr.Store(err)
						return
					}
				}
			}(a, b)
			go func(from, to string) {
				defer wg2.Done()
				for i := 0; i < 5; i++ {
					if err := store.LedgerTransfer(roundCtx, to, from, 1); err != nil {
						firstErr.Store(err)
						return
					}
				}
			}(a, b)
		}
		done := make(chan struct{})
		go func() { wg2.Wait(); close(done) }()
		select {
		case <-done:
			cancel()
		case <-roundCtx.Done():
			cancel()
			t.Fatalf("round %d: bidirectional transfers timed out (possible deadlock)", round)
		}
	}
	if err, ok := firstErr.Load().(error); ok && err != nil {
		t.Fatalf("bidirectional transfer error: %v", err)
	}

	// Pre-existing migrated rows stay intact: all 20 accounts, total unchanged.
	if n := countRows(t, ctx, db, "accounts"); n != 20 {
		t.Fatalf("postgres accounts rows after rounds = %d, want 20", n)
	}
	var sum2 int64
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(balance_cents), 0) FROM accounts`).Scan(&sum2); err != nil {
		t.Fatalf("scan total: %v", err)
	}
	if sum2 != 20000 {
		t.Fatalf("final total balance = %d, want 20000", sum2)
	}
}

type lockedRand struct {
	mu sync.Mutex
	r  *rand.Rand
}

func newLockedRand(seed int64) *lockedRand {
	return &lockedRand{r: rand.New(rand.NewSource(seed))}
}

func (l *lockedRand) intn(n int) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.r.Intn(n)
}

func countingDriverFor(db *sql.DB) *countingDriver {
	return db.Driver().(*countingDriver)
}

func slicesEqual(a, b []string) bool {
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

func planEqual(a, b Plan) bool {
	if a.TotalRows != b.TotalRows || len(a.Tables) != len(b.Tables) {
		return false
	}
	for i := range a.Tables {
		if a.Tables[i] != b.Tables[i] {
			return false
		}
	}
	return true
}
