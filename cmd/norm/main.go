package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/smashweaver/norm/engines/postgres"
	"github.com/smashweaver/norm/engines/sqlite"
	"github.com/smashweaver/norm/lowerer"
	"github.com/smashweaver/norm/norm"
	"github.com/smashweaver/norm/transfer"
	"github.com/smashweaver/norm/version"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 1
	}

	switch args[0] {
	case "version":
		_, _ = fmt.Fprintf(stdout, "norm %s\n", version.String())
		return 0
	case "init":
		return runInit(args[1:], stdout, stderr)
	case "diff":
		return runDiff(args[1:], stdout, stderr)
	case "compile":
		return runCompile(args[1:], stdout, stderr)
	case "verify":
		return runVerify(args[1:], stdout, stderr)
	case "transfer-data":
		return runTransferData(args[1:], stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "norm: unknown command %q\n", args[0])
		printUsage(stderr)
		return 1
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage: norm <command> [flags]")
	_, _ = fmt.Fprintln(w, "Commands: init, diff, compile, verify, transfer-data, version")
}

// runTransferData implements `norm transfer-data`: a credential-safe,
// parity-verified cutover of every module table from a read-only SQLite source
// into a PostgreSQL target, in foreign-key topological order.
func runTransferData(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("transfer-data", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", ".", "module directory containing norm.jsonc")
	fromSQLite := fs.String("from-sqlite", "", "path to the source SQLite database file")
	toPostgres := fs.String("to-postgres", "", "target PostgreSQL connection string (or set NORM_POSTGRES_DSN)")
	batchSize := fs.Int("batch-size", 250, "rows per INSERT batch (must be > 0)")
	dryRun := fs.Bool("dry-run", false, "validate and print the transfer plan without writing")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "norm transfer-data: unexpected positional arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}

	if strings.TrimSpace(*fromSQLite) == "" {
		_, _ = fmt.Fprintf(stderr, "norm transfer-data: --from-sqlite is required\n")
		return 2
	}
	pgDSN := strings.TrimSpace(*toPostgres)
	if pgDSN == "" {
		pgDSN = strings.TrimSpace(os.Getenv("NORM_POSTGRES_DSN"))
	}
	if pgDSN == "" {
		_, _ = fmt.Fprintf(stderr, "norm transfer-data: --to-postgres is required (or set the NORM_POSTGRES_DSN environment variable)\n")
		return 2
	}
	if *batchSize <= 0 {
		_, _ = fmt.Fprintf(stderr, "norm transfer-data: --batch-size must be > 0, got %d\n", *batchSize)
		return 2
	}

	specPath := filepath.Join(*dir, "norm.jsonc")
	specBytes, err := os.ReadFile(specPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "norm transfer-data: %v\n", err)
		return 1
	}
	spec, err := norm.ParseSpec(specBytes)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "norm transfer-data: %v\n", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	opts := transfer.Options{
		Spec:        spec,
		SQLitePath:  *fromSQLite,
		PostgresDSN: pgDSN,
		BatchSize:   *batchSize,
	}
	// Never interpolate the raw DSN (and any password it carries) into output:
	// summaries and errors only ever show the redacted form.
	redacted := transfer.RedactDSN(pgDSN)

	if *dryRun {
		plan, err := transfer.DryRun(ctx, opts)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "norm transfer-data: %s (target postgres: %s)\n", sanitizeTransferError(err, pgDSN, redacted), redacted)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "norm transfer-data: dry-run plan\n")
		_, _ = fmt.Fprintf(stdout, "  source sqlite: %s\n", *fromSQLite)
		_, _ = fmt.Fprintf(stdout, "  target postgres: %s\n", redacted)
		_, _ = fmt.Fprintf(stdout, "  batch size: %d\n", *batchSize)
		_, _ = fmt.Fprintf(stdout, "  tables (%d, transfer order):\n", len(plan.Tables))
		for _, tc := range plan.Tables {
			_, _ = fmt.Fprintf(stdout, "    %s: %d rows\n", tc.Table, tc.Rows)
		}
		_, _ = fmt.Fprintf(stdout, "  total rows: %d (dry-run: 0 rows written)\n", plan.TotalRows)
		return 0
	}

	report, err := transfer.Transfer(ctx, opts)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "norm transfer-data: %s (target postgres: %s)\n", sanitizeTransferError(err, pgDSN, redacted), redacted)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "norm transfer-data: transferred %d rows across %d tables into %s\n",
		report.TotalRows, len(report.Tables), redacted)
	for _, tc := range report.Tables {
		_, _ = fmt.Fprintf(stdout, "  %s: %d rows\n", tc.Table, tc.Rows)
	}
	_, _ = fmt.Fprintf(stdout, "norm transfer-data: parity verified\n")
	return 0
}

// sanitizeTransferError scrubs every credential-bearing form of pgDSN from err:
// the raw DSN itself, its %q-quoted form (url.Parse and driver errors quote the
// DSN), and any raw password token extracted from pgDSN (URL userinfo password
// and password/pass/pgpassword query values, URL-escaped and percent-decoded;
// keyword/value password value). DSN forms are replaced with redacted, password
// tokens with REDACTED, so no driver or net/url error can ever echo the raw
// password.
func sanitizeTransferError(err error, pgDSN, redacted string) string {
	if err == nil {
		return ""
	}
	safe := err.Error()
	safe = strings.ReplaceAll(safe, pgDSN, redacted)
	safe = strings.ReplaceAll(safe, strconv.Quote(pgDSN), redacted)
	for _, token := range passwordTokens(pgDSN) {
		safe = strings.ReplaceAll(safe, token, "REDACTED")
		if quoted := strconv.Quote(token); quoted != token {
			safe = strings.ReplaceAll(safe, quoted, "REDACTED")
		}
	}
	return safe
}

// passwordTokens extracts every raw password token carried by pgDSN so
// sanitizeTransferError can scrub it from error output.
func passwordTokens(pgDSN string) []string {
	lower := strings.ToLower(pgDSN)
	var tokens []string
	seen := make(map[string]bool)
	add := func(t string) {
		t = strings.TrimSpace(t)
		if t == "" || seen[t] {
			return
		}
		seen[t] = true
		tokens = append(tokens, t)
	}

	if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
		var prefix string
		switch {
		case strings.HasPrefix(lower, "postgres://"):
			prefix = "postgres://"
		case strings.HasPrefix(lower, "postgresql://"):
			prefix = "postgresql://"
		}
		rest := pgDSN[len(prefix):]
		// Userinfo password: user:pass@... (escaped form as it appears).
		if at := strings.IndexByte(rest, '@'); at >= 0 {
			if userinfo := rest[:at]; strings.ContainsRune(userinfo, ':') {
				raw := strings.SplitN(userinfo, ":", 2)[1]
				add(raw)
				if unescaped := unescapeOr(raw); unescaped != raw {
					add(unescaped)
				}
			}
		}
		// Query password values: up to & or #.
		if qStart := strings.IndexByte(rest, '?'); qStart >= 0 {
			query := rest[qStart+1:]
			if hash := strings.IndexByte(query, '#'); hash >= 0 {
				query = query[:hash]
			}
			for _, pair := range strings.Split(query, "&") {
				key, value, ok := strings.Cut(pair, "=")
				if !ok || !isPasswordKey(key) {
					continue
				}
				add(value)
				if unescaped := unescapeOr(value); unescaped != value {
					add(unescaped)
				}
			}
		}
	} else {
		add(keywordPasswordValue(pgDSN))
	}
	return tokens
}

func unescapeOr(s string) string {
	if u, err := url.QueryUnescape(s); err == nil {
		return u
	}
	return s
}

// keywordPasswordValue returns the first password/pass/pgpassword value from a
// keyword/value DSN, scanned quote-aware like transfer.redactKeywordDSN so
// single-quoted values containing spaces and escaped \' or \\ sequences are
// extracted whole.
func keywordPasswordValue(dsn string) string {
	i, n := 0, len(dsn)
	for i < n {
		for i < n && isSpace(dsn[i]) {
			i++
		}
		if i >= n {
			break
		}
		pairStart := i
		keyEnd := -1
		inQuote := false
		for i < n {
			ch := dsn[i]
			switch {
			case inQuote:
				if ch == '\\' && i+1 < n && (dsn[i+1] == '\'' || dsn[i+1] == '\\') {
					i += 2
					continue
				}
				if ch == '\'' {
					inQuote = false
				}
				i++
			case ch == '\'':
				inQuote = true
				i++
			case isSpace(ch):
				goto pairEnd
			case ch == '=' && keyEnd < 0:
				keyEnd = i
				i++
			default:
				i++
			}
		}
	pairEnd:
		pair := dsn[pairStart:i]
		if keyEnd >= 0 && isPasswordKey(pair[:keyEnd-pairStart]) {
			val := pair[keyEnd-pairStart+1:]
			if len(val) >= 2 && val[0] == '\'' && val[len(val)-1] == '\'' {
				val = val[1 : len(val)-1]
			}
			var b strings.Builder
			for j := 0; j < len(val); j++ {
				if val[j] == '\\' && j+1 < len(val) && (val[j+1] == '\'' || val[j+1] == '\\') {
					j++
					b.WriteByte(val[j])
					continue
				}
				b.WriteByte(val[j])
			}
			return b.String()
		}
	}
	return ""
}

func isPasswordKey(key string) bool {
	switch strings.ToLower(key) {
	case "password", "pass", "pgpassword":
		return true
	}
	return false
}

func isSpace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r'
}

// newRegistry builds the target-engine registry with the native SQLite engine
// plus the supplied PostgreSQL engine. The caller owns the PostgreSQL engine's
// lifecycle and must Close it (stopping the embedded PostgreSQL sandbox)
// before returning.
func newRegistry(pgEngine *postgres.Engine) *norm.Registry {
	return norm.NewRegistry(sqlite.New(), pgEngine)
}

func runInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	module := fs.String("module", "app", "module name for the starter norm.jsonc contract")
	dir := fs.String("dir", ".", "target directory for norm.jsonc")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "norm init: unexpected positional arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}

	modName := strings.TrimSpace(*module)
	if !norm.IsValidIdentifier(modName) {
		_, _ = fmt.Fprintf(stderr, "norm init: invalid module name %q\n", modName)
		return 1
	}

	specPath := filepath.Join(*dir, "norm.jsonc")
	if _, err := os.Stat(specPath); err == nil {
		_, _ = fmt.Fprintf(stderr, "norm init: %s already exists (refusing to overwrite)\n", specPath)
		return 1
	} else if !errors.Is(err, os.ErrNotExist) {
		_, _ = fmt.Fprintf(stderr, "norm init: stat %s: %v\n", specPath, err)
		return 1
	}

	if err := os.MkdirAll(*dir, 0o755); err != nil {
		_, _ = fmt.Fprintf(stderr, "norm init: create directory %s: %v\n", *dir, err)
		return 1
	}

	starter := fmt.Sprintf(`{
  // Starter norm contract for module %q.
  "module": %q,
  "targets": ["sqlite"],
  "tables": {
    %q: {
      "columns": {
        "id": { "type": "text", "primary_key": true, "not_null": true },
        "name": { "type": "text", "not_null": true }
      }
    }
  }
}
`, modName, modName, modName)

	if err := os.WriteFile(specPath, []byte(starter), 0o644); err != nil {
		_, _ = fmt.Fprintf(stderr, "norm init: write %s: %v\n", specPath, err)
		return 1
	}

	_, _ = fmt.Fprintf(stdout, "initialized %s\n", specPath)
	return 0
}

func runDiff(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("diff", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", ".", "module directory containing norm.jsonc")
	allowDestructive := fs.Bool("allow-destructive", false, "allow destructive drops (columns/tables)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "norm diff: unexpected positional arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}

	specBytes, err := os.ReadFile(filepath.Join(*dir, "norm.jsonc"))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "norm diff: %v\n", err)
		return 1
	}
	spec, err := norm.ParseSpec(specBytes)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "norm diff: %v\n", err)
		return 1
	}
	lock, err := norm.ReadSchemaLock(filepath.Join(*dir, "schema.lock.json"))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "norm diff: %v\n", err)
		return 1
	}
	diff, err := norm.DiffSchema(lock, spec)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "norm diff: %v\n", err)
		return 1
	}

	if diff.Empty() {
		_, _ = fmt.Fprintln(stdout, "no schema changes")
		return 0
	}

	_, _ = fmt.Fprintln(stdout, diff.String())
	if err := norm.CheckDestructive(diff, *allowDestructive); err != nil {
		_, _ = fmt.Fprintf(stderr, "norm diff: %v\n", err)
		return 1
	}
	return 0
}

func runCompile(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("compile", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", ".", "module directory containing norm.jsonc")
	target := fs.String("target", "", "target engine name (defaults to spec target or sqlite)")
	storePackage := fs.String("store-package", "", "output package path for store.go (defaults to internal/store)")
	allowDestructive := fs.Bool("allow-destructive", false, "allow destructive drops (columns/tables)")
	lowererCmd := fs.String("lowerer-cmd", "", "external command to lower custom operations (reads prompt on stdin, writes Go on stdout)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "norm compile: unexpected positional arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}

	specPath := filepath.Join(*dir, "norm.jsonc")
	specBytes, err := os.ReadFile(specPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "norm compile: %v\n", err)
		return 1
	}
	spec, err := norm.ParseSpec(specBytes)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "norm compile: %v\n", err)
		return 1
	}

	resolvedTarget := *target
	if resolvedTarget == "" {
		if len(spec.Targets) == 1 {
			resolvedTarget = spec.Targets[0]
		} else if len(spec.Targets) == 0 {
			resolvedTarget = "sqlite"
		}
	}

	var low norm.Lowerer
	if strings.TrimSpace(*lowererCmd) != "" {
		low = lowerer.NewCmdLowerer(*lowererCmd)
	} else if resolvedTarget != "" && norm.NeedsLowerer(spec, resolvedTarget) {
		low = lowerer.NewHTTPLowererFromEnv()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pgEngine := postgres.New()
	defer func() {
		if err := pgEngine.Close(); err != nil {
			_, _ = fmt.Fprintf(stderr, "norm compile: close postgres sandbox: %v\n", err)
		}
	}()

	report, err := norm.Compile(ctx, norm.CompileInput{
		Dir:       *dir,
		SpecBytes: specBytes,
		Registry:  newRegistry(pgEngine),
		Lowerer:   low,
		Options: norm.CompileOptions{
			Target:           *target,
			AllowDestructive: *allowDestructive,
			StorePackage:     *storePackage,
		},
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "norm compile: %v\n", err)
		return 1
	}

	if report.Cached {
		_, _ = fmt.Fprintf(stdout, "norm compile: %s (%s) cached (Cached: true, Attempts: 0)\n", report.Module, report.Target)
		return 0
	}

	_, _ = fmt.Fprintf(stdout, "norm compile: %s (%s) verified in %d attempt(s); wrote %d file(s)\n",
		report.Module, report.Target, report.Attempts, len(report.WrittenFiles))
	return 0
}

func runVerify(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", ".", "module directory containing norm.jsonc")
	target := fs.String("target", "", "target engine name (defaults to manifest target)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "norm verify: unexpected positional arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pgEngine := postgres.New()
	defer func() {
		if err := pgEngine.Close(); err != nil {
			_, _ = fmt.Fprintf(stderr, "norm verify: close postgres sandbox: %v\n", err)
		}
	}()

	if err := norm.VerifyCommitted(ctx, norm.VerifyInput{
		Dir:      *dir,
		Registry: newRegistry(pgEngine),
		Target:   *target,
	}); err != nil {
		_, _ = fmt.Fprintf(stderr, "norm verify: %v\n", err)
		return 1
	}

	_, _ = fmt.Fprintln(stdout, "norm verify: ok")
	return 0
}
