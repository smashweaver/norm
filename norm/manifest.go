package norm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

const (
	// SchemaLockVersion is the format version for schema.lock.json.
	SchemaLockVersion = 1
	// ManifestSchemaVersion is the format version for gen/manifest.json.
	ManifestSchemaVersion = 1
)

// SchemaLock is the committed schema snapshot stored in schema.lock.json.
type SchemaLock struct {
	SchemaVersion int              `json:"schema_version"`
	Module        string           `json:"module"`
	SpecHash      string           `json:"spec_hash"`
	Tables        map[string]Table `json:"tables"`
}

// Manifest records the generated module metadata and artifact content hashes
// stored in gen/manifest.json.
type Manifest struct {
	SchemaVersion   int               `json:"schema_version"`
	Module          string            `json:"module"`
	Target          string            `json:"target"`
	SpecHash        string            `json:"spec_hash"`
	StoreHash       string            `json:"store_hash"`
	MigrationHashes map[string]string `json:"migration_hashes,omitempty"`
	Tables          []string          `json:"tables"`
	Operations      []string          `json:"operations,omitempty"`
	StorePackage    string            `json:"store_package"`
}

// HashBytes returns the prefixed SHA-256 hex digest of data.
func HashBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// CanonicalSpecHash returns a deterministic SHA-256 hash of a parsed Spec.
// Go's encoding/json sorts map keys lexicographically.
func CanonicalSpecHash(spec Spec) (string, error) {
	data, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("marshal canonical spec: %w", err)
	}
	return HashBytes(data), nil
}

// BuildSchemaLock constructs a deterministic SchemaLock snapshot for spec.
func BuildSchemaLock(spec Spec, specHash string) SchemaLock {
	tablesCopy := make(map[string]Table, len(spec.Tables))
	for name, tbl := range spec.Tables {
		colsCopy := make(map[string]Column, len(tbl.Columns))
		for colName, col := range tbl.Columns {
			c := col
			if col.References != nil {
				ref := *col.References
				c.References = &ref
			}
			colsCopy[colName] = c
		}
		tablesCopy[name] = Table{Columns: colsCopy}
	}
	return SchemaLock{
		SchemaVersion: SchemaLockVersion,
		Module:        spec.Module,
		SpecHash:      specHash,
		Tables:        tablesCopy,
	}
}

// BuildManifest constructs a deterministic Manifest for a compiled module.
func BuildManifest(spec Spec, target, specHash, storePackage string, storeGo []byte, migrations []MigrationFile) Manifest {
	migHashes := make(map[string]string, len(migrations))
	for _, m := range migrations {
		migHashes[m.Name] = HashBytes(m.Content)
	}
	return Manifest{
		SchemaVersion:   ManifestSchemaVersion,
		Module:          spec.Module,
		Target:          target,
		SpecHash:        specHash,
		StoreHash:       HashBytes(storeGo),
		MigrationHashes: migHashes,
		Tables:          SortedTableNames(spec),
		Operations:      SortedOperationNames(spec),
		StorePackage:    storePackage,
	}
}

// MarshalJSONDeterministic encodes v as indented JSON with a trailing newline.
func MarshalJSONDeterministic(v any) ([]byte, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal JSON: %w", err)
	}
	return append(data, '\n'), nil
}

// ReadSchemaLock loads schema.lock.json from path, returning (nil, nil) if absent.
func ReadSchemaLock(path string) (*SchemaLock, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read schema lock %s: %w", path, err)
	}
	var lock SchemaLock
	if err := json.Unmarshal(data, &lock); err != nil {
		return nil, fmt.Errorf("parse schema lock %s: %w", path, err)
	}
	return &lock, nil
}

// ReadManifest loads gen/manifest.json from path, returning (nil, nil) if absent.
func ReadManifest(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read manifest %s: %w", path, err)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse manifest %s: %w", path, err)
	}
	return &m, nil
}
