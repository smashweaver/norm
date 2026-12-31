package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/smashweaver/norm/engines/postgres"
	"github.com/smashweaver/norm/engines/sqlite"
	"github.com/smashweaver/norm/lowerer"
	"github.com/smashweaver/norm/norm"
)

var version = "dev"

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
		_, _ = fmt.Fprintf(stdout, "norm %s\n", version)
		return 0
	case "init":
		return runInit(args[1:], stdout, stderr)
	case "diff":
		return runDiff(args[1:], stdout, stderr)
	case "compile":
		return runCompile(args[1:], stdout, stderr)
	case "verify":
		return runVerify(args[1:], stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "norm: unknown command %q\n", args[0])
		printUsage(stderr)
		return 1
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage: norm <command> [flags]")
	_, _ = fmt.Fprintln(w, "Commands: init, diff, compile, verify, version")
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
