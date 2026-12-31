// Package postgres implements the native PostgreSQL Engine for norm with
// deterministic DDL/CRUD generation and stored-function dialect rules.
package postgres

import (
	"context"
	"sync"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"

	"github.com/smashweaver/norm/norm"
)

// Engine implements norm.Engine for PostgreSQL.
type Engine struct {
	// lifeMu separates Verify from Close: Verify holds the read lock for
	// its whole sandbox run so Close's write lock waits for in-flight
	// Verify calls instead of stopping PostgreSQL underneath them.
	lifeMu sync.RWMutex

	// mu guards db/port/runDir. The port is set once under mu and read
	// only via the value returned by ensureStarted; e.port is never read
	// outside mu.
	mu     sync.Mutex
	db     *embeddedpostgres.EmbeddedPostgres
	port   uint32
	runDir string
}

var _ norm.Engine = (*Engine)(nil)

// New returns a new native PostgreSQL engine.
func New() *Engine {
	return &Engine{}
}

// Name returns the registered target name ("postgres").
func (e *Engine) Name() string {
	return "postgres"
}

// Capabilities declares PostgreSQL's supported features.
func (e *Engine) Capabilities() norm.Capabilities {
	return norm.Capabilities{
		ReadOnly:                false,
		SupportsJSON:            true,
		SupportsTimestamp:       true,
		SupportsBlob:            true,
		SupportsForeignKeys:     true,
		SupportsChecks:          true,
		SupportsStoredFunctions: true,
	}
}

// EmitMigration produces a deterministic PostgreSQL migration file for diff.
func (e *Engine) EmitMigration(spec norm.Spec, diff norm.SchemaDiff, existingCount int) (norm.MigrationFile, error) {
	return emitMigration(spec, diff, existingCount)
}

// EmitDeterministicStore generates zero-AI, stdlib-only Go CRUD code for spec.
func (e *Engine) EmitDeterministicStore(spec norm.Spec, storePackage string) ([]byte, error) {
	return emitDeterministicStore(spec, storePackage)
}

// DialectRules returns PostgreSQL lowering instructions for build-time lowerers.
func (e *Engine) DialectRules(spec norm.Spec) string {
	return dialectRules(spec)
}

// Verify runs real go test -race verification in an ephemeral temp Go
// module against a real embedded PostgreSQL 18 schema (see sandbox.go and
// verify_template.go). It holds the engine's read lock for the whole run so
// a concurrent Close waits instead of stopping the shared embedded instance
// mid-Verify. Call Close to stop the shared embedded instance.
func (e *Engine) Verify(ctx context.Context, req norm.VerifyRequest) (norm.VerifyResult, error) {
	e.lifeMu.RLock()
	defer e.lifeMu.RUnlock()
	return e.verifyInSandbox(ctx, req)
}
