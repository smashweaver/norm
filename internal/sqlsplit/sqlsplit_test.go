package sqlsplit_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/smashweaver/norm/internal/sqlsplit"
)

func TestSplitBasicStatements(t *testing.T) {
	input := `
CREATE TABLE clients (id TEXT PRIMARY KEY, name TEXT);
CREATE TABLE accounts (id TEXT PRIMARY KEY, client_id TEXT REFERENCES clients(id));
`
	got, err := sqlsplit.Split(input)
	if err != nil {
		t.Fatalf("Split returned unexpected error: %v", err)
	}
	want := []string{
		"CREATE TABLE clients (id TEXT PRIMARY KEY, name TEXT)",
		"CREATE TABLE accounts (id TEXT PRIMARY KEY, client_id TEXT REFERENCES clients(id))",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Split mismatch:\n got: %q\nwant: %q", got, want)
	}
}

func TestSplitQuotedStringsWithSemicolons(t *testing.T) {
	input := `
INSERT INTO notes (id, body) VALUES ('n1', 'hello; world; ''quoted;'' end');
INSERT INTO "weird;table" (id, body) VALUES ('n2', 'ok');
`
	got, err := sqlsplit.Split(input)
	if err != nil {
		t.Fatalf("Split returned unexpected error: %v", err)
	}
	want := []string{
		`INSERT INTO notes (id, body) VALUES ('n1', 'hello; world; ''quoted;'' end')`,
		`INSERT INTO "weird;table" (id, body) VALUES ('n2', 'ok')`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Split mismatch:\n got: %q\nwant: %q", got, want)
	}
}

func TestSplitCommentsIgnored(t *testing.T) {
	input := `
-- Leading comment with semicolon; ignored
CREATE TABLE items (
    id TEXT PRIMARY KEY, -- inline; comment
    /* block comment; with
       multiple lines; */
    label TEXT NOT NULL
);
-- trailing comment only;
`
	got, err := sqlsplit.Split(input)
	if err != nil {
		t.Fatalf("Split returned unexpected error: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 statement, got %d: %q", len(got), got)
	}
}

func TestSplitTriggerBeginEndBlock(t *testing.T) {
	input := `
CREATE TABLE audit (id TEXT PRIMARY KEY, msg TEXT);
CREATE TRIGGER trg_audit AFTER INSERT ON items
BEGIN
    INSERT INTO audit (id, msg) VALUES (NEW.id, 'inserted; ok');
    UPDATE audit SET msg = CASE WHEN NEW.id = '' THEN 'empty' ELSE 'done' END WHERE id = NEW.id;
END;
CREATE TABLE after_trigger (id TEXT PRIMARY KEY);
`
	got, err := sqlsplit.Split(input)
	if err != nil {
		t.Fatalf("Split returned unexpected error: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 statements, got %d:\n%q", len(got), got)
	}
	wantTrigger := `CREATE TRIGGER trg_audit AFTER INSERT ON items
BEGIN
    INSERT INTO audit (id, msg) VALUES (NEW.id, 'inserted; ok');
    UPDATE audit SET msg = CASE WHEN NEW.id = '' THEN 'empty' ELSE 'done' END WHERE id = NEW.id;
END`
	if got[1] != wantTrigger {
		t.Fatalf("trigger mismatch:\n got: %q\nwant: %q", got[1], wantTrigger)
	}
	if got[2] != "CREATE TABLE after_trigger (id TEXT PRIMARY KEY)" {
		t.Fatalf("unexpected third statement: %q", got[2])
	}
}

func TestSplitUnterminatedBlockComment(t *testing.T) {
	_, err := sqlsplit.Split("CREATE TABLE t (id TEXT); /* never closed")
	if err == nil {
		t.Fatal("expected error for unterminated block comment, got nil")
	}
}

func TestSplitUnterminatedString(t *testing.T) {
	_, err := sqlsplit.Split("INSERT INTO t VALUES ('never closed")
	if err == nil {
		t.Fatal("expected error for unterminated string literal, got nil")
	}
}

func TestSplitTriggerWithDotEnd(t *testing.T) {
	input := `
CREATE TRIGGER trg_dot_end AFTER INSERT ON ranges
BEGIN
    INSERT INTO audit (val) VALUES (NEW.end);
    INSERT INTO audit (val) VALUES (OLD.end);
END;
CREATE TABLE done (id TEXT PRIMARY KEY);
`
	got, err := sqlsplit.Split(input)
	if err != nil {
		t.Fatalf("Split returned unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 statements, got %d: %q", len(got), got)
	}
	if got[1] != "CREATE TABLE done (id TEXT PRIMARY KEY)" {
		t.Fatalf("unexpected second statement: %q", got[1])
	}
}

func TestSplitBlockCommentPreservesWhitespace(t *testing.T) {
	got, err := sqlsplit.Split("SELECT/*comment*/1;")
	if err != nil {
		t.Fatalf("Split returned unexpected error: %v", err)
	}
	want := []string{"SELECT 1"}
	if !slices.Equal(got, want) {
		t.Fatalf("Split mismatch:\n got: %q\nwant: %q", got, want)
	}
}

func TestSplitBeginWithComment(t *testing.T) {
	input := `BEGIN /* tx start */ IMMEDIATE; INSERT INTO t VALUES (1); COMMIT;`
	got, err := sqlsplit.Split(input)
	if err != nil {
		t.Fatalf("Split returned unexpected error: %v", err)
	}
	want := []string{
		"BEGIN   IMMEDIATE",
		"INSERT INTO t VALUES (1)",
		"COMMIT",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Split mismatch:\n got: %q\nwant: %q", got, want)
	}
}

func TestSplitDollarQuotedFunction(t *testing.T) {
	input := "CREATE OR REPLACE FUNCTION f() RETURNS void AS $$ BEGIN INSERT INTO t VALUES ('a;b'); END; $$ LANGUAGE plpgsql;\nSELECT 1;"
	got, err := sqlsplit.Split(input)
	if err != nil {
		t.Fatalf("Split returned unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 statements, got %d: %q", len(got), got)
	}
	want0 := "CREATE OR REPLACE FUNCTION f() RETURNS void AS $$ BEGIN INSERT INTO t VALUES ('a;b'); END; $$ LANGUAGE plpgsql"
	if got[0] != want0 {
		t.Fatalf("statement 0 mismatch:\n got: %q\nwant: %q", got[0], want0)
	}
	if got[1] != "SELECT 1" {
		t.Fatalf("statement 1 mismatch: %q", got[1])
	}
}

func TestSplitDollarQuotedTaggedAndNested(t *testing.T) {
	input := "CREATE FUNCTION g() RETURNS void AS $func$ BEGIN PERFORM $$ inner; 'q' -- c\n /* x */ ; END; $func$ LANGUAGE plpgsql;\nSELECT 2;"
	got, err := sqlsplit.Split(input)
	if err != nil {
		t.Fatalf("Split returned unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 statements, got %d: %q", len(got), got)
	}
	if !strings.Contains(got[0], "$func$ BEGIN PERFORM $$ inner;") || !strings.Contains(got[0], "$func$ LANGUAGE plpgsql") {
		t.Fatalf("tagged dollar block not preserved intact: %q", got[0])
	}
	// Nested $$ inside $outer$ must not close the outer block.
	input2 := "SELECT $outer$ a $$ b; c $outer$;\nSELECT 3;"
	got2, err := sqlsplit.Split(input2)
	if err != nil {
		t.Fatalf("Split nested returned unexpected error: %v", err)
	}
	if len(got2) != 2 {
		t.Fatalf("nested: expected 2 statements, got %d: %q", len(got2), got2)
	}
	if got2[0] != "SELECT $outer$ a $$ b; c $outer$" {
		t.Fatalf("nested statement mismatch: %q", got2[0])
	}
}

func TestSplitPositionalParamsUntouched(t *testing.T) {
	input := "SELECT * FROM t WHERE a = $1 AND b = $2;\nSELECT $2, $10;"
	got, err := sqlsplit.Split(input)
	if err != nil {
		t.Fatalf("Split returned unexpected error: %v", err)
	}
	want := []string{"SELECT * FROM t WHERE a = $1 AND b = $2", "SELECT $2, $10"}
	if !slices.Equal(got, want) {
		t.Fatalf("Split mismatch:\n got: %q\nwant: %q", got, want)
	}
}

func TestSplitUnterminatedDollarQuote(t *testing.T) {
	_, err := sqlsplit.Split("CREATE FUNCTION f() RETURNS void AS $$ BEGIN END; LANGUAGE plpgsql;")
	if err == nil {
		t.Fatal("expected error for unterminated $$ block, got nil")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "dollar") {
		t.Fatalf("error should mention dollar-quote, got: %v", err)
	}
	_, err = sqlsplit.Split("SELECT $outer$ never closed;")
	if err == nil {
		t.Fatal("expected error for unterminated $outer$ block, got nil")
	}
	// Case-sensitive closing tag: $Func$ ... $func$ is unterminated.
	_, err = sqlsplit.Split("SELECT $Func$ x $func$;")
	if err == nil {
		t.Fatal("expected error for case-mismatched dollar-quote closing tag, got nil")
	}
}

func TestSplitDollarInsideUnquotedIdentifiers(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  []string
	}{
		{
			name:  "dollar inside identifier",
			input: "SELECT foo$bar$baz FROM t;",
			want:  []string{"SELECT foo$bar$baz FROM t"},
		},
		{
			name:  "two statements with dollars in identifiers",
			input: "SELECT a$b$c; SELECT d$b$e;",
			want:  []string{"SELECT a$b$c", "SELECT d$b$e"},
		},
		{
			name:  "trailing double dollar identifiers",
			input: "SELECT foo$$; SELECT bar$$;",
			want:  []string{"SELECT foo$$", "SELECT bar$$"},
		},
		{
			name:  "adjacent dollar quoted literals",
			input: "SELECT $$a$$$$b$$;",
			want:  []string{"SELECT $$a$$$$b$$"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := sqlsplit.Split(tc.input)
			if err != nil {
				t.Fatalf("Split returned unexpected error: %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("Split mismatch:\n got: %q\nwant: %q", got, tc.want)
			}
		})
	}
}

func TestSplitUnterminatedBeginEnd(t *testing.T) {
	_, err := sqlsplit.Split("CREATE TRIGGER t AFTER INSERT ON x BEGIN INSERT INTO y VALUES (1);")
	if err == nil {
		t.Fatal("expected error for unterminated BEGIN ... END block, got nil")
	}
}
