package postgres

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	_ "github.com/jackc/pgx/v5/stdlib"
)

// epgCacheDir resolves the shared embedded-PostgreSQL binary cache directory.
// It honours $NORM_EPG_CACHE, otherwise defaults to
// os.UserCacheDir()/norm/epg-cache (falling back to a temp directory). It
// never uses a relative .epg-cache inside the user's module directory.
func epgCacheDir() string {
	if v := os.Getenv("NORM_EPG_CACHE"); v != "" {
		return v
	}
	if cacheDir, err := os.UserCacheDir(); err == nil && cacheDir != "" {
		return filepath.Join(cacheDir, "norm", "epg-cache")
	}
	return filepath.Join(os.TempDir(), "norm-epg-cache")
}

// ensureStarted lazily starts the shared embedded PostgreSQL 18 instance for
// this Engine and returns its port. The port is written once under e.mu and
// is immutable for the lifetime of the instance, so callers may keep the
// returned value without holding e.mu; e.port itself is never read outside
// e.mu. It is safe to call on every Verify.
func (e *Engine) ensureStarted() (uint32, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.db != nil {
		return e.port, nil
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("pick free postgres port: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	runDir, err := os.MkdirTemp("", "norm-epg-run-*")
	if err != nil {
		return 0, fmt.Errorf("create postgres runtime dir: %w", err)
	}

	config := embeddedpostgres.DefaultConfig().
		Version(embeddedpostgres.V18).
		Port(uint32(port)).
		RuntimePath(filepath.Join(runDir, "runtime")).
		DataPath(filepath.Join(runDir, "data")).
		CachePath(epgCacheDir()).
		StartParameters(map[string]string{"deadlock_timeout": "50ms"}).
		StartTimeout(2 * time.Minute).
		Logger(io.Discard)

	db := embeddedpostgres.NewDatabase(config)
	if err := db.Start(); err != nil {
		_ = os.RemoveAll(runDir)
		return 0, fmt.Errorf("start embedded postgres 18: %w", err)
	}
	e.db = db
	e.port = uint32(port)
	e.runDir = runDir
	return e.port, nil
}

// baseAdminDSN starts the shared sandbox on first use and returns the admin
// DSN (no search_path) that Verify sandboxes build on. The port embedded in
// the returned string is captured under e.mu, never from a later unlocked
// read, so the string stays valid even once Close has zeroed e.port.
func (e *Engine) baseAdminDSN() (string, error) {
	port, err := e.ensureStarted()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("postgres://postgres:postgres@127.0.0.1:%d/postgres?sslmode=disable", port), nil
}

// Close cleanly stops the embedded PostgreSQL instance (if started) and
// removes its runtime directory. It takes the engine's write lock first, so
// it waits for any in-flight Verify to finish before stopping the instance
// and never tears the sandbox down mid-run. It is idempotent and safe when
// the sandbox was never started.
func (e *Engine) Close() error {
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.db == nil {
		return nil
	}
	err := e.db.Stop()
	e.db = nil
	e.port = 0
	runDir := e.runDir
	e.runDir = ""
	if runDir != "" {
		_ = os.RemoveAll(runDir)
	}
	if err != nil {
		return fmt.Errorf("stop embedded postgres: %w", err)
	}
	return nil
}
