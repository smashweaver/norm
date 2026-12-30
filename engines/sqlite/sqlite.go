// Package sqlite implements the native SQLite Engine for norm with
// deterministic DDL/CRUD generation and an ephemeral real-SQLite -race verifier.
package sqlite

import (
	"context"

	_ "github.com/mattn/go-sqlite3"

	"github.com/smashweaver/norm/norm"
)

// Engine implements norm.Engine for SQLite 3.
type Engine struct{}

// New returns a new native SQLite engine.
func New() *Engine {
	return &Engine{}
}

// Name returns the registered target name ("sqlite").
func (e *Engine) Name() string {
	return "sqlite"
}

// Capabilities declares SQLite's supported features.
func (e *Engine) Capabilities() norm.Capabilities {
	return norm.Capabilities{
		ReadOnly:                false,
		SupportsJSON:            true,
		SupportsTimestamp:       true,
		SupportsBlob:            true,
		SupportsForeignKeys:     true,
		SupportsChecks:          true,
		SupportsStoredFunctions: false,
	}
}

// EmitMigration produces a deterministic SQLite migration file for diff.
func (e *Engine) EmitMigration(spec norm.Spec, diff norm.SchemaDiff, existingCount int) (norm.MigrationFile, error) {
	return emitMigration(spec, diff, existingCount)
}

// EmitDeterministicStore generates zero-AI, stdlib-only Go CRUD code for spec.
func (e *Engine) EmitDeterministicStore(spec norm.Spec, storePackage string) ([]byte, error) {
	return emitDeterministicStore(spec, storePackage)
}

// DialectRules returns SQLite lowering instructions for build-time AI lowerers.
func (e *Engine) DialectRules(spec norm.Spec) string {
	return dialectRules(spec)
}

// Verify runs real go test -race in an ephemeral temp module against a real
// temp-file SQLite WAL database.
func (e *Engine) Verify(ctx context.Context, req norm.VerifyRequest) (norm.VerifyResult, error) {
	return verifyInSandbox(ctx, req)
}
