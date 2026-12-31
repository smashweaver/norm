package norm

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Capabilities declares what a target database engine supports so incompatible
// contracts fail at compile time.
type Capabilities struct {
	ReadOnly                bool
	SupportsJSON            bool
	SupportsTimestamp       bool
	SupportsBlob            bool
	SupportsForeignKeys     bool
	SupportsChecks          bool
	SupportsStoredFunctions bool
}

// MigrationFile represents a single numbered SQL migration file.
type MigrationFile struct {
	Name    string
	Content []byte
}

// ArtifactSet bundles generated store code and migrations passed to Engine.Verify.
type ArtifactSet struct {
	StoreGo            []byte
	Migrations         []MigrationFile
	ExistingMigrations []MigrationFile
	SeedSQL            string
}

// VerifyRequest contains everything an Engine needs to run real-database verification.
type VerifyRequest struct {
	Module       string
	Target       string
	Spec         Spec
	PrevLock     *SchemaLock
	Diff         SchemaDiff
	Artifacts    ArtifactSet
	Dir          string
	StorePackage string
}

// VerifyResult captures the outcome and diagnostic output of Engine.Verify.
type VerifyResult struct {
	Passed  bool
	Stdout  string
	Stderr  string
	Summary string
}

// Engine is the pluggable target-database strategy interface.
type Engine interface {
	Name() string
	Capabilities() Capabilities
	EmitMigration(spec Spec, diff SchemaDiff, existingCount int) (MigrationFile, error)
	EmitDeterministicStore(spec Spec, storePackage string) ([]byte, error)
	DialectRules(spec Spec) string
	Verify(ctx context.Context, req VerifyRequest) (VerifyResult, error)
}

// Registry maps target engine names to their Engine implementations.
type Registry struct {
	engines map[string]Engine
}

// NewRegistry constructs a Registry pre-populated with the supplied engines.
func NewRegistry(engines ...Engine) *Registry {
	r := &Registry{engines: make(map[string]Engine, len(engines))}
	for _, e := range engines {
		if e != nil {
			r.engines[e.Name()] = e
		}
	}
	return r
}

// Register adds an engine to the registry, returning an error if nil or duplicate.
func (r *Registry) Register(e Engine) error {
	if e == nil {
		return fmt.Errorf("cannot register nil engine")
	}
	name := e.Name()
	if name == "" {
		return fmt.Errorf("cannot register engine with empty name")
	}
	if _, exists := r.engines[name]; exists {
		return fmt.Errorf("engine %q is already registered", name)
	}
	if r.engines == nil {
		r.engines = make(map[string]Engine)
	}
	r.engines[name] = e
	return nil
}

// Get retrieves an engine by name.
func (r *Registry) Get(name string) (Engine, bool) {
	if r == nil || r.engines == nil {
		return nil, false
	}
	e, ok := r.engines[name]
	return e, ok
}

// Names returns all registered engine names in lexicographical order.
func (r *Registry) Names() []string {
	if r == nil || r.engines == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(r.engines))
}

// CheckCapabilities verifies that spec is compatible with the target engine's capabilities.
func CheckCapabilities(spec Spec, target string, caps Capabilities) error {
	if caps.ReadOnly {
		for _, opName := range SortedOperationNames(spec) {
			op := spec.Operations[opName]
			if !op.AppliesToTarget(target) {
				continue
			}
			if strings.EqualFold(op.Kind, OpWrite) {
				return fmt.Errorf("operation %q is a write operation, but target %q is read-only",
					opName, target)
			}
		}
	}
	return nil
}

// LowerRequest supplies the contract and dialect rules to a build-time Lowerer.
type LowerRequest struct {
	Module       string
	Target       string
	Spec         Spec
	Diff         SchemaDiff
	Migrations   []MigrationFile
	StorePackage string
	DialectRules string
	Attempt      int
	Capabilities Capabilities
}

// LowerResult contains generated Go store source returned by a Lowerer.
type LowerResult struct {
	StoreGo []byte
	ProcSQL []byte
	Model   string
}

// Lowerer produces Go store code for custom operations that cannot be emitted deterministically.
type Lowerer interface {
	Lower(ctx context.Context, req LowerRequest) (LowerResult, error)
}

type feedbackContextKey struct{}

// WithFeedback attaches verifier failure output to ctx for a bounded repair retry.
func WithFeedback(ctx context.Context, feedback string) context.Context {
	return context.WithValue(ctx, feedbackContextKey{}, feedback)
}

// FeedbackFromContext extracts verifier failure feedback previously attached via WithFeedback.
func FeedbackFromContext(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	fb, ok := ctx.Value(feedbackContextKey{}).(string)
	return fb, ok && fb != ""
}
